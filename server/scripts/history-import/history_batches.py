#!/usr/bin/env python3
"""Build and run full-history import batches for the isolated NEX-4149 rehearsal.

This tool never connects to a source database. `dump-sql` and `target-sql` print
read-only queries for the operator to run; `build` consumes their output.
"""
import argparse
import hashlib
import json
import subprocess
import sys
from collections import Counter
from graphlib import TopologicalSorter
from pathlib import Path
from uuid import UUID, uuid5

from history_import import TABLES, V2_PSQL

LINKS = ("issue_id", "comment_id", "chat_session_id", "chat_message_id")
SYSTEM = "00000000-0000-0000-0000-000000000000"
READ_ONLY = "\\set ON_ERROR_STOP on\nBEGIN TRANSACTION ISOLATION LEVEL REPEATABLE READ READ ONLY;\n"


def dump_sql(workspace):
    """One snapshot, one JSON object per row. Attachments come from the table itself."""
    workspace = UUID(workspace)
    sources = {
        "issue": f"issue x WHERE x.workspace_id = '{workspace}'",
        "comment": f"comment x WHERE x.workspace_id = '{workspace}'",
        "chat_session": f"chat_session x WHERE x.workspace_id = '{workspace}'",
        "chat_message": ("chat_message x JOIN chat_session s ON s.id = x.chat_session_id "
                         f"WHERE s.workspace_id = '{workspace}'"),
        "attachment": f"attachment x WHERE x.workspace_id = '{workspace}'",
    }
    queries = [f"SELECT json_build_object('table', '{table}', 'row', to_jsonb(x)) FROM {source};"
               for table, source in sources.items()]
    # Agents: identity columns only. Instructions, env and runtime are never read.
    queries.append("SELECT json_build_object('table', 'agent', 'row', json_build_object("
                   "'id', id, 'name', name, 'created_at', created_at)) "
                   f"FROM agent WHERE workspace_id = '{workspace}';")
    counts = ", ".join(f"'{table}', (SELECT count(*) FROM {source})" for table, source in sources.items())
    queries.append(f"SELECT json_build_object('table', 'counts', 'row', json_build_object({counts}, "
                   "'attachment_other_workspaces', (SELECT count(*) FROM attachment "
                   f"WHERE workspace_id <> '{workspace}')));")
    return READ_ONLY + "\n".join(queries) + "\nCOMMIT;\n"


def target_sql(workspace):
    workspace = UUID(workspace)
    return READ_ONLY + f"""SELECT json_build_object(
  'workspace', w.id, 'issue_counter', w.issue_counter,
  'agents', coalesce((SELECT json_agg(json_build_object('id', id, 'name', name))
                      FROM agent WHERE workspace_id = w.id), '[]'),
  'members', coalesce((SELECT json_agg(user_id) FROM member WHERE workspace_id = w.id), '[]'),
  'issues', coalesce((SELECT json_agg(json_build_object('id', id, 'number', number))
                      FROM issue WHERE workspace_id = w.id), '[]'))
FROM workspace w WHERE w.id = '{workspace}';
COMMIT;
"""


def read_dump(path):
    rows = {table: [] for table in (*TABLES, "agent")}
    counts = None
    with path.open(encoding="utf-8") as stream:
        for line in stream:
            if not line.startswith("{"):
                continue
            item = json.loads(line)
            if item["table"] == "counts":
                counts = item["row"]
            else:
                rows[item["table"]].append(item["row"])
    # The counts line is emitted last, so a truncated dump cannot pass.
    if counts is None or any(counts[table] != len(rows[table]) for table in TABLES):
        raise ValueError("source dump is incomplete")
    for table in rows:
        rows[table].sort(key=lambda row: (row["created_at"], row["id"]))
    return rows, counts


def parents_first(rows, key):
    by_id = {row["id"]: row for row in rows}
    graph = TopologicalSorter()
    for row_id, row in by_id.items():
        graph.add(row_id, *([row[key]] if row[key] in by_id else []))
    return [by_id[row_id] for row_id in graph.static_order()]


def source_path(files_root, url):
    if not url.startswith("/uploads/"):
        raise ValueError("attachment url is not a local upload")
    key = url.removeprefix("/uploads/")
    path = (files_root / key).resolve()
    if not path.is_relative_to(files_root):
        raise ValueError("attachment url escapes the files root")
    return key, path


def number_conflicts(source_issues, target):
    """Existing target issues keep their UUID and move above every used number."""
    source_ids = {row["id"] for row in source_issues}
    if source_ids & {row["id"] for row in target["issues"]}:
        raise ValueError("source issue IDs already exist in the target")
    used = {row["number"] for row in source_issues}
    if len(used) != len(source_issues):
        raise ValueError("duplicate issue number in the source")
    top = max([*used, *(row["number"] for row in target["issues"]), target["issue_counter"], 0])
    moved = sorted((row for row in target["issues"] if row["number"] in used), key=lambda r: r["number"])
    return [{"id": row["id"], "from": row["number"], "to": top + index}
            for index, row in enumerate(moved, 1)]


