#!/usr/bin/env python3
"""Import the NEX-4111 SQLite rehearsal export into a disposable PostgreSQL copy."""
import argparse
import hashlib
import json
import subprocess
from pathlib import Path
from uuid import UUID

TABLES = ("issue", "comment", "chat_session", "chat_message", "attachment")
DATABASE = "nex4129_isolated"
PSQL = ["docker", "exec", "-i", "nex4129-postgres", "psql", "-XqAt",
        "-v", "ON_ERROR_STOP=1", "-U", "postgres", "-d", DATABASE]

BEGIN = """
BEGIN;
SELECT pg_advisory_xact_lock(4129);
DO $guard$
BEGIN
    IF current_database() <> 'nex4129_isolated'
       OR NOT EXISTS (SELECT FROM history_import_isolation WHERE purpose = 'NEX-4129') THEN
        RAISE EXCEPTION 'isolated database marker missing';
    END IF;
END $guard$;
SET LOCAL multica.workspace_teardown = 'on';
CREATE TABLE IF NOT EXISTS history_import_row (
    import_batch_id uuid NOT NULL,
    table_name text NOT NULL CHECK (table_name IN
        ('issue','comment','chat_session','chat_message','attachment')),
    row_id uuid NOT NULL,
    attachment_data bytea,
    PRIMARY KEY (table_name, row_id),
    CHECK ((table_name = 'attachment') = (attachment_data IS NOT NULL))
);
CREATE TABLE IF NOT EXISTS history_import_batch (
    id uuid PRIMARY KEY,
    payload_digest text NOT NULL
);
CREATE TEMP TABLE history_before ON COMMIT DROP AS
SELECT (SELECT count(*) FROM inbox_item) AS notifications,
       (SELECT count(*) FROM agent_task_queue) AS tasks,
       (SELECT count(*) FROM issue_child_event) AS child_events;
"""

END = """
DO $effects$
BEGIN
    IF EXISTS (SELECT FROM history_before
        WHERE notifications <> (SELECT count(*) FROM inbox_item)
           OR tasks <> (SELECT count(*) FROM agent_task_queue)
           OR child_events <> (SELECT count(*) FROM issue_child_event)) THEN
        RAISE EXCEPTION 'unexpected notification, task or child event';
    END IF;
END $effects$;
SELECT json_build_object('inbox_before', notifications, 'inbox_after',
    (SELECT count(*) FROM inbox_item), 'tasks_before', tasks, 'tasks_after',
    (SELECT count(*) FROM agent_task_queue), 'child_events_before', child_events,
    'child_events_after', (SELECT count(*) FROM issue_child_event)) FROM history_before;
COMMIT;
"""

# Block deletion if it would mutate an untracked row through a foreign key.
GUARD_REFERENCES = """
DO $references$
DECLARE
    fk record;
    matched boolean;
BEGIN
    FOR fk IN
        SELECT conrelid::regclass AS source, c.relname AS source_name,
               att.attname AS source_column, t.relname AS target_name,
               con.confkey, con.conkey, target_att.attname AS target_column
        FROM pg_constraint con
        JOIN pg_class c ON c.oid = con.conrelid
        JOIN pg_class t ON t.oid = con.confrelid
        JOIN pg_attribute att ON att.attrelid = con.conrelid AND att.attnum = con.conkey[1]
        JOIN pg_attribute target_att ON target_att.attrelid = con.confrelid
             AND target_att.attnum = con.confkey[1]
        WHERE con.contype = 'f' AND con.confrelid IN
            ('issue'::regclass, 'comment'::regclass, 'chat_session'::regclass,
             'chat_message'::regclass, 'attachment'::regclass)
        ORDER BY con.conrelid, con.oid
    LOOP
        IF cardinality(fk.confkey) <> 1 OR cardinality(fk.conkey) <> 1
           OR fk.target_column <> 'id' THEN
            RAISE EXCEPTION 'unsupported referencing foreign key';
        END IF;
        EXECUTE format('LOCK TABLE %s IN SHARE ROW EXCLUSIVE MODE', fk.source);
        EXECUTE format(
            'SELECT EXISTS (SELECT FROM %s s JOIN history_delete d
               ON s.%I = d.row_id AND d.table_name = %L
               WHERE NOT EXISTS (SELECT FROM history_delete own
                  WHERE own.table_name = %L AND own.row_id::text = to_jsonb(s)->>''id''))',
            fk.source, fk.source_column, fk.target_name, fk.source_name
        ) INTO matched;
        IF matched THEN
            RAISE EXCEPTION 'batch has an external reference in %', fk.source;
        END IF;
    END LOOP;
END $references$;
"""


def literal(value):
    if value is None:
        return "NULL"
    if isinstance(value, int):
        return str(value)
    return f"convert_from(decode('{str(value).encode().hex()}', 'hex'), 'UTF8')"


def insert(table, columns, values):
    args = ", ".join(
        literal(value) + ("::uuid" if col == "id" or col.endswith("_id") else
                          "::timestamptz" if col.endswith("_at") else
                          "::jsonb" if col == "metadata" else "")
        for col, value in zip(columns.split(", "), values, strict=True)
    )
    return f"INSERT INTO {table} ({columns}) VALUES ({args});"


