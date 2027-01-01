#!/usr/bin/env python3
"""Rotate credentials in a stopped rehearsal stack, keeping the source files intact."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import stat
import subprocess
from urllib.parse import urlsplit
from uuid import UUID, uuid4

SCHEMA = "qa_auth_rotation"
TABLES = ("member", "personal_access_token", "task_token", "daemon_token")
TEST = (r"""u.name IN ('NEX-728 QA','NEX-4430 sub daemon','NEX-3954 Synthetic QA') """
        r"""OR u.name ~* '(qa|e2e|synthetic|test)' OR """
        r"""u.email ~* '(@multica\.(test|ai)$|@.*\.invalid$|\+(qa|e2e|test))'""")
BEGIN = f"""
BEGIN;
SET LOCAL lock_timeout = '5s';
SELECT pg_advisory_xact_lock(hashtext('{SCHEMA}')) AS locked \\gset
LOCK TABLE member, personal_access_token, task_token, daemon_token IN ACCESS EXCLUSIVE MODE;
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database()
             AND pid <> pg_backend_pid() AND backend_type = 'client backend')
  THEN RAISE EXCEPTION 'QA database has another client'; END IF;
END $$;
"""


class RotationError(Exception):
    """An operator-facing error message that contains no configuration values."""


def docker(*args, data=None):
    result = subprocess.run(["docker", *args], input=data, capture_output=True, text=True, timeout=90)
    if result.returncode:
        for reason in ("QA database has another client", "credential binding is absent or ineligible",
                       "QA rollback receipt does not match the database",
                       "QA authentication state changed after rotation"):
            if "ERROR:  " + reason in result.stderr:
                raise RotationError(reason)
        raise RotationError(f"Docker {args[0]} failed; check the isolated container and auth schema")
    return result.stdout.strip()


def check_target(args):
    # Full-volume Mac rehearsal and explicitly named synthetic rehearsals only.
    project = args.pg.removesuffix("_pg")
    if (args.pg != project + "_pg" or args.uploads != project + "_uploads" or
            not re.fullmatch(r"nex[0-9]+(?:full|rotqa)[0-9]+", project) or
            args.postgres not in (project + "_postgres", project + "-postgres-1")):
        raise RotationError("expected matching QA volume and Postgres names")
    for volume in (args.pg, args.uploads):
        metadata = json.loads(docker("volume", "inspect", volume))[0]
        if metadata["Driver"] != "local" or metadata.get("Options"):
            raise RotationError("QA volumes must be local Docker-managed volumes")
    db = json.loads(docker("inspect", "--type", "container", args.postgres))[0]
    mounts = db["Mounts"]
    if (len(mounts) != 1 or mounts[0].get("Name") != args.pg or
            mounts[0]["Type"] != "volume" or not mounts[0]["RW"] or
            mounts[0]["Destination"] not in ("/var/lib/postgresql/data", "/var/lib/postgresql") or
            not db["State"]["Running"] or
            not db["Config"]["Image"].startswith(("postgres:", "pgvector/pgvector:")) or
            db["HostConfig"]["Privileged"] or db["HostConfig"]["NetworkMode"].startswith(("host", "container:")) or
            any(db["NetworkSettings"]["Ports"].values())):
        raise RotationError("expected a running unpublished QA Postgres with exactly its QA data volume")
    if (docker("ps", "-q", "--no-trunc", "--filter", "volume=" + args.pg) != db["Id"] or
            docker("ps", "-q", "--filter", "volume=" + args.uploads)):
        raise RotationError("stop QA application services before changing credentials")
    return db["Id"]


def query(container, sql):
    return docker("exec", "-i", container, "sh", "-ec",
                  'exec psql -XqAt -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "${POSTGRES_DB:-$POSTGRES_USER}"', data=sql)


def private_input(directory, name):
    path = directory / name
    info = path.lstat()
    if not stat.S_ISREG(info.st_mode) or info.st_mode & 0o077 or info.st_uid != os.getuid():
        raise RotationError("configuration inputs must be private regular files owned by the caller")
    return path.read_text(encoding="utf-8")


def write_private(path, text):
    with path.open("x", encoding="utf-8") as file:
        file.write(text)
        file.flush()
        os.fsync(file.fileno())


def prepare(args, target):
    env = private_input(args.inputs, "backend.env")
    if len(re.findall(r"^JWT_SECRET=", env, re.M)) != 1:
        raise RotationError("backend.env must have exactly one JWT_SECRET entry")
    env = re.sub(r"^JWT_SECRET=.*$", "JWT_SECRET=" + secrets.token_hex(32), env, flags=re.M)
    env = re.sub(r"^(ALLOW_SIGNUP|MULTICA_TASK_TOKEN_AUDIT_ONLY)=.*\n?", "", env, flags=re.M)
    write_private(target / "backend.env", env.rstrip() + "\nALLOW_SIGNUP=false\nMULTICA_TASK_TOKEN_AUDIT_ONLY=false\n")

    replacements = {}
    screen = json.loads(private_input(args.inputs, "screen.json"))
    if not isinstance(screen, dict) or not screen:
        raise RotationError("screen.json must contain an account mapping")
    profiles = sorted(args.inputs.glob("*.profile.json"))
    if not profiles:
        raise RotationError("provide QA copies of CLI and daemon profile JSON files")

    def replace(config, screen_index=None):
        token = config.get("token", "")
        if not re.fullmatch(r"(?:mul|mdt)_[0-9a-f]{40}", token):
            raise RotationError("profile contains an unsupported credential type")
        is_pat = token.startswith("mul_")
        if screen_index is not None and not is_pat:
            raise RotationError("screen accounts require personal access tokens")
        if token not in replacements:
            replacements[token] = token[:4] + secrets.token_hex(20)
        config.update(token=replacements[token], server_url=args.server_url)
        if "app_url" in config:
            config["app_url"] = args.app_url
        if screen_index is not None:
            home = args.output / f"screen-home-{screen_index}"
            (target / home.name).mkdir(mode=0o700)
            config.update(home=str(home), profile=f"qa-screen-{screen_index}")

    for index, account in enumerate(screen.values(), 1):
        replace(account, index)
    write_private(target / "screen.json", json.dumps(screen, indent=2))
    for path in profiles:
        config = json.loads(private_input(args.inputs, path.name))
        replace(config)
        write_private(target / path.name, json.dumps(config, indent=2))
    # Only hashes and prefixes cross into psql; token values stay in the private output.
    digest = lambda token: hashlib.sha256(token.encode()).hexdigest()
    return [{"old_hash": digest(old), "new_hash": digest(new), "prefix": new[:12],
             "kind": old[:3]} for old, new in replacements.items()]


def seed_inputs(args):
    workspace = UUID(args.seed_workspace)
    identity = uuid4()
    daemon = uuid4()
    email = f"rehearsal-{identity}@example.org"
    password = secrets.token_urlsafe(32)
    salt = secrets.token_hex(16)
    pat = "mul_" + secrets.token_hex(20)
    daemon_token = "mdt_" + secrets.token_hex(20)
    cli = {"workspace_id": str(workspace), "token": pat,
           "server_url": args.server_url, "app_url": args.app_url}
    screen = {**cli, "salt": salt, "password_hash": hashlib.pbkdf2_hmac(
        "sha256", password.encode(), bytes.fromhex(salt), 600_000).hex(),
        "writes": True, "google_email": email}
    args.inputs.mkdir(mode=0o700)
    write_private(args.inputs / "backend.env", "JWT_SECRET=" + secrets.token_hex(32) + "\n")
    write_private(args.inputs / "screen.json", json.dumps({"rehearsal": screen}, indent=2))
    write_private(args.inputs / "cli.profile.json", json.dumps(cli, indent=2))
    write_private(args.inputs / "daemon.profile.json", json.dumps(
        {**cli, "token": daemon_token, "daemon_id": str(daemon)}, indent=2))
    write_private(args.inputs / "screen-password", password + "\n")
    return workspace, identity, daemon, email


def seeded_rows_sql(seed):
    workspace, identity, daemon, email = seed
    return f"""
