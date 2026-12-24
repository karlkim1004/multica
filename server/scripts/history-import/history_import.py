#!/usr/bin/env python3
"""Import and roll back history rehearsal batches in disposable PostgreSQL."""
import argparse
import fcntl
import hashlib
import json
import os
import shutil
import subprocess
from graphlib import TopologicalSorter
from pathlib import Path
from uuid import UUID

TABLES = ("project", "issue_label", "issue", "comment", "chat_session", "chat_secret", "chat_message", "attachment")
# Placeholder agents are inserted before, and removed after, every history row.
LEDGER_TABLES = ("agent", *TABLES)
# Rows keyed by (issue, other) instead of an id: field names of (other ID, kind).
LINK_TABLES = {"issue_to_label": ("label_id", None), "issue_subscriber": ("user_id", "user_type")}
OPTIONAL_KEYS = {"project", "issue_label", *LINK_TABLES, "assignee_exceptions",
                 "archived_agent", "renumber", "issue_counter", "unlinked_member_ids"}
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
        ('agent','project','issue_label','issue','comment','chat_session','chat_secret','chat_message','attachment')),
    row_id uuid NOT NULL,
    attachment_sha256 text,
    attachment_size bigint,
    PRIMARY KEY (table_name, row_id),
    CHECK ((table_name = 'attachment') = (attachment_sha256 IS NOT NULL)),
    CHECK ((attachment_sha256 IS NULL) = (attachment_size IS NULL))
);
CREATE TABLE IF NOT EXISTS history_import_link (
    import_batch_id uuid NOT NULL,
    table_name text NOT NULL CHECK (table_name IN ('issue_to_label','issue_subscriber')),
    issue_id uuid NOT NULL,
    target_id uuid NOT NULL,
    kind text NOT NULL,
    PRIMARY KEY (table_name, issue_id, target_id, kind)
);
-- Rows that already named a placeholder agent's UUID before the agent existed.
CREATE TABLE IF NOT EXISTS history_import_prior_ref (
    import_batch_id uuid NOT NULL,
    source text NOT NULL,
    row_key uuid NOT NULL,
    agent_id uuid NOT NULL,
    PRIMARY KEY (import_batch_id, source, row_key, agent_id)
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
            ('agent'::regclass, 'project'::regclass, 'issue_label'::regclass, 'issue'::regclass,
             'comment'::regclass, 'chat_session'::regclass, 'chat_message'::regclass,
             'attachment'::regclass)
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
                  WHERE own.table_name = %L AND own.row_id::text = coalesce(to_jsonb(s)->>''id'', to_jsonb(s)->>''secret_ref'')))',
            fk.source, fk.source_column, fk.target_name, fk.source_name
        ) INTO matched;
        IF matched THEN
            RAISE EXCEPTION 'batch has an external reference in %', fk.source;
        END IF;
    END LOOP;
END $references$;
"""


# Polymorphic agent references that no foreign key covers.
AGENT_REFS = """
    SELECT 'issue.creator' AS source, id AS row_key, creator_id AS agent_id
        FROM issue WHERE creator_type = 'agent'
    UNION ALL SELECT 'issue.assignee', id, assignee_id FROM issue WHERE assignee_type = 'agent'
    UNION ALL SELECT 'comment.author', id, author_id FROM comment WHERE author_type = 'agent'
    UNION ALL SELECT 'comment.resolver', id, resolved_by_id FROM comment WHERE resolved_by_type = 'agent'
    UNION ALL SELECT 'attachment.uploader', id, uploader_id FROM attachment WHERE uploader_type = 'agent'
    UNION ALL SELECT 'project.lead', id, lead_id FROM project WHERE lead_type = 'agent'
    UNION ALL SELECT 'project.creator', id, (to_jsonb(p)->>'creator_id')::uuid
        FROM project p WHERE to_jsonb(p)->>'creator_type' = 'agent'
    UNION ALL SELECT 'issue_subscriber', issue_id, user_id FROM issue_subscriber WHERE user_type = 'agent'
