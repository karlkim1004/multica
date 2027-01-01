#!/usr/bin/env python3
"""Replace every login that existed before the cutover, in the isolated staging database.

The new server starts with a new signing key, no test accounts and no earlier token. Each token that
a remaining service really uses gets one successor with the same owner and the same lifetime. Values
stay in 0600 files on this host; only hashes reach psql and only counts are printed.

  check     read-only, against the running service: would every consumer get a successor?
  apply     on $STAGE: issue successors, retire the rest, write them into the staged screen accounts
            and a new signing key into the environment file
  show      print the successor of the token with the given hash (for the caller's own config file)
  rollback  put the staged screen accounts back; the staging database and the environment file are
            restored by the steps around this one
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
import re
import secrets
import shutil
import subprocess
import sys
from pathlib import Path

# The same definition as cutover_check.sh, which has to find none of these afterwards.
TEST = (r"u.name IN ('NEX-728 QA','NEX-4430 sub daemon','NEX-3954 Synthetic QA') "
        r"OR u.name ~* '(qa|e2e|synthetic|test)' "
        r"OR u.email ~* '(@multica\.(test|ai)$|@.*\.invalid$|\+(qa|e2e|test))'")
USABLE = ("NOT p.revoked AND NOT p.is_external_relay AND (p.expires_at IS NULL OR p.expires_at > now()) "
          f"AND NOT EXISTS (SELECT 1 FROM \"user\" u WHERE u.id = p.user_id AND ({TEST}))")
RETIRE = f"""
UPDATE personal_access_token SET revoked = true WHERE NOT revoked;
UPDATE task_token SET expires_at = now() WHERE expires_at > now();
UPDATE daemon_token SET expires_at = now() WHERE expires_at > now();
DELETE FROM member WHERE user_id IN (SELECT u.id FROM "user" u WHERE {TEST});
"""


class Stop(Exception):
    """An operator-facing message without configuration values."""


def digest(token: str) -> str:
    return hashlib.sha256(token.encode()).hexdigest()


def psql(container: str, sql: str, *login: str) -> str:
    done = subprocess.run(["docker", "exec", "-i", container, *login], input=sql, text=True, capture_output=True, timeout=120)
    if done.returncode:
        raise Stop("the database refused the credential change")
    return done.stdout.strip()


def staged(sql: str) -> str:
    container, database = os.environ["STAGE"], os.environ["STAGE_DB"]
    if container != "nex4149-postgres" or database != "nex4149_isolated":
        raise Stop("refusing any database other than the isolated staging copy")
    return psql(container, sql, "psql", "-XqAt", "-v", "ON_ERROR_STOP=1", "-U", "postgres", "-d", database)


def live(sql: str) -> str:
    return psql(os.environ["PROJECT"] + "-postgres-1", sql, "sh", "-c",
                'exec psql -XqAt -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"')


def write(path: Path, text: str) -> None:
    temp = path.with_name(f".{path.name}.{secrets.token_hex(6)}")
    with open(os.open(temp, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600), "w", encoding="utf-8") as out:
        out.write(text)
        out.flush()
        os.fsync(out.fileno())
    os.replace(temp, path)


def consumers(screen: Path, profile: Path, extra: list) -> list:
    """Hashes of the tokens that must keep working: both screen accounts, this host's CLI, the Mac's CLI."""
    tokens = [a.get("token", "") for a in json.loads(screen.read_text()).values()] if screen.exists() else []
    tokens.append(json.loads(profile.read_text()).get("token", ""))
    if not all(re.fullmatch(r"mul_[0-9a-f]{40}", t) for t in tokens):
        raise Stop("a consumer does not use a personal access token")
    if not all(re.fullmatch(r"[0-9a-f]{64}", h) for h in extra):
        raise Stop("expected SHA-256 hashes")
    return sorted({*map(digest, tokens), *extra})


def unusable(ask, hashes: list) -> int:
    listed = ",".join(f"'{h}'" for h in hashes)
    return len(hashes) - int(ask(f"SELECT count(*) FROM personal_access_token p WHERE p.token_hash IN ({listed}) AND {USABLE};"))


def apply(args, backup: Path) -> None:
    hashes = consumers(args.screen, args.profile, args.hash)
    missing = unusable(staged, hashes)
    if missing:
        raise Stop(f"{missing} tokens in use are absent, expired, revoked or owned by a test account")
    lines = args.env.read_text(encoding="utf-8").splitlines()
    if sum(line.startswith("JWT_SECRET=") for line in lines) != 1:
        raise Stop("the environment file must set JWT_SECRET exactly once")
    backup.mkdir(parents=True, exist_ok=True, mode=0o700)
    if not (backup / "screen.before.json").exists():
        shutil.copy2(args.screen, backup / "screen.before.json")
    successors = {h: "mul_" + secrets.token_hex(20) for h in hashes}
    write(backup / "successors.json", json.dumps(successors))
    values = ",".join(f"('{old}','{digest(new)}','{new[:12]}')" for old, new in successors.items())
    staged(f"""BEGIN;
CREATE TEMP TABLE successor(old_hash text, new_hash text, prefix text) ON COMMIT DROP;
INSERT INTO successor VALUES {values};
CREATE TEMP TABLE kept ON COMMIT DROP AS SELECT p.*, s.new_hash, s.prefix AS new_prefix
  FROM personal_access_token p JOIN successor s ON s.old_hash = p.token_hash;
{RETIRE}
INSERT INTO personal_access_token (user_id, name, token_hash, token_prefix, expires_at, is_external_relay)
SELECT user_id, name, new_hash, new_prefix, now() + (expires_at - created_at), false FROM kept;
COMMIT;""")
    screen = json.loads(args.screen.read_text())
    for account in screen.values():
        account["token"] = successors[digest(account["token"])]
    write(args.screen, json.dumps(screen, indent=2) + "\n")
    write(args.env, "\n".join("JWT_SECRET=" + secrets.token_hex(32) if line.startswith("JWT_SECRET=") else line for line in lines) + "\n")
    print(f"credentials replaced: {len(successors)} tokens in use, new signing key")


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("action", choices=("check", "apply", "show", "rollback"))
    parser.add_argument("--screen", type=Path, help="screen accounts file")
    parser.add_argument("--profile", type=Path, help="CLI profile on this host")
    parser.add_argument("--env", type=Path, help="compose environment file")
    parser.add_argument("--hash", action="append", default=[], help="SHA-256 of a token used on another host")
    args = parser.parse_args()
    os.umask(0o077)
    backup = Path(os.environ["BACKUP"]) if "BACKUP" in os.environ else None
    try:
        if args.action == "check":
            hashes = consumers(args.screen, args.profile, args.hash)
            missing = unusable(live, hashes)
            if missing:
                raise Stop(f"{missing} of {len(hashes)} tokens in use are absent, expired, revoked or owned by a test account")
            print(f"{len(hashes)} tokens in use")
        elif args.action == "apply":
            apply(args, backup)
        elif args.action == "show":
            print(json.loads((backup / "successors.json").read_text())[args.hash[0]])
        elif (backup / "screen.before.json").exists():
            shutil.copy2(backup / "screen.before.json", args.screen)
        return 0
    except Stop as exc:
        print(f"STOP: {exc}", file=sys.stderr)
    except (OSError, ValueError, KeyError, TypeError, AttributeError, subprocess.SubprocessError) as exc:
        print(f"STOP: credential {args.action} failed ({type(exc).__name__})", file=sys.stderr)
    return 1


if __name__ == "__main__":
    raise SystemExit(main())