CREATE TABLE {SCHEMA}.seed_user AS SELECT '{identity}'::uuid AS id;
INSERT INTO "user" (id, name, email, onboarded_at)
VALUES ('{identity}', 'Isolated Rehearsal', '{email}', now());
INSERT INTO member (user_id, workspace_id, role)
VALUES ('{identity}', '{workspace}', 'owner');
INSERT INTO personal_access_token (user_id,name,token_hash,token_prefix,expires_at,is_external_relay)
SELECT '{identity}', 'Isolated Rehearsal', new_hash, prefix, now() + interval '24 hours', false
FROM replacement WHERE kind = 'mul';
INSERT INTO daemon_token (workspace_id,daemon_id,token_hash,expires_at)
SELECT '{workspace}', '{daemon}', new_hash, now() + interval '24 hours'
FROM replacement WHERE kind = 'mdt';
"""


def apply_sql(replacements, run_id, seed=None):
    rows = json.dumps(replacements)
    backups = "\n".join(f"CREATE TABLE {SCHEMA}.before_{t} AS TABLE {t};" for t in TABLES)
    after = "\n".join(f"CREATE TABLE {SCHEMA}.after_{t} AS TABLE {t};" for t in TABLES)
    eligibility = """
DO $$ BEGIN
  IF EXISTS (
    SELECT 1 FROM replacement r
    WHERE (r.kind = 'mul' AND NOT EXISTS (
        SELECT 1 FROM personal_access_token p WHERE p.token_hash = r.old_hash
        AND NOT p.revoked AND NOT p.is_external_relay
        AND (p.expires_at IS NULL OR p.expires_at > now())
        AND NOT EXISTS (SELECT 1 FROM test_users q WHERE q.id = p.user_id)))
       OR (r.kind = 'mdt' AND NOT EXISTS (
        SELECT 1 FROM daemon_token d WHERE d.token_hash = r.old_hash AND d.expires_at > now()))
  ) THEN RAISE EXCEPTION 'credential binding is absent or ineligible'; END IF;