"""


def literal(value):
    if value is None:
        return "NULL"
    if isinstance(value, (int, float)):
        return repr(value)
    if isinstance(value, bytes):
        return f"decode('{value.hex()}', 'hex')"
    return f"convert_from(decode('{str(value).encode().hex()}', 'hex'), 'UTF8')"


def insert(table, columns, values):
    args = ", ".join(
        literal(value) + ("::uuid" if col in ("id", "secret_ref") or col.endswith("_id") else
                          "::timestamptz" if col.endswith("_at") else
                          "::date" if col.endswith("_date") else
                          "::float8" if col == "position" else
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


def batch_start(batch, digest):
    # An identical replay is a no-op. Changed content needs a fresh batch.
    return f"""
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
"""


def import_batch(batch, fixture, mapping):
    digest = hashlib.sha256(json.dumps([fixture, mapping], sort_keys=True).encode()).hexdigest()
    records = list(fixture_records(fixture, mapping))
    statements = [batch_start(batch, digest)]
    for table, row_id, (columns, values), blob in records:
        row_id = UUID(row_id)
        statements.append(insert(table, columns, values))
        data = (f"'{hashlib.sha256(blob).hexdigest()}', {len(blob)}" if blob is not None
                else "NULL, NULL")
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
"""]
    # Only the links this batch wrote. Links added later still block the rollback.
    for table, (other, kind) in LINK_TABLES.items():
        match = f" AND t.{kind} = l.kind" if kind else ""
        statements.append(f"""
WITH deleted AS (
    DELETE FROM {table} t USING history_import_link l
    WHERE l.import_batch_id = '{batch}' AND l.table_name = '{table}'
      AND t.issue_id = l.issue_id AND t.{other} = l.target_id{match}
    RETURNING 1
)
SELECT json_build_object('table', '{table}', 'deleted', count(*)) FROM deleted;
""")
    statements.append(GUARD_REFERENCES)
    for table in reversed(LEDGER_TABLES):
        key = "secret_ref" if table == "chat_secret" else "id"
        statements.append(f"""
WITH deleted AS (
    DELETE FROM {table} WHERE {key} IN (
        SELECT row_id FROM history_delete WHERE table_name = '{table}'
    ) RETURNING {key}
)
SELECT json_build_object('table', '{table}', 'deleted', count(*)) FROM deleted;
""")
    remaining = " + ".join(
        f"(SELECT count(*) FROM {table} JOIN history_delete d "
        f"ON d.table_name = '{table}' AND d.row_id = {table}.{('secret_ref' if table == 'chat_secret' else 'id')})"
        for table in LEDGER_TABLES
    )
    # A reference that existed before the placeholder agent is not this batch's to protect.
    statements.append(f"""
DO $agents$
BEGIN
    IF EXISTS (SELECT FROM history_delete WHERE table_name = 'agent') THEN
    IF EXISTS (SELECT FROM ({AGENT_REFS}) r
               JOIN history_delete d ON d.table_name = 'agent' AND d.row_id = r.agent_id
               WHERE NOT EXISTS (SELECT FROM history_import_prior_ref p
                   WHERE p.import_batch_id = '{batch}' AND p.source = r.source
                     AND p.row_key = r.row_key AND p.agent_id = r.agent_id)) THEN
        RAISE EXCEPTION 'placeholder agent is still referenced outside the batch';
    END IF;
    END IF;
END $agents$;
""")
    statements.append(f"""
SELECT json_build_object('physical_rows_remaining', {remaining});
DELETE FROM history_import_row WHERE import_batch_id = '{batch}';
DELETE FROM history_import_link WHERE import_batch_id = '{batch}';
DELETE FROM history_import_prior_ref WHERE import_batch_id = '{batch}';
DELETE FROM history_import_batch WHERE id = '{batch}';
SELECT json_build_object('remaining', count(*)) FROM history_import_row WHERE import_batch_id = '{batch}';
""")
    return "\n".join(statements)


# V2 has a separate disposable target. Its marker also binds the upload root.
V2_PSQL = ["docker", "exec", "-i", "nex4149-postgres", "psql", "-XqAt",
           "-v", "ON_ERROR_STOP=1", "-U", "postgres", "-d", "nex4149_isolated"]

V2_COLUMNS = {
    "project": ("id workspace_id title description icon status priority lead_type lead_id "
                "created_at updated_at"),
    "issue_label": "id workspace_id name color created_at updated_at",
    "issue": ("id workspace_id parent_issue_id creator_type creator_id title description "
              "status priority number created_at updated_at metadata assignee_type assignee_id "
              "project_id stage due_date position origin_type origin_id first_executed_at"),
    "comment": ("id workspace_id issue_id parent_id author_type author_id type content "
                "created_at updated_at verdict verified_ref criteria_version verifier_agent_id"),
    "chat_session": "id workspace_id creator_id agent_id title status created_at updated_at",
    # Manifests use id/ciphertext_hex; import maps those to secret_ref/bytea.
    "chat_secret": "id workspace_id chat_session_id ciphertext_hex created_at",
    "chat_message": "id chat_session_id role sender_id content created_at",
    "attachment": ("id workspace_id issue_id comment_id chat_session_id chat_message_id "
                   "uploader_type uploader_id filename content_type size_bytes created_at url"),
}
# Present only when the source has a value; older schemas lack these columns.
V2_OPTIONAL = {
    "project": {"start_date", "due_date", "visibility", "creator_type", "creator_id", "archived_at"},
    "issue_label": {"description", "resource_type"},
}
LINK_COLUMNS = {
    "issue_to_label": "issue_id label_id",
    "issue_subscriber": "issue_id user_type user_id reason created_at",
}
LINK_OPTIONAL = {"issue_subscriber": {"unsubscribed_at", "opt_out_scope"}}

