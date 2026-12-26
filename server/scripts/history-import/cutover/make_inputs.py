#!/usr/bin/env python3
"""Make the cutover inputs of history_batches.py: mapping.json and the pre-freeze file check.

Like history_batches.py it never connects to a database: the *-sql commands print
read-only queries for the operator, and the other commands read their output.
"""
import argparse
import json
import os
import sys
from pathlib import Path
from uuid import UUID

READ_ONLY = "\\set ON_ERROR_STOP on\nBEGIN TRANSACTION READ ONLY;\n"


def query(kind, workspace):
    workspace = UUID(workspace)
    body = {
        "source-users": "SELECT json_build_object('id', id, 'email', email) FROM \"user\";",
        "target-users": "SELECT json_build_object('id', u.id, 'email', u.email) FROM member m "
                        f"JOIN \"user\" u ON u.id = m.user_id WHERE m.workspace_id = '{workspace}';",
        "attachments": "SELECT json_build_object('id', id, 'url', url, 'size_bytes', size_bytes) "
                       f"FROM attachment WHERE workspace_id = '{workspace}';",
    }[kind]
    return READ_ONLY + body + "\nCOMMIT;\n"


def read_lines(path):
    with path.open(encoding="utf-8") as stream:
        return [json.loads(line) for line in stream if line.startswith("{")]


def referenced_members(dump):
    """Every member ID that history_batches.build asks a mapping decision for."""
    pairs = {"issue": (("creator_type", "creator_id"), ("assignee_type", "assignee_id")),
             "comment": (("author_type", "author_id"),),
             "project": (("creator_type", "creator_id"), ("lead_type", "lead_id")),
             "attachment": (("uploader_type", "uploader_id"),),
             "issue_subscriber": (("user_type", "user_id"),)}
    plain = {"chat_session": "creator_id", "chat_message": "sender_id"}
    found = set()
    for item in dump:
        table, row = item["table"], item["row"]
        found.update(row.get(key) for kind, key in pairs.get(table, ()) if row.get(kind) == "member")
        if table in plain:
            found.add(row.get(plain[table]))
    return found - {None}


def mapping(source_users, target_users, agents, target_workspace, referenced=None):
    """Link people by identical email only; every other referenced person stays unlinked."""
    targets = {}
    for row in target_users:
        email = (row.get("email") or "").strip().lower()
        if email:
            if email in targets:
                raise ValueError("two target members share an email")
            targets[email] = row["id"]
    users = {row["id"]: targets[email] for row in source_users
             if (email := (row.get("email") or "").strip().lower()) in targets}
    if not users:
        raise ValueError("no source user matches a target member")
    everyone = {row["id"] for row in source_users} if referenced is None else referenced
    return {"target_workspace": str(UUID(target_workspace)), "users": users,
            "unlinked_users": sorted(everyone - users.keys()),
            "agents": agents["agents"], "archive_agents": agents["archive_agents"]}


def check_files(attachments, ledger, sizes):
    """Compare source attachment rows with the source files. sizes: relative path -> bytes."""
    lost = {row["id"]: row["declared_bytes"] for row in ledger}
    if len(lost) != len(ledger):
        raise ValueError("duplicate ID in the exception ledger")
    rows = {row["id"]: row for row in attachments}
    report = {"ledger_not_in_source": sorted(lost.keys() - rows.keys()),
              "ledger_file_present": [], "ledger_size_differs": [], "new_missing": [], "size_differs": []}
    for row_id, row in rows.items():
        size = sizes.get(row["url"].removeprefix("/uploads/"))
        if row_id in lost:
            if size is not None:
                report["ledger_file_present"].append(row_id)
            if lost[row_id] != row["size_bytes"]:
                report["ledger_size_differs"].append(row_id)
        elif size is None:
            report["new_missing"].append(row_id)
        elif size != row["size_bytes"]:
            report["size_differs"].append(row_id)
    return {"attachments": len(rows), "ledger": len(lost), **report}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="operation", required=True)
    sql = commands.add_parser("sql")
    sql.add_argument("kind", choices=("source-users", "target-users", "attachments"))
    sql.add_argument("--workspace", required=True)
    make = commands.add_parser("mapping")
    for name in ("--source-users", "--target-users", "--agents", "--out"):
        make.add_argument(name, type=Path, required=True)
    make.add_argument("--target-workspace", required=True)
    make.add_argument("--dump", type=Path)
    check = commands.add_parser("check-files")
    for name in ("--attachments", "--exceptions", "--file-list"):
        check.add_argument(name, type=Path, required=True)
    args = parser.parse_args()
    try:
        if args.operation == "sql":
            print(query(args.kind, args.workspace))
        elif args.operation == "mapping":
            result = mapping(read_lines(args.source_users), read_lines(args.target_users),
                             json.loads(args.agents.read_text()), args.target_workspace,
                             referenced_members(read_lines(args.dump)) if args.dump else None)
            with os.fdopen(os.open(args.out, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600), "w") as stream:
                json.dump(result, stream)
            # Counts only: emails and IDs stay in the files.
            print(json.dumps({key: len(result[key])
                              for key in ("users", "unlinked_users", "agents", "archive_agents")}))
        else:
            sizes = {}
            for line in args.file_list.read_text().splitlines():
                size, _, path = line.partition(" ")
                sizes[path.removeprefix("./")] = int(size)
            if not sizes:
                raise ValueError("empty file list")
            report = check_files(read_lines(args.attachments), read_lines(args.exceptions), sizes)
            print(json.dumps(report))
            if any(value for value in report.values() if isinstance(value, list)):
                sys.exit(1)
    except (OSError, ValueError, KeyError) as error:
        parser.exit(1, f"{type(error).__name__}: {error}\n")


if __name__ == "__main__":
    main()
