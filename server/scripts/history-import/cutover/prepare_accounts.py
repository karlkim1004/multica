#!/usr/bin/env python3
"""Create the two private NEX-1957 staging inputs without printing account data."""

import argparse
import getpass
import hashlib
import json
import os
import re
import secrets
import uuid
import tempfile
from pathlib import Path
from urllib.parse import urlsplit


EMAIL = re.compile(r"[^\s@]+@[^\s@]+\.[^\s@]+\Z")
ROLES = {"owner", "admin", "member"}


def private_text(prompt: str) -> str:
    return getpass.getpass(prompt).strip()


def ask_account(index: int, workspace_id: str) -> tuple[list[str], dict[str, object]]:
    email = private_text(f"Account {index} Google email (hidden): ").lower()
    name = private_text(f"Account {index} display name (hidden): ")
    role = input(f"Account {index} role [member]: ").strip().lower() or "member"
    home = Path(input(f"Account {index} dedicated CLI home: ").strip())
    profile = input(f"Account {index} dedicated CLI profile: ").strip()
    server_url = input(f"Account {index} loopback server URL: ").strip()
    token = private_text(f"Account {index} dedicated CLI token (hidden): ")

    parsed = urlsplit(server_url)
    try:
        uuid.UUID(workspace_id)
    except ValueError:
        raise ValueError("workspace ID must be a UUID") from None
    if not EMAIL.fullmatch(email) or not name or any(c in name for c in "\t\r\n"):
        raise ValueError("invalid private account identity")
    if role not in ROLES or not home.is_absolute() or not home.is_dir():
        raise ValueError("invalid role or dedicated CLI home")
    if (parsed.scheme != "http" or parsed.hostname != "127.0.0.1" or not parsed.port or parsed.username
            or parsed.password or parsed.path or parsed.query or parsed.fragment):
        raise ValueError("server URL must be a loopback HTTP origin")
    if not profile or not token:
        raise ValueError("dedicated CLI profile and token are required")

    salt = secrets.token_hex(16)
    random_password = secrets.token_urlsafe(32)
    password_hash = hashlib.pbkdf2_hmac(
        "sha256", random_password.encode(), bytes.fromhex(salt), 600_000
    ).hex()
    auth = {
        "salt": salt,
        "password_hash": password_hash,
        "home": str(home),
        "profile": profile,
        "server_url": server_url,
        "workspace_id": workspace_id,
        "token": token,
        "writes": True,
        "google_email": email,
    }
    return [email, name, workspace_id, role], auth


def write_private(path: Path, content: str, replace: bool) -> None:
    if path.exists() and not replace:
        raise FileExistsError(f"refusing to overwrite existing {path.name}; use --replace")
    fd, temp_name = tempfile.mkstemp(prefix=f".{path.name}.", dir=path.parent)
    temp = Path(temp_name)
    try:
        os.fchmod(fd, 0o600)
        with os.fdopen(fd, "w", encoding="utf-8") as out:
            out.write(content)
            out.flush()
            os.fsync(out.fileno())
        os.replace(temp, path)
    finally:
        temp.unlink(missing_ok=True)


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--stage-root", type=Path, required=True)
    parser.add_argument("--workspace-id", required=True)
    parser.add_argument("--replace", action="store_true")
    args = parser.parse_args()

    try:
        stage = args.stage_root.resolve()
        stage.mkdir(mode=0o700, parents=True, exist_ok=True)
        stage.chmod(0o700)
        rows, accounts = [], {}
        for index in (1, 2):
            row, auth = ask_account(index, args.workspace_id)
            key = f"account{index}"
            rows.append(row)
            accounts[key] = auth
        emails = [row[0] for row in rows]
        if len(set(emails)) != 2:
            raise ValueError("two different Google emails are required")
        homes = [account["home"] for account in accounts.values()]
        profiles = [account["profile"] for account in accounts.values()]
        tokens = [account["token"] for account in accounts.values()]
        if any(len(set(values)) != 2 for values in (homes, profiles, tokens)):
            raise ValueError("accounts must use separate CLI homes, profiles, and tokens")

        tsv = "".join("\t".join(row) + "\n" for row in rows)
        json_text = json.dumps(accounts, indent=2) + "\n"
        if not args.replace and any((stage / name).exists() for name in ("accounts.tsv", "screen-accounts.json")):
            raise FileExistsError("refusing to overwrite existing staged account files; use --replace")
        write_private(stage / "accounts.tsv", tsv, args.replace)
        write_private(stage / "screen-accounts.json", json_text, args.replace)
    except (OSError, ValueError) as exc:
        raise SystemExit(f"STOP: {exc}") from None
    print("Prepared two private account inputs (mode 0600).")


if __name__ == "__main__":
    main()