# All target relationships include the workspace or enclosing parent as well as
# the UUID. Some of these constraints are not expressed by native foreign keys.
SCOPED_REFERENCES = {
    ("issue", "project_id"): ("project", "workspace_id"),
    ("comment", "verifier_agent_id"): ("agent", "workspace_id"),
    ("issue", "parent_issue_id"): ("issue", "workspace_id"),
    ("comment", "issue_id"): ("issue", "workspace_id"),
    ("comment", "parent_id"): ("comment", "issue_id"),
    ("chat_session", "agent_id"): ("agent", "workspace_id"),
    ("chat_secret", "chat_session_id"): ("chat_session", "workspace_id"),
    ("attachment", "issue_id"): ("issue", "workspace_id"),
    ("attachment", "comment_id"): ("comment", "workspace_id"),
    ("attachment", "chat_session_id"): ("chat_session", "workspace_id"),
}


def ordered_rows(table, rows):
    by_id = {row["id"]: row for row in rows}
    if len(by_id) != len(rows):
        raise ValueError(f"duplicate ID in {table}")
    parent_key = {"issue": "parent_issue_id", "comment": "parent_id"}.get(table)
    if not parent_key:
        return rows
    graph = TopologicalSorter()
    for row_id, row in by_id.items():
        parent = row[parent_key]
        graph.add(row_id, *([parent] if parent in by_id else []))
    return [by_id[row_id] for row_id in graph.static_order()]


EXCEPTION_LINKS = ("issue_id", "comment_id", "chat_session_id", "chat_message_id")
EXCEPTION_FIELDS = {"id", "size_bytes", "http_status", "filename", *EXCEPTION_LINKS}


def unique_ids(name, values):
    for value in values:
        if str(UUID(value)) != value:
            raise ValueError(f"noncanonical UUID in {name}")
    if len(set(values)) != len(values):
        raise ValueError(f"duplicate ID in {name}")
    return set(values)


def reconcile_attachments(manifest, imported_ids):
    """Require source IDs == imported IDs + exception ledger IDs, without overlap."""
    ledger = manifest["attachment_exceptions"]
    for row in ledger:
        if row.keys() != EXCEPTION_FIELDS:
            raise ValueError("unexpected fields in attachment_exceptions")
        links = [row[key] for key in EXCEPTION_LINKS if row[key] is not None]
        if not links:
            raise ValueError("attachment exception needs a parent")
        if any(str(UUID(link)) != link for link in links):
            raise ValueError("noncanonical UUID in attachment_exceptions")
        if type(row["size_bytes"]) is not int or row["size_bytes"] < 0:
            raise ValueError("attachment exception needs the declared size")
        if row["http_status"] != 404:
            raise ValueError("only a 404 attachment can be excepted")
        if row["filename"] is not None and not (isinstance(row["filename"], str) and row["filename"]):
            raise ValueError("unknown filename must be null")
    source = unique_ids("source_attachment_ids", manifest["source_attachment_ids"])
    imported = unique_ids("attachment", list(imported_ids))
    excepted = unique_ids("attachment_exceptions", [row["id"] for row in ledger])
    union = imported | excepted
    result = dict(source=len(source), imported=len(imported), exceptions=len(excepted),
                  union=len(union), missing=len(source - union), extra=len(union - source),
                  overlap=len(imported & excepted))
    if result["missing"] or result["extra"] or result["overlap"]:
        raise ValueError("attachment reconciliation failed: missing={missing} extra={extra} "
                         "overlap={overlap}".format(**result))
    named = sum(row["filename"] is not None for row in ledger)
    return dict(result, filenames_recorded=named, filenames_unrecorded=len(ledger) - named)