END $$;
""" if seed is None else ""
    issue_credentials = f"""
INSERT INTO personal_access_token(user_id,name,token_hash,token_prefix,expires_at,is_external_relay)
SELECT p.user_id,p.name,r.new_hash,r.prefix,p.expires_at,false
FROM {SCHEMA}.before_personal_access_token p JOIN replacement r ON r.old_hash=p.token_hash WHERE r.kind='mul';
INSERT INTO daemon_token(token_hash,workspace_id,daemon_id,expires_at)
SELECT r.new_hash,d.workspace_id,d.daemon_id,d.expires_at
FROM {SCHEMA}.before_daemon_token d JOIN replacement r ON r.old_hash=d.token_hash WHERE r.kind='mdt';
""" if seed is None else seeded_rows_sql(seed)
    return BEGIN + f"""
CREATE SCHEMA {SCHEMA};
REVOKE ALL ON SCHEMA {SCHEMA} FROM PUBLIC;
CREATE TABLE {SCHEMA}.run AS SELECT '{run_id}'::text AS id;
{backups}
CREATE TEMP TABLE replacement AS
SELECT * FROM jsonb_to_recordset('{rows}'::jsonb)
AS r(old_hash text, new_hash text, prefix text, kind text);
CREATE TEMP TABLE test_users AS SELECT id FROM "user" u WHERE {TEST};
{eligibility}
UPDATE personal_access_token SET revoked = true WHERE NOT revoked;
UPDATE task_token SET expires_at = now() WHERE expires_at > now();
UPDATE daemon_token SET expires_at = now() WHERE expires_at > now();
DELETE FROM member WHERE user_id IN (SELECT id FROM test_users);
{issue_credentials}
{after}
COMMIT;
"""


def rollback_sql(run_id):
    def rows(name, ignore_last_used):
        if ignore_last_used:
            return f"SELECT to_jsonb(t) - 'last_used_at' FROM {name} t"
        return f"TABLE {name}"

    comparisons = []
    for table in TABLES:
        current = rows(table, table == "personal_access_token")
        after = rows(f"{SCHEMA}.after_{table}", table == "personal_access_token")
        comparisons.append(f"EXISTS (({current} EXCEPT ALL {after}) UNION ALL ({after} EXCEPT ALL {current}))")
    changed = " OR ".join(comparisons)
    # Remove only newly issued credentials and restore the fields modified by apply.
    return BEGIN + f"""
DO $$ BEGIN
  IF NOT EXISTS (SELECT 1 FROM {SCHEMA}.run WHERE id = '{run_id}')
  THEN RAISE EXCEPTION 'QA rollback receipt does not match the database'; END IF;
  IF {changed} THEN RAISE EXCEPTION 'QA authentication state changed after rotation'; END IF;