def fixture_records(fixture, mapping):
    workspace = str(UUID(mapping["workspace"]))
    agents = mapping["agents"]
    users = mapping["users"]

    def agent(source):
        return str(UUID(agents[source]))

    issue = fixture["issue_details"]
    for row_id, parent, creator, title, body in fixture["issues"]:
        yield "issue", row_id, (
            "id, workspace_id, creator_type, creator_id, title, description, status, priority, "
            "number, created_at, updated_at, last_activity_at, metadata",
            (row_id, workspace, "agent", agent(creator), title, body, issue["status"],
             issue["priority"], issue["number"], issue["created_at"], issue["updated_at"],
             issue["updated_at"], json.dumps({"history_external_parent": parent})),
        ), None
    for row_id, issue_id, parent, author, timestamp, body in fixture["comments"]:
        yield "comment", row_id, (
            "id, issue_id, parent_id, workspace_id, author_type, author_id, content, created_at, updated_at",
            (row_id, issue_id, parent, workspace, "agent", agent(author), body, timestamp, timestamp),
        ), None
    owners = {}
    for row_id, _, owner, source_agent, title, timestamp, status in fixture["sessions"]:
        owners[row_id] = str(UUID(users[owner]))
        yield "chat_session", row_id, (
            "id, workspace_id, creator_id, agent_id, title, created_at, updated_at, status",
            (row_id, workspace, owners[row_id], agent(source_agent), title, timestamp, timestamp, status),
        ), None
    sessions = {}
    for row_id, session, _, timestamp, role, author, body in fixture["messages"]:
        sessions[row_id] = session
        sender = str(UUID(users[author])) if role == "user" else None
        yield "chat_message", row_id, (
            "id, chat_session_id, role, sender_id, content, created_at",
            (row_id, session, role, sender, body, timestamp),
        ), None
    for row_id, message, blob_hex in fixture["files"]:
        blob = bytes.fromhex(blob_hex)
        session = sessions[message]
        yield "attachment", row_id, (
            "id, workspace_id, chat_session_id, chat_message_id, uploader_type, uploader_id, "
            "filename, url, content_type, size_bytes",
            (row_id, workspace, session, message, "member", owners[session], "fixture.png",
             f"/uploads/history-import/{row_id}.png", "image/png", len(blob)),
        ), blob


def import_batch(batch, fixture, mapping):
    digest = hashlib.sha256(json.dumps([fixture, mapping], sort_keys=True).encode()).hexdigest()
    records = list(fixture_records(fixture, mapping))
    # An identical replay is a no-op. Changed content needs a fresh batch.
    statements = [f"""
DO $validate$
BEGIN
    IF EXISTS (SELECT FROM history_import_batch WHERE id = '{batch}' AND payload_digest <> '{digest}') THEN
        RAISE EXCEPTION 'batch payload changed';
    END IF;
END $validate$;
WITH created AS (
    INSERT INTO history_import_batch VALUES ('{batch}', '{digest}')
    ON CONFLICT DO NOTHING RETURNING id
)
SELECT EXISTS (SELECT FROM created) AS new_batch \\gset
\\if :new_batch
"""]
    for table, row_id, (columns, values), blob in records:
        row_id = UUID(row_id)
        statements.append(insert(table, columns, values))
        data = f"decode('{blob.hex()}', 'hex')" if blob is not None else "NULL"
        statements.append(f"INSERT INTO history_import_row VALUES ('{batch}', '{table}', '{row_id}', {data});")
    statements.extend([
        f"SELECT json_build_object('inserted', {len(records)});",
        "\\else\nSELECT json_build_object('inserted', 0);\n\\endif",
    ])
    return "\n".join(statements)


def rollback_batch(batch):
    statements = [f"""
CREATE TEMP TABLE history_delete ON COMMIT DROP AS
SELECT table_name, row_id FROM history_import_row WHERE import_batch_id = '{batch}';
""", GUARD_REFERENCES]
    for table in reversed(TABLES):
        statements.append(f"""
WITH deleted AS (
    DELETE FROM {table} WHERE id IN (
        SELECT row_id FROM history_delete WHERE table_name = '{table}'
    ) RETURNING id
)
SELECT json_build_object('table', '{table}', 'deleted', count(*)) FROM deleted;
""")
    remaining = " + ".join(
        f"(SELECT count(*) FROM {table} JOIN history_delete d "
        f"ON d.table_name = '{table}' AND d.row_id = {table}.id)"
        for table in TABLES
    )
    statements.append(f"""
SELECT json_build_object('physical_rows_remaining', {remaining});
DELETE FROM history_import_row WHERE import_batch_id = '{batch}';
DELETE FROM history_import_batch WHERE id = '{batch}';
SELECT json_build_object('remaining', count(*)) FROM history_import_row WHERE import_batch_id = '{batch}';
""")
    return "\n".join(statements)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="operation", required=True)
    load = commands.add_parser("import")
    load.add_argument("--fixture", type=Path, required=True)
    load.add_argument("--mapping", type=Path, required=True)
    for command in (load, commands.add_parser("rollback")):
        command.add_argument("--batch", type=UUID, required=True)
    args = parser.parse_args()
    if args.operation == "import":
        sql = import_batch(args.batch, json.loads(args.fixture.read_text()),
                           json.loads(args.mapping.read_text()))
    else:
        sql = rollback_batch(args.batch)
    result = subprocess.run(PSQL, input=BEGIN + sql + "\n" + END, text=True, capture_output=True)
    if result.returncode:
        parser.exit(result.returncode, "배치 트랜잭션 실패. 격리 DB에서 원인을 확인하세요.\n")
    print(result.stdout.strip())


if __name__ == "__main__":
    main()