def manifest_records(batch, manifest):
    if type(manifest["version"]) is not int or manifest["version"] != 2:
        raise ValueError("unsupported manifest version")
    for table in TABLES:
        columns = V2_COLUMNS[table].split()
        fields = set(columns)
        optional = V2_OPTIONAL.get(table, set())
        if table == "attachment":
            fields = fields - {"url"} | {"source_key", "sha256"}
        if table == "chat_message":
            fields = fields - {"sender_id"} | {"sender"}
        rows = manifest.get(table, [])
        if table == "chat_secret":
            if any(row.keys() != fields for row in rows):
                raise ValueError("unexpected fields in chat_secret")
            unique_ids("chat_secret", [row.get("id") for row in rows])
            for row in rows:
                UUID(row["id"])
                for name in ("workspace_id", "chat_session_id"):
                    if str(UUID(row[name])) != row[name]:
                        raise ValueError(f"noncanonical UUID in chat_secret.{name}")
                ciphertext = row["ciphertext_hex"]
                if not isinstance(ciphertext, str) or not ciphertext or len(ciphertext) % 2:
                    raise ValueError("invalid chat_secret ciphertext")
                try:
                    raw_ciphertext = bytes.fromhex(ciphertext)
                except ValueError as error:
                    raise ValueError("invalid chat_secret ciphertext") from error
                if not raw_ciphertext:
                    raise ValueError("empty chat_secret ciphertext")
                yield table, row["id"], (
                    "secret_ref, workspace_id, chat_session_id, ciphertext, created_at",
                    (row["id"], row["workspace_id"], row["chat_session_id"], raw_ciphertext,
                     row["created_at"]),
                ), None
            continue
        for row in rows:
            if not fields <= row.keys() <= fields | optional:
                raise ValueError(f"unexpected fields in {table}")
            for name, value in row.items():
                if (name == "id" or name.endswith("_id")) and value is not None:
                    if str(UUID(value)) != value:
                        raise ValueError(f"noncanonical UUID in {table}")
            UUID(row["id"])
        for row in ordered_rows(table, rows):
            row = row.copy()
            blob = None
            if table == "issue":
                row["metadata"] = json.dumps(row["metadata"], ensure_ascii=False)
            if table == "chat_message":
                sender = row.pop("sender")
                row["sender_id"] = None
                if sender is not None:
                    kind = {"user": "member", "assistant": "agent"}[row["role"]]
                    if sender.keys() != {"type", "id"} or sender["type"] != kind:
                        raise ValueError("invalid message sender type")
                    sender_id = str(UUID(sender["id"]))
                    if kind == "member":
                        row["sender_id"] = sender_id
            if table == "attachment":
                blob = (row["sha256"], row["size_bytes"])
                row["url"] = f"/uploads/history-import-v2/{batch}/{row['id']}"
            present = columns + sorted(optional & row.keys())
            yield table, row["id"], (", ".join(present), [row[col] for col in present]), blob


def check_v2_links(batch, manifest):
    checks = []
    for (table, column), (target, scope) in SCOPED_REFERENCES.items():
        checks.append(f"""
IF EXISTS (SELECT FROM {table} r JOIN history_import_row l
           ON l.row_id = r.{'secret_ref' if table == 'chat_secret' else 'id'} AND l.table_name = '{table}' AND l.import_batch_id = '{batch}'
           JOIN {target} t ON t.id = r.{column} WHERE r.{scope} <> t.{scope}) THEN
    RAISE EXCEPTION 'out-of-scope relationship in {table}.{column}';
END IF;""")
    workspace = {
        "chat_message": "(SELECT workspace_id FROM chat_session WHERE id = chat_message.chat_session_id)",
    }
    identities = [
        ("project", "lead", manifest.get("project", [])),
        ("project", "creator", manifest.get("project", [])),
        ("issue", "assignee", manifest["issue"]),
        ("issue", "creator", manifest["issue"]),
        ("comment", "author", manifest["comment"]),
        ("attachment", "uploader", manifest["attachment"]),
        ("chat_session", "creator", manifest["chat_session"]),
        ("chat_message", "sender", manifest["chat_message"]),
    ]
    unlinked = {str(UUID(value)) for value in manifest.get("unlinked_member_ids", [])}
    for table, prefix, rows in identities:
        for row in rows:
            if table == "chat_message":
                if row["sender"] is None:
                    continue
                kind, identity = row["sender"]["type"], row["sender"]["id"]
            else:
                kind = row.get(f"{prefix}_type", "member" if table == "chat_session" else None)
                identity = row.get(f"{prefix}_id")
                if kind is None or identity is None:
                    continue
            # A member without a verified target account keeps the source UUID: no
            # account is created or linked. chat_session.creator_id is a real FK.
            if kind == "member" and identity in unlinked and table in ("project", "issue", "comment", "attachment"):
                continue
            identity = UUID(identity)
            if kind == "system":
                if table != "comment" or identity.int != 0:
                    raise ValueError("system author requires a zero UUID")
                continue
            target, column = {"agent": ("agent", "id"), "member": ("member", "user_id")}[kind]
            row_id = UUID(row["id"])
            scope = workspace.get(table, "workspace_id")
            checks.append(f"""
IF NOT EXISTS (SELECT FROM {target}
               WHERE {column} = '{identity}' AND workspace_id =
                   (SELECT {scope} FROM {table} WHERE id = '{row_id}')) THEN
    RAISE EXCEPTION 'unmapped identity in {table}.{prefix}';
END IF;""")
    checks.append(f"""
IF EXISTS (SELECT FROM attachment a JOIN history_import_row l
           ON l.row_id = a.id AND l.table_name = 'attachment' AND l.import_batch_id = '{batch}'
           LEFT JOIN comment c ON c.id = a.comment_id
           LEFT JOIN chat_message m ON m.id = a.chat_message_id
           LEFT JOIN chat_session s ON s.id = m.chat_session_id
           WHERE (a.issue_id IS NOT NULL AND a.issue_id <> c.issue_id)
              OR (a.chat_session_id IS NOT NULL AND a.chat_session_id <> m.chat_session_id)
              OR (a.workspace_id <> s.workspace_id)) THEN
    RAISE EXCEPTION 'inconsistent attachment relationships';
END IF;""")
    checks.append("""
IF EXISTS (SELECT FROM history_import_batch b
           CROSS JOIN LATERAL jsonb_array_elements(b.manifest->'attachment_exceptions') e
           JOIN attachment a ON a.id = (e->>'id')::uuid) THEN
    RAISE EXCEPTION 'excepted attachment exists as a row';
END IF;""")
    return "DO $links$ BEGIN " + "\n".join(checks) + " END $links$;"