def build(rows, target, mapping, ledger, files_root):
    """Return (ordered batch contents without batch limits, report)."""
    workspace = str(UUID(mapping["target_workspace"]))
    if target["workspace"] != workspace:
        raise ValueError("target dump is for another workspace")
    users = mapping.get("users", {})
    unlinked = set(mapping.get("unlinked_users", []))
    agents = mapping.get("agents", {})
    if unlinked & users.keys():
        raise ValueError("a user cannot be both mapped and unlinked")
    if set(users.values()) - set(target["members"]):
        raise ValueError("mapped user is not a target member")
    target_agents = {row["id"] for row in target["agents"]}
    if set(agents.values()) - target_agents:
        raise ValueError("mapped agent is not in the target")
    affected = Counter()

    def identity(kind, source, table):
        if kind == "system":
            return SYSTEM
        if kind == "agent":
            return agents.get(source, source)
        if source in users:
            return users[source]
        if source in unlinked:
            affected[table] += 1
            return source
        raise ValueError(f"member without a mapping decision in {table}")

    # chat_session.creator_id is a NOT NULL FK: these sessions cannot be stored.
    skipped_sessions = {r["id"] for r in rows["chat_session"] if r["creator_id"] in unlinked}
    skipped_messages = {r["id"] for r in rows["chat_message"] if r["chat_session_id"] in skipped_sessions}
    identity_exceptions = {
        "chat_session": sorted(skipped_sessions), "chat_message": sorted(skipped_messages),
        "attachment": sorted(r["id"] for r in rows["attachment"]
                             if r.get("chat_session_id") in skipped_sessions
                             or r.get("chat_message_id") in skipped_messages),
    }

    out = {table: [] for table in TABLES}
    for row in parents_first(rows["issue"], "parent_issue_id"):
        out["issue"].append(dict(
            id=row["id"], workspace_id=workspace, parent_issue_id=row["parent_issue_id"],
            creator_type=row["creator_type"],
            creator_id=identity(row["creator_type"], row["creator_id"], "issue"),
            **{key: row[key] for key in ("title", "description", "status", "priority", "number",
                                         "created_at", "updated_at")},
            metadata=row.get("metadata") or {}))
    for row in parents_first(rows["comment"], "parent_id"):
        out["comment"].append(dict(
            id=row["id"], workspace_id=workspace, issue_id=row["issue_id"], parent_id=row["parent_id"],
            author_type=row["author_type"],
            author_id=identity(row["author_type"], row["author_id"], "comment"),
            **{key: row[key] for key in ("type", "content", "created_at", "updated_at")}))
    sessions = {}
    for row in rows["chat_session"]:
        if row["id"] in skipped_sessions:
            continue
        sessions[row["id"]] = session = dict(
            id=row["id"], workspace_id=workspace,
            creator_id=identity("member", row["creator_id"], "chat_session"),
            agent_id=identity("agent", row["agent_id"], "chat_session"),
            **{key: row[key] for key in ("title", "status", "created_at", "updated_at")})
        out["chat_session"].append(session)
    for row in rows["chat_message"]:
        if row["id"] in skipped_messages:
            continue
        sender = None
        if row["role"] == "assistant":
            sender = {"type": "agent", "id": sessions[row["chat_session_id"]]["agent_id"]}
        elif row.get("sender_id") in users:
            sender = {"type": "member", "id": users[row["sender_id"]]}
        elif row.get("sender_id"):
            identity("member", row["sender_id"], "chat_message_sender")  # unlinked: stays null
        out["chat_message"].append(dict(
            id=row["id"], chat_session_id=row["chat_session_id"], role=row["role"], sender=sender,
            content=row["content"], created_at=row["created_at"]))

    lost = {}
    for item in ledger:
        if item["id"] in lost:
            raise ValueError("duplicate ID in the exception ledger")
        lost[item["id"]] = item
    if lost.keys() - {row["id"] for row in rows["attachment"]}:
        raise ValueError("exception ledger has IDs that are not in the source")
    excepted, sizes = [], {}
    for row in rows["attachment"]:
        if row["id"] in identity_exceptions["attachment"]:
            continue
        key, path = source_path(files_root, row["url"])
        links = {name: row.get(name) for name in LINKS}
        if row["id"] in lost:
            if path.exists():
                raise ValueError("an excepted attachment has a file: review the ledger")
            if lost[row["id"]]["declared_bytes"] != row["size_bytes"]:
                raise ValueError("exception ledger size differs from the source")
            excepted.append(dict(id=row["id"], **links, size_bytes=row["size_bytes"],
                                 http_status=404, filename=row["filename"]))
            continue
        # A new missing file is a failure, never an automatic exception.
        if not path.is_file():
            raise ValueError(f"attachment file missing outside the ledger: {row['id']}")
        with path.open("rb") as stream:
            digest = hashlib.file_digest(stream, "sha256").hexdigest()
        if path.stat().st_size != row["size_bytes"]:
            raise ValueError(f"attachment size differs from the source: {row['id']}")
        sizes[row["id"]] = row["size_bytes"]
        out["attachment"].append(dict(
            id=row["id"], workspace_id=workspace, **links, uploader_type=row["uploader_type"],
            uploader_id=identity(row["uploader_type"], row["uploader_id"], "attachment"),
            filename=row["filename"], content_type=row["content_type"], created_at=row["created_at"],
            source_key=key, sha256=digest))

    referenced = ({r["creator_id"] for r in out["issue"] if r["creator_type"] == "agent"}
                  | {r["author_id"] for r in out["comment"] if r["author_type"] == "agent"}
                  | {r["agent_id"] for r in out["chat_session"]}
                  | {r["uploader_id"] for r in out["attachment"] if r["uploader_type"] == "agent"})
    source_agents = {row["id"]: row for row in rows["agent"]}
    names = {row["name"] for row in target["agents"]}
    archived = []
    listed = set(mapping.get("archive_agents", []))
    for agent_id in sorted((referenced | listed) - target_agents):
        source = source_agents.get(agent_id, {})
        name = source.get("name") or f"archived-{agent_id[:8]}"
        if name in names:
            name = f"{name} (archived {agent_id[:8]})"
        names.add(name)
        archived.append(dict(id=agent_id, workspace_id=workspace, name=name,
                             created_at=source.get("created_at") or "1970-01-01T00:00:00+00:00"))

    renumber = number_conflicts(rows["issue"], target)
    counter = max([target["issue_counter"], *(r["number"] for r in out["issue"]),
                   *(r["to"] for r in renumber)])
    prepare = dict(archived_agent=archived, renumber=renumber,
                   issue_counter={"workspace_id": workspace, "to": counter})
    report = {
        "source": {table: len(rows[table]) for table in TABLES},
        "planned": {table: len(out[table]) for table in TABLES},
        "attachment_404_exceptions": len(excepted),
        "attachment_without_parent": sum(not any(r[k] for k in LINKS) for r in out["attachment"]),
        "identity_exceptions": {table: len(ids) for table, ids in identity_exceptions.items()},
        "unlinked_member_rows_kept": dict(sorted(affected.items())),
        "archived_agents": len(archived),
        "archived_agents_not_listed": sum(row["id"] not in listed for row in archived),
        "archived_agents_absent_from_source": len(listed - source_agents.keys()),
        "number_conflicts": len(renumber),
    }
    ids = {table: {"imported": [r["id"] for r in out[table]],
                   "excepted": identity_exceptions.get(table, [])
                   + ([r["id"] for r in excepted] if table == "attachment" else [])}
           for table in TABLES}
    for table in TABLES:
        if Counter(r["id"] for r in rows[table]) != Counter(ids[table]["imported"] + ids[table]["excepted"]):
            raise ValueError(f"{table} reconciliation failed")
    return prepare, out, excepted, sizes, sorted(unlinked), ids, report


