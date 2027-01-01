#!/usr/bin/env python3
"""Let a target that already holds an earlier import take the current one, in the staging copy only.

The import keeps source IDs and refuses a target that has them. `clear` removes exactly the rows that
the current source dump (or an earlier dump named with --previous) owns; the import then writes them
again from the source, under the same IDs. Rows written on the target itself stay, including those
attached to an imported issue or chat. Foreign keys and triggers are off while the parents are away,
so `check` afterwards proves that no reference dangles and that the target's own rows are unchanged.

  previous_import.py clear --dump dump.jsonl [--previous old.jsonl] --state state.json
  previous_import.py check --state state.json
"""
from __future__ import annotations

import argparse
import json
import os
import re
import subprocess
import sys
from pathlib import Path
from uuid import UUID

# What a person wrote or sees. Numbers may move and counters may rise, so they are not compared.
CONTENT = {
    "project": "id, title, description", "issue_label": "id, name, color",
    "issue": "id, title, description, status, creator_id, created_at",
    "comment": "id, issue_id, parent_id, author_id, content, created_at",
    "chat_session": "id, creator_id, title, created_at", "chat_secret": "secret_ref, chat_session_id, ciphertext",
    "chat_message": "id, chat_session_id, role, content, created_at",
    "attachment": "id, issue_id, comment_id, chat_session_id, chat_message_id, url, size_bytes",
}
KEY = {table: "secret_ref" if table == "chat_secret" else "id" for table in CONTENT}
GUARD = """
DO $guard$ BEGIN
  IF current_database() <> 'nex4149_isolated' OR NOT EXISTS (SELECT FROM history_import_isolation WHERE purpose LIKE 'NEX-4149:%')
  THEN RAISE EXCEPTION 'isolated database marker missing'; END IF;
END $guard$;
"""
DANGLING = """
CREATE TEMP TABLE dangling (source text, rows bigint);
DO $fk$ DECLARE fk record; BEGIN
  FOR fk IN SELECT c.conrelid::regclass AS child, c.confrelid::regclass AS parent, a.attname AS col, b.attname AS ref
            FROM pg_constraint c JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = c.conkey[1]
            JOIN pg_attribute b ON b.attrelid = c.confrelid AND b.attnum = c.confkey[1]
            WHERE c.contype = 'f' AND cardinality(c.conkey) = 1 LOOP
    EXECUTE format('INSERT INTO dangling SELECT %L, count(*) FROM %s x WHERE x.%I IS NOT NULL AND NOT EXISTS (SELECT FROM %s p WHERE p.%I = x.%I)',
                   fk.child || '.' || fk.col, fk.child, fk.col, fk.parent, fk.ref, fk.col);
  END LOOP;
END $fk$;
SELECT 'dangling', coalesce(json_object_agg(source, rows), '{}') FROM dangling WHERE rows > 0;
"""


def psql(sql: str) -> dict:
    done = subprocess.run(["docker", "exec", "-i", os.environ.get("STAGE", "nex4149-postgres"), "psql", "-XqAt", "-F", "\t", "-v", "ON_ERROR_STOP=1",
                           "-U", "postgres", "-d", "nex4149_isolated"], input=sql, text=True, capture_output=True)
    if done.returncode:  # DETAIL lines carry row values and stay hidden
        reason = next((x for x in done.stderr.splitlines() if "ERROR:" in x), "psql failed")
        raise ValueError(reason)
    return dict(line.split("\t", 1) for line in done.stdout.splitlines() if "\t" in line)


def owned(paths: list) -> set:
    found = set()
    for path in paths:
        complete = False
        with path.open(encoding="utf-8") as stream:
            for line in stream:
                if not line.startswith("{"):
                    continue
                item = json.loads(line)
                complete = item["table"] == "counts"
                if item["table"] in CONTENT:
                    found.add((item["table"], str(UUID(item["row"]["id"]))))
        if not complete:
            raise ValueError(f"{path.name} is incomplete")
    return found


def content(where: str) -> str:
    return "\n".join(f"SELECT '{t}', count(*) || ' ' || md5(coalesce(string_agg(md5(r::text), '' ORDER BY r::text), '')) "
                     f"FROM (SELECT {columns} FROM {t} x WHERE {where.format(t=t, key=KEY[t])}) r;" for t, columns in CONTENT.items())


def clear(rows: set) -> dict:
    copy = "\n".join(f"{t}\t{i}" for t, i in sorted(rows))
    gone = "EXISTS (SELECT FROM owned o WHERE o.t = '{t}' AND o.id = x.{key})"
    sql = (GUARD + "BEGIN;\nCREATE TEMP TABLE owned (t text, id uuid, PRIMARY KEY (t, id)) ON COMMIT DROP;\n"
           f"COPY owned FROM stdin;\n{copy}\n\\.\nANALYZE owned;\nSET LOCAL session_replication_role = replica;\n")
    for link in ("issue_to_label", "issue_subscriber"):  # the import writes these for its own issues
        sql += f"DELETE FROM {link} x USING owned o WHERE o.t = 'issue' AND o.id = x.issue_id;\n"
    for t in CONTENT:
        sql += (f"WITH d AS (DELETE FROM {t} x WHERE {gone.format(t=t, key=KEY[t])} RETURNING 1) "
                f"SELECT 'replaced.{t}', count(*) FROM d;\n")
    # The earlier import's files are not carried over, so nothing that stays may still need one.
    sql += ("DO $files$ BEGIN IF EXISTS (SELECT FROM attachment WHERE url LIKE '%/history-import-v2/%') "
            "THEN RAISE EXCEPTION 'a remaining attachment uses a file of the earlier import'; END IF; END $files$;\n")
    return psql(sql + content("true") + "\nCOMMIT;\n")


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("action", choices=("clear", "check"))
    parser.add_argument("--dump", type=Path)
    parser.add_argument("--previous", type=Path, action="append", default=[])
    parser.add_argument("--state", type=Path, required=True)
    args = parser.parse_args()
    try:
        if args.action == "clear":
            out = clear(owned([args.dump, *args.previous]))
            kept = {t: out[t] for t in CONTENT}
            args.state.write_text(json.dumps(kept))
            print(json.dumps({"replaced": {t: int(out["replaced." + t]) for t in CONTENT},
                              "kept": {t: int(v.split()[0]) for t, v in kept.items()}}))
            return 0
        kept = json.loads(args.state.read_text())
        own = "NOT EXISTS (SELECT FROM history_import_row h WHERE h.table_name = '{t}' AND h.row_id = x.{key})"
        out = psql(GUARD + content(own) + DANGLING)
        changed, dangling = [t for t in CONTENT if out[t] != kept[t]], json.loads(out["dangling"])
        print(json.dumps({"target_rows_changed": changed, "dangling_references": dangling}))
        return 1 if changed or dangling else 0
    except (OSError, ValueError, KeyError) as exc:
        print(f"STOP: {re.sub(r'[^ -~]', '?', str(exc))[:300]}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