def link_records(batch, manifest):
    """Insert label links and subscribers and remember exactly what was written."""
    for table, (other, kind) in LINK_TABLES.items():
        required = set(LINK_COLUMNS[table].split())
        for row in manifest.get(table, []):
            if not required <= row.keys() <= required | LINK_OPTIONAL.get(table, set()):
                raise ValueError(f"unexpected fields in {table}")
            issue_id, target_id = UUID(row["issue_id"]), UUID(row[other])
            columns = ", ".join(row)
            ledger = [batch, table, str(issue_id), str(target_id), row[kind] if kind else ""]
            yield "\n".join([
                insert(table, columns, list(row.values())),
                "INSERT INTO history_import_link VALUES "
                f"({', '.join(literal(str(value)) + ('::uuid' if i in (0, 2, 3) else '') for i, value in enumerate(ledger))});",
            ])


def check_links(batch):
    """A link must join rows of one workspace."""
    return f"""
DO $pairs$
BEGIN
    IF EXISTS (SELECT FROM history_import_link l JOIN issue i ON i.id = l.issue_id
               JOIN issue_label b ON b.id = l.target_id
               WHERE l.import_batch_id = '{batch}' AND l.table_name = 'issue_to_label'
                 AND b.workspace_id <> i.workspace_id)
       OR EXISTS (SELECT FROM history_import_link l JOIN issue i ON i.id = l.issue_id
               WHERE l.import_batch_id = '{batch}' AND l.table_name = 'issue_subscriber'
                 AND NOT EXISTS (SELECT FROM agent a WHERE l.kind = 'agent'
                         AND a.id = l.target_id AND a.workspace_id = i.workspace_id)
                 AND NOT EXISTS (SELECT FROM member m WHERE l.kind = 'member'
                         AND m.user_id = l.target_id AND m.workspace_id = i.workspace_id)) THEN
        RAISE EXCEPTION 'out-of-scope link';
    END IF;
END $pairs$;"""


def prior_references(batch, agent_ids):
    if not agent_ids:
        return []
    ids = ", ".join(f"'{UUID(value)}'" for value in agent_ids)
    return [f"INSERT INTO history_import_prior_ref SELECT '{batch}', source, row_key, agent_id "
            f"FROM ({AGENT_REFS}) r WHERE agent_id IN ({ids});"]


def prepare_records(manifest):
    """Archived placeholder agents: same UUID, no runtime, instructions or secrets."""
    fields = {"id", "workspace_id", "name", "created_at"}
    rows = manifest.get("archived_agent", [])
    unique_ids("archived_agent", [row["id"] for row in rows])
    for row in rows:
        if row.keys() != fields:
            raise ValueError("unexpected fields in archived_agent")
        yield "agent", row["id"], (
            "id, workspace_id, name, runtime_mode, visibility, status, created_at, updated_at, archived_at",
            (row["id"], str(UUID(row["workspace_id"])), row["name"], "local", "private", "offline",
             row["created_at"], row["created_at"], row["created_at"]),
        ), None