def chunks(rows, max_rows, max_bytes, sizes):
    batch, used = [], 0
    for row in rows:
        size = sizes.get(row["id"], 0)
        if batch and (len(batch) >= max_rows or used + size > max_bytes):
            yield batch
            batch, used = [], 0
        batch.append(row)
        used += size
    if batch:
        yield batch


def write_batches(out_dir, run, built, max_rows, max_bytes):
    prepare, out, excepted, sizes, unlinked, ids, report = built
    out_dir.mkdir(mode=0o700)
    empty = {"version": 2, **{table: [] for table in TABLES},
             "source_attachment_ids": [], "attachment_exceptions": []}
    manifests = [{**empty, **prepare}]
    for table in TABLES:
        for part in chunks(out[table], max_rows, max_bytes, sizes):
            manifests.append({**empty, table: part, "unlinked_member_ids": unlinked,
                              "source_attachment_ids": [r["id"] for r in part] if table == "attachment" else []})
    # The ledger gets its own batch, after the parents it names.
    if excepted:
        manifests.append({**empty, "source_attachment_ids": [r["id"] for r in excepted],
                          "attachment_exceptions": excepted})
    batches = []
    for index, manifest in enumerate(manifests):
        name = f"{index:05d}.json"
        (out_dir / name).write_text(json.dumps(manifest, ensure_ascii=False), encoding="utf-8")
        batches.append({"file": name, "batch": str(uuid5(run, name))})
    report["batches"] = len(batches)
    (out_dir / "index.json").write_text(json.dumps({"batches": batches, "ids": ids, "report": report}))
    return report


