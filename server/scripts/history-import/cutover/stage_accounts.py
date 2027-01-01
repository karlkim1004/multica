#!/usr/bin/env python3
"""Build the private screen accounts file from staged DB identities."""

import argparse
import hashlib
import json
import os
import secrets
import shutil
import subprocess
import uuid
from pathlib import Path


def psql(container: str, database: str, sql: str) -> str:
    result = subprocess.run(
        ["docker", "exec", "-i", container, "psql", "-XqAt", "-v", "ON_ERROR_STOP=1",
         "-U", "postgres", "-d", database],
        input=sql, text=True, capture_output=True, check=True,
    )
    return result.stdout.strip()


def quote(value: str) -> str:
    return "'" + value.replace("'", "''") + "'"


def account_users(container: str, database: str, rows: list[list[str]]) -> dict[str, str]:
    email_literals = ",".join(quote(row[0].lower()) for row in rows)
    output = psql(container, database, f'SELECT lower(email) || E\'\\t\' || id FROM "user" WHERE lower(email) IN ({email_literals});')
    found = {}
    for line in output.splitlines():
        email, user_id = line.split("\t", 1)
        found[email] = str(uuid.UUID(user_id))
    if set(found) != {row[0].lower() for row in rows}:
        raise RuntimeError("staged user lookup did not return both expected identities")
    return found


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--input", type=Path, required=True)
    parser.add_argument("--current", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--manifest", type=Path, required=True)
    parser.add_argument("--home-root", type=Path, required=True)
    parser.add_argument("--server-url", default="http://127.0.0.1:8080")
    parser.add_argument("--container", required=True)
    parser.add_argument("--database", required=True)
    parser.add_argument("action", choices=("apply", "rollback"))
    args = parser.parse_args()

    if args.action == "rollback":
        if not args.manifest.exists():
            print("screen account rollback ok (nothing to restore)")
            return
        manifest = json.loads(args.manifest.read_text())
        for token in manifest.get("inserted_tokens", []):
            try:
                psql(args.container, args.database,
                     f"DELETE FROM personal_access_token WHERE user_id='{token['user_id']}'::uuid "
                     f"AND token_hash={quote(token['token_hash'])};")
            except subprocess.CalledProcessError:
                # A removed disposable database has no token rows left to clean.
                pass
        for home in manifest.get("created_homes", []):
            path = Path(home)
            if path.is_dir() and path.parent.resolve() == args.home_root.resolve():
                shutil.rmtree(path)
        if manifest.get("output_created"):
            args.output.unlink(missing_ok=True)
        args.manifest.unlink(missing_ok=True)
        print("screen account rollback ok")
        return

    prior_manifest = json.loads(args.manifest.read_text()) if args.manifest.exists() else {}
    rows = [line.split("\t") for line in args.input.read_text().splitlines()]
    if len(rows) != 2 or any(len(row) != 4 for row in rows):
        raise SystemExit("STOP: expected exactly two staged account rows")
    current = json.loads(args.current.read_text())
    if not isinstance(current, dict):
        raise SystemExit("STOP: current screen accounts are invalid")
    previous = json.loads(args.output.read_text()) if args.output.exists() else {}
    if not isinstance(previous, dict):
        raise SystemExit("STOP: staged screen accounts are invalid")

    users = account_users(args.container, args.database, rows)
    source_by_email = {str(value.get("google_email", "")).strip().lower(): value
                       for value in current.values() if isinstance(value, dict)}
    previous_by_email = {str(value.get("google_email", "")).strip().lower(): value
                         for value in previous.values() if isinstance(value, dict)}
    result: dict[str, dict] = {}
    inserted_hashes: list[dict[str, str]] = []
    created_homes: list[str] = []

    args.home_root.mkdir(parents=True, exist_ok=True, mode=0o700)
    args.home_root.chmod(0o700)
    for index, row in enumerate(rows, 1):
        email, _name, workspace_id, _role = row
        email = email.lower()
        user_id = users[email]
        account = source_by_email.get(email)
        if account is None:
            account = previous_by_email.get(email)
        if account is None:
            token = "mul_" + secrets.token_hex(20)
            home = args.home_root / user_id
            if home.exists() and not home.is_dir():
                raise RuntimeError("account home path is not a directory")
            if not home.exists():
                home.mkdir(mode=0o700)
                created_homes.append(str(home))
            home.chmod(0o700)
            salt = secrets.token_hex(16)
            password = secrets.token_urlsafe(32)
            account = {
                "salt": salt,
                "password_hash": hashlib.pbkdf2_hmac(
                    "sha256", password.encode(), bytes.fromhex(salt), 600_000
                ).hex(),
                "home": str(home),
                "profile": f"cutover-account-{user_id}",
                "workspace_id": workspace_id,
                "token": token,
                "writes": True,
                "google_email": email,
            }
        else:
            account = dict(account)
            token = account.get("token", "")
            if not token or account.get("workspace_id") != workspace_id:
                raise RuntimeError("screen account token or workspace does not match staged identity")
            account["google_email"] = email

        if email in source_by_email:
            token_hash = hashlib.sha256(account["token"].encode()).hexdigest()
            present = psql(args.container, args.database,
                           f"SELECT EXISTS (SELECT 1 FROM personal_access_token WHERE token_hash={quote(token_hash)} AND revoked=FALSE);")
            if present != "t":
                raise RuntimeError("existing screen token is absent from the isolated database")
        else:
            token = account["token"]
            token_hash = hashlib.sha256(token.encode()).hexdigest()
            found = psql(args.container, args.database,
                         f"SELECT EXISTS (SELECT 1 FROM personal_access_token WHERE token_hash={quote(token_hash)});")
            if found != "t":
                inserted = psql(args.container, args.database,
                    "INSERT INTO personal_access_token (user_id,name,token_hash,token_prefix,expires_at,is_external_relay) "
                    f"VALUES ('{user_id}'::uuid,'NEX-1957 cutover screen',{quote(token_hash)},{quote(token[:12])},now()+interval '1 year',false) "
                    "ON CONFLICT (token_hash) DO NOTHING RETURNING id;")
                if inserted:
                    inserted_hashes.append({"user_id": user_id, "token_hash": token_hash})

        account["server_url"] = args.server_url
        result[f"account{index}"] = account

    manifest = {
        "inserted_tokens": prior_manifest.get("inserted_tokens", []) + inserted_hashes,
        "created_homes": prior_manifest.get("created_homes", []) + created_homes,
        "output_created": prior_manifest.get("output_created", not args.output.exists()),
    }
    args.output.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    tmp = args.output.with_name(f".{args.output.name}.{secrets.token_hex(6)}")
    tmp.write_text(json.dumps(result, indent=2) + "\n")
    tmp.chmod(0o600)
    os.replace(tmp, args.output)
    args.manifest.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    args.manifest.write_text(json.dumps(manifest) + "\n")
    args.manifest.chmod(0o600)
    print("staged screen accounts ready (2 identities)")


if __name__ == "__main__":
    try:
        main()
    except (OSError, ValueError, subprocess.CalledProcessError, RuntimeError) as exc:
        raise SystemExit(f"STOP: screen account staging failed ({type(exc).__name__})") from None