def renumber_sql(batch, manifest):
    """Move existing target issues off source numbers and raise the workspace counter."""
    statements = []
    for row in manifest.get("renumber", []):
        if row.keys() != {"id", "from", "to"} or type(row["from"]) is not int or type(row["to"]) is not int:
            raise ValueError("unexpected fields in renumber")
        statements.append(f"""
DO $renumber$
BEGIN
    UPDATE issue SET number = {row['to']} WHERE id = '{UUID(row['id'])}' AND number = {row['from']};
    IF NOT FOUND THEN RAISE EXCEPTION 'renumber target changed'; END IF;
END $renumber$;""")
    counter = manifest.get("issue_counter")
    if counter:
        workspace, value = UUID(counter["workspace_id"]), int(counter["to"])
        statements.append(f"""
UPDATE history_import_batch SET prior_counter =
    (SELECT issue_counter FROM workspace WHERE id = '{workspace}') WHERE id = '{batch}';
UPDATE workspace SET issue_counter = GREATEST(issue_counter, {value}) WHERE id = '{workspace}';""")
    return statements


def restore_numbers(batch):
    return f"""
UPDATE issue i SET number = (e->>'from')::int FROM history_import_batch b
    CROSS JOIN LATERAL jsonb_array_elements(b.manifest->'renumber') e
    WHERE b.id = '{batch}' AND i.id = (e->>'id')::uuid AND i.number = (e->>'to')::int;
UPDATE workspace w SET issue_counter = b.prior_counter FROM history_import_batch b
    WHERE b.id = '{batch}' AND b.prior_counter IS NOT NULL
      AND w.id = (b.manifest->'issue_counter'->>'workspace_id')::uuid;
"""


# Deployed-schema triggers queue bot wake-ups for imported or removed issues. The
# tables exist in the deployed schema but not in every migration set.
WAKE_TABLES = ("issue_child_event", "issue_wakeup")


def drop_wake_rows(ids):
    """Remove the wake-up rows that triggers queued for batch issues.

    Runs in the same transaction as the insert or delete, so no consumer sees them.
    """
    return f"""
DO $drop$
BEGIN
    IF to_regclass('issue_child_event') IS NOT NULL THEN
        DELETE FROM issue_child_event WHERE child_id IN ({ids}) AND created_at >= transaction_timestamp();
    END IF;
    IF to_regclass('issue_wakeup') IS NOT NULL THEN
        DELETE FROM issue_wakeup WHERE system_rule = 'blockers_done' AND issue_id IN ({ids})
            AND created_at >= transaction_timestamp();
    END IF;
END $drop$;"""


IMPORTED_ISSUES = "SELECT row_id FROM history_import_row WHERE table_name = 'issue'"

WAKE_COUNT = "CREATE TEMP TABLE history_wake (name text, n bigint) ON COMMIT DROP;" + "".join(f"""
DO $count$
BEGIN
    IF to_regclass('{table}') IS NOT NULL THEN
        INSERT INTO history_wake SELECT '{table}', count(*) FROM {table};
    END IF;
END $count$;""" for table in WAKE_TABLES)

# Wake-up rows of issues outside the batch must be untouched.
WAKE_CHECK = "".join(f"""
DO $events$
BEGIN
    IF to_regclass('{table}') IS NOT NULL THEN
        IF (SELECT n FROM history_wake WHERE name = '{table}') <> (SELECT count(*) FROM {table}) THEN
            RAISE EXCEPTION 'unexpected {table} row';
        END IF;
    END IF;
END $events$;""" for table in WAKE_TABLES)


def v2_begin(marker):
    sql = BEGIN.replace("nex4129_isolated", "nex4149_isolated")
    sql = sql.replace("issue_child_event", "webhook_delivery").replace("child_events", "webhooks")
    sql = sql.replace("purpose = 'NEX-4129'", f"purpose = 'NEX-4149:{marker}'")
    return sql + WAKE_COUNT + """
ALTER TABLE history_import_batch ADD COLUMN IF NOT EXISTS manifest jsonb;
ALTER TABLE history_import_batch ADD COLUMN IF NOT EXISTS prior_counter int;
ALTER TABLE history_import_row DROP CONSTRAINT IF EXISTS history_import_row_table_name_check;
ALTER TABLE history_import_row ADD CONSTRAINT history_import_row_table_name_check CHECK
    (table_name IN ('agent','project','issue_label','issue','comment','chat_session',
                    'chat_secret','chat_message','attachment'));
"""