END $$;
INSERT INTO member SELECT b.* FROM {SCHEMA}.before_member b
WHERE NOT EXISTS (SELECT 1 FROM member m WHERE m.id = b.id);
DELETE FROM personal_access_token p WHERE NOT EXISTS (
  SELECT 1 FROM {SCHEMA}.before_personal_access_token b WHERE p.id = b.id);
DELETE FROM daemon_token p WHERE NOT EXISTS (
  SELECT 1 FROM {SCHEMA}.before_daemon_token b WHERE p.id = b.id);
UPDATE personal_access_token p SET revoked=b.revoked FROM {SCHEMA}.before_personal_access_token b
WHERE p.id=b.id AND p.revoked IS DISTINCT FROM b.revoked;
UPDATE daemon_token d SET expires_at=b.expires_at FROM {SCHEMA}.before_daemon_token b
WHERE d.id=b.id AND d.expires_at IS DISTINCT FROM b.expires_at;
UPDATE task_token t SET expires_at=b.expires_at FROM {SCHEMA}.before_task_token b
WHERE t.id=b.id AND t.expires_at IS DISTINCT FROM b.expires_at;
DO $$ BEGIN
  IF to_regclass('{SCHEMA}.seed_user') IS NOT NULL THEN
    DELETE FROM member WHERE user_id IN (SELECT id FROM {SCHEMA}.seed_user);
    DELETE FROM "user" WHERE id IN (SELECT id FROM {SCHEMA}.seed_user);
  END IF;
END $$;
DROP SCHEMA {SCHEMA} CASCADE;
COMMIT;
"""


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=("apply", "rollback"))
    parser.add_argument("--pg", required=True)
    parser.add_argument("--uploads", required=True)
    parser.add_argument("--postgres", required=True)
    parser.add_argument("--inputs", type=Path)
    parser.add_argument("--seed-workspace", help="generate fresh rehearsal inputs for this workspace UUID")
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--server-url")
    parser.add_argument("--app-url")
    args = parser.parse_args()
    os.umask(0o077)
    try:
        container = check_target(args)
        args.output = args.output.parent.resolve(strict=True) / args.output.name
        proof = args.output / "target.json"
        target = {"pg": args.pg, "uploads": args.uploads, "container": container}
        if args.action == "rollback":
            if args.seed_workspace:
                raise RotationError("--seed-workspace is only valid with apply")
            if args.output.is_symlink():
                raise RotationError("output directory must not be a symlink")
            receipt = json.loads(private_input(args.output, proof.name))
            run_id = receipt.pop("run_id", "")
            if receipt != target or not re.fullmatch(r"[a-f0-9]{32}", run_id):
                raise RotationError("output does not belong to these QA volumes and container")
            query(container, rollback_sql(run_id))
            (args.output / "READY").unlink(missing_ok=True)
            print("QA rollback OK. Rotated configuration is no longer ready.")
            return
        if not args.inputs or not args.server_url or not args.app_url:
            raise RotationError("apply requires private input copies and both loopback QA URLs")
        for url in (args.server_url, args.app_url):
            parsed = urlsplit(url)
            if (parsed.scheme not in ("http", "https") or parsed.hostname not in ("127.0.0.1", "::1") or
                    not parsed.port or parsed.username or parsed.password or parsed.path not in ("", "/") or
                    parsed.query or parsed.fragment):
                raise RotationError("both QA URLs must be loopback HTTP(S) origins with explicit ports")
        # Publish a private recovery directory before touching the DB. READY is
        # created only after commit, so an interrupted apply is never usable.
        if args.seed_workspace and os.path.lexists(args.output):
            raise RotationError("output directory already exists")
        seed = seed_inputs(args) if args.seed_workspace else None
        args.output.mkdir(mode=0o700)
        replacements = prepare(args, args.output)
        run_id = secrets.token_hex(16)
        write_private(proof, json.dumps({**target, "run_id": run_id}))
        query(container, apply_sql(replacements, run_id, seed))
        write_private(args.output / "READY", "use these copies only for the QA stack\n")
        print(f"QA rotation OK. New distinct credentials: {len(replacements)}.")
    except RotationError as exc:
        parser.exit(1, f"QA rotation stopped: {exc}.\n")
    except (OSError, ValueError, TypeError, AttributeError, KeyError, subprocess.TimeoutExpired):
        parser.exit(1, "QA rotation stopped. Check the target, private inputs and DB state before retrying.\n")


if __name__ == "__main__":
    main()