def run_batches(operation, out_dir, upload_root, files_root=None):
    index = json.loads((out_dir / "index.json").read_text())
    batches = index["batches"] if operation == "apply" else index["batches"][::-1]
    script = Path(__file__).with_name("history_import.py")
    pending = out_dir / "pending.json"
    totals = Counter()
    for entry in batches:
        command = [sys.executable, str(script), "rollback", "--batch", entry["batch"],
                   "--upload-root", str(upload_root)]
        if operation == "apply":
            manifest = json.loads((out_dir / entry["file"]).read_text(encoding="utf-8"))
            # Bytes are loaded one batch at a time so they are not stored twice on disk.
            for row in manifest["attachment"]:
                row["data_hex"] = (files_root / row["source_key"]).read_bytes().hex()
            pending.write_text(json.dumps(manifest, ensure_ascii=False), encoding="utf-8")
            command[2] = "import"
            command += ["--manifest", str(pending)]
        try:
            result = subprocess.run(command, capture_output=True, text=True)
        finally:
            pending.unlink(missing_ok=True)
        if result.returncode:
            raise ValueError(f"batch {entry['file']} failed: {result.stderr.strip()}")
        for line in result.stdout.splitlines():
            item = json.loads(line)
            totals["inserted"] += item.get("inserted", 0)
            totals["deleted"] += item.get("deleted", 0)
    return {"operation": operation, "batches": len(batches), **totals}


def verify(out_dir):
    """Compare the committed rows in the isolated target with the planned IDs."""
    index = json.loads((out_dir / "index.json").read_text())
    batches = ",".join(f"'{UUID(entry['batch'])}'" for entry in index["batches"])
    result = {}
    for table in TABLES:
        query = (f"SELECT r.row_id FROM history_import_row r JOIN {table} t ON t.id = r.row_id "
                 f"WHERE r.table_name = '{table}' AND r.import_batch_id IN ({batches});")
        output = subprocess.run(V2_PSQL, input=query, text=True, capture_output=True, check=True)
        actual = Counter(output.stdout.split())
        planned = Counter(index["ids"][table]["imported"])
        result[table] = dict(
            source=len(planned) + len(index["ids"][table]["excepted"]), imported=sum(actual.values()),
            exceptions=len(index["ids"][table]["excepted"]), missing=sum((planned - actual).values()),
            extra=sum((actual - planned).values()))
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="operation", required=True)
    for name in ("dump-sql", "target-sql"):
        commands.add_parser(name).add_argument("--workspace", required=True)
    make = commands.add_parser("build")
    for name in ("--dump", "--target", "--mapping", "--exceptions", "--files-root", "--out"):
        make.add_argument(name, type=Path, required=True)
    make.add_argument("--run", type=UUID, required=True)
    make.add_argument("--max-rows", type=int, default=2000)
    make.add_argument("--max-bytes", type=int, default=64 * 1024 * 1024)
    for name in ("apply", "rollback", "verify"):
        command = commands.add_parser(name)
        command.add_argument("--out", type=Path, required=True)
        if name != "verify":
            command.add_argument("--upload-root", type=Path, required=True)
        if name == "apply":
            command.add_argument("--files-root", type=Path, required=True)
    args = parser.parse_args()
    try:
        if args.operation == "dump-sql":
            print(dump_sql(args.workspace))
        elif args.operation == "target-sql":
            print(target_sql(args.workspace))
        elif args.operation == "build":
            rows, counts = read_dump(args.dump)
            target = next(json.loads(line) for line in args.target.read_text().splitlines()
                          if line.startswith("{"))
            ledger = [json.loads(line) for line in args.exceptions.read_text().splitlines() if line]
            built = build(rows, target, json.loads(args.mapping.read_text()), ledger,
                          args.files_root.resolve(strict=True))
            built[-1]["attachment_other_workspaces"] = counts["attachment_other_workspaces"]
            print(json.dumps(write_batches(args.out, args.run, built, args.max_rows, args.max_bytes)))
        elif args.operation == "verify":
            result = verify(args.out)
            print(json.dumps(result))
            if any(row["missing"] or row["extra"] for row in result.values()):
                sys.exit(1)
        else:
            print(json.dumps(run_batches(args.operation, args.out, args.upload_root,
                                         getattr(args, "files_root", None))))
    except (OSError, ValueError, KeyError, StopIteration) as error:
        parser.exit(1, f"{type(error).__name__}: {error}\n")


if __name__ == "__main__":
    main()