def v2_import(batch, manifest):
    required = {"version", "source_attachment_ids", "attachment_exceptions", *TABLES} - OPTIONAL_KEYS
    if not required <= manifest.keys() <= required | OPTIONAL_KEYS:
        raise ValueError("unexpected manifest fields")
    reconcile_attachments(manifest, [row["id"] for row in manifest["attachment"]])
    payload = json.dumps(manifest, sort_keys=True, ensure_ascii=False)
    digest = hashlib.sha256(payload.encode()).hexdigest()
    records = [*prepare_records(manifest), *manifest_records(batch, manifest)]
    agent_ids = [row["id"] for row in manifest.get("archived_agent", [])]
    statements = [batch_start(batch, digest), *prior_references(batch, agent_ids)]
    for table, row_id, (columns, values), blob in records:
        statements.append(insert(table, columns, values))
        data = f"{literal(blob[0])}, {int(blob[1])}" if blob is not None else "NULL, NULL"
        statements.append(
            f"INSERT INTO history_import_row VALUES ('{batch}', '{table}', '{row_id}', {data});"
        )
    links = list(link_records(batch, manifest))
    statements.extend([
        *links,
        check_links(batch),
        f"UPDATE history_import_batch SET manifest = {literal(payload)}::jsonb "
        f"WHERE id = '{batch}';",
        *renumber_sql(batch, manifest),
        check_v2_links(batch, manifest),
        drop_wake_rows(IMPORTED_ISSUES),
        f"SELECT json_build_object('inserted', {len(records) + len(links)});",
        r"\else" + "\nSELECT json_build_object('inserted', 0);\n" + r"\endif",
    ])
    return "\n".join(statements)


def v2_snapshot(batch):
    return f"""
SELECT json_build_object('manifest', b.manifest, 'files', coalesce((
    SELECT json_object_agg(row_id, json_build_object('sha256', attachment_sha256,
                                                     'size_bytes', attachment_size))
    FROM history_import_row
    WHERE import_batch_id = b.id AND table_name = 'attachment'
), '{{}}'::json)) FROM history_import_batch b WHERE b.id = '{batch}';
"""


def source_path(files_root, key):
    path = (files_root / key).resolve()
    if not path.is_relative_to(files_root) or not path.is_file():
        raise ValueError("source attachment file is missing or outside the files root")
    return path


def matches(path, row):
    """True when the file holds exactly the bytes recorded for the attachment."""
    if path.is_symlink() or not path.is_file() or path.stat().st_size != row["size_bytes"]:
        return False
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest() == row["sha256"]


def check_sources(files_root, rows):
    if rows and files_root is None:
        raise ValueError("attachments require --files-root")
    for row in rows:
        if not matches(source_path(files_root, row["source_key"]), row):
            raise ValueError("source attachment differs from its recorded size or digest")


def sync_file(path):
    with path.open("rb") as stream:
        os.fsync(stream.fileno())


def sync_directory(path):
    fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def reconcile_files(root, batch, manifest, files_root):
    directory = root / str(batch)
    staging = root / f".{batch}.staging"
    for path in (staging, directory):
        if path.is_symlink():
            raise ValueError("batch directory cannot be a symbolic link")
    if staging.exists():
        shutil.rmtree(staging)
    if manifest is None:
        if directory.exists():
            directory.rename(staging)
            sync_directory(root)
            shutil.rmtree(staging)
            sync_directory(root)
        return 0
    rows = {str(UUID(row["id"])): row for row in manifest["attachment"]}
    sidecars = {key + ".meta.json": json.dumps({
        "filename": row["filename"], "content_type": row["content_type"],
    }).encode() for key, row in rows.items()}
    names = rows.keys() | sidecars.keys()
    if not rows and not directory.exists():
        return 0
    if directory.exists():
        actual = {path.name for path in directory.iterdir()}
        if actual - names:
            raise ValueError("unexpected files in the batch directory")
        if (actual == names
                and all(matches(directory / key, row) for key, row in rows.items())
                and all(not (directory / key).is_symlink() and (directory / key).read_bytes() == data
                        for key, data in sidecars.items())):
            return len(rows)
    check_sources(files_root, rows.values())
    staging.mkdir()
    for key, row in rows.items():
        shutil.copyfile(source_path(files_root, row["source_key"]), staging / key)
        if not matches(staging / key, row):
            raise ValueError("copied attachment digest mismatch")
    for key, data in sidecars.items():
        (staging / key).write_bytes(data)
    for path in staging.iterdir():
        sync_file(path)
    sync_directory(staging)
    if directory.exists():
        shutil.rmtree(directory)
    staging.rename(directory)
    sync_directory(root)
    return len(rows)


def run_v2(args, parser):
    root = args.upload_root.resolve(strict=True)
    files_root = args.files_root.resolve(strict=True) if args.files_root else None
    marker_file = root / ".history-import-v2-isolation"
    batch_root = root / "history-import-v2"
    if marker_file.is_symlink() or batch_root.is_symlink():
        raise ValueError("isolation marker and batch root cannot be symbolic links")
    with marker_file.open() as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        marker = UUID(lock.read().strip())
        operation = args.operation
        batch = args.batch
        sql = v2_begin(marker)
        if operation == "import":
            manifest = json.loads(args.manifest.read_text(encoding="utf-8"))
            sql += v2_import(batch, manifest)
            check_sources(files_root, manifest["attachment"])
        elif operation == "rollback":
            sql += restore_numbers(batch) + rollback_batch(batch)
            sql += drop_wake_rows(f"{IMPORTED_ISSUES} UNION SELECT row_id FROM history_delete")
        sql += "\n" + WAKE_CHECK + v2_snapshot(batch) + END.replace(
            "issue_child_event", "webhook_delivery"
        ).replace("child_events", "webhooks")
        result = subprocess.run(V2_PSQL, input=sql, text=True, capture_output=True)
        if result.returncode:
            # The ERROR line names the constraint; DETAIL lines carry row values and stay hidden.
            reason = next((line for line in result.stderr.splitlines() if "ERROR:" in line), "")
            parser.exit(result.returncode, f"격리 DB 트랜잭션 실패. 같은 명령으로 재시도할 수 있습니다. {reason}\n")

        output = [json.loads(line) for line in result.stdout.splitlines() if line]
        snapshot = next((row for row in output if "manifest" in row), None)
        manifest = None if snapshot is None else snapshot["manifest"]
        if operation == "export":
            if manifest is None:
                parser.exit(1, "배치가 존재하지 않습니다.\n")
            print(json.dumps(manifest, ensure_ascii=False))
            return
        # Recheck against the IDs actually held by the committed batch ledger.
        reconciliation = None
        if manifest is not None:
            reconciliation = reconcile_attachments(manifest, snapshot["files"])
        try:
            if manifest is not None:
                recorded = {row["id"]: {"sha256": row["sha256"], "size_bytes": row["size_bytes"]}
                            for row in manifest["attachment"]}
                if recorded != snapshot["files"]:
                    raise ValueError("ledger and manifest digests differ")
            batch_root.mkdir(exist_ok=True)
            sync_directory(root)
            count = reconcile_files(batch_root, batch, manifest, files_root)
        except (OSError, ValueError):
            parser.exit(1, "DB 커밋 완료, 파일 동기화 실패. 원인을 조치한 뒤 같은 배치에 sync를 실행하세요.\n")
        for row in output:
            if "manifest" not in row:
                print(json.dumps(row))
        if reconciliation is not None:
            print(json.dumps({"attachment_reconciliation": reconciliation}))
        print(json.dumps({"attachment_files": count}))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="operation", required=True)
    load = commands.add_parser("import")
    inputs = load.add_mutually_exclusive_group(required=True)
    inputs.add_argument("--fixture", type=Path)
    inputs.add_argument("--manifest", type=Path)
    load.add_argument("--mapping", type=Path)
    rollback = commands.add_parser("rollback")
    export = commands.add_parser("export")
    sync = commands.add_parser("sync")
    for command in (load, rollback, export, sync):
        command.add_argument("--batch", type=UUID, required=True)
        command.add_argument("--upload-root", type=Path)
    for command in (load, sync):
        command.add_argument("--files-root", type=Path)
    parser.set_defaults(files_root=None)
    args = parser.parse_args()
    if args.upload_root or args.operation in {"export", "sync"} or getattr(args, "manifest", None):
        if not args.upload_root or (args.operation == "import" and not args.manifest):
            parser.error("manifest operations require --upload-root and import requires --manifest")
        try:
            run_v2(args, parser)
        except (OSError, ValueError, KeyError, TypeError) as error:
            # ValueError messages hold field names and counts only, never row content.
            reason = f" ({error})" if type(error) is ValueError else ""
            parser.exit(1, f"격리 업로드 경로 또는 manifest 형식이 올바르지 않습니다.{reason}\n")
        return
    if args.operation == "import":
        if not args.mapping:
            parser.error("--fixture requires --mapping")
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
