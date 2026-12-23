"""Full-history batch rehearsal on the disposable NEX-4149 PostgreSQL database."""
import json
import tempfile
import unittest
from pathlib import Path
from uuid import uuid4

from history_batches import (build, dump_sql, number_conflicts, read_dump, run_batches, target_sql,
                             verify, write_batches)
from test_history_import import sql


def new():
    return str(uuid4())


class NumberConflictTest(unittest.TestCase):
    def test_target_issues_move_above_source_and_none_are_removed(self):
        source = [{"id": new(), "number": n} for n in (1, 2, 40)]
        existing = [{"id": new(), "number": n} for n in (1, 2, 27)]
        moved = number_conflicts(source, {"issues": existing, "issue_counter": 27})
        self.assertEqual([(r["id"], r["from"], r["to"]) for r in moved],
                         [(existing[0]["id"], 1, 41), (existing[1]["id"], 2, 42)])

    def test_same_id_or_duplicate_source_number_fails(self):
        row = {"id": new(), "number": 1}
        with self.assertRaisesRegex(ValueError, "already exist"):
            number_conflicts([row], {"issues": [row], "issue_counter": 1})
        with self.assertRaisesRegex(ValueError, "duplicate issue number"):
            number_conflicts([row, {"id": new(), "number": 1}], {"issues": [], "issue_counter": 0})


class FullHistoryTest(unittest.TestCase):
    def test_dump_build_batches_replay_and_rollback(self):
        marker, source_ws, target_ws, source_runtime, target_runtime, run = (new() for _ in range(6))
        source_member, target_member, stranger = new(), new(), new()
        old_agents = [new() for _ in range(12)]
        kept_issue, foreign_issue, comment = new(), new(), new()
        parent, child, session, lost_session, message, lost_message = (new() for _ in range(6))
        linked, orphan, missing, lost_chat_file = (new() for _ in range(4))
        agents = ",".join(f"('{a}', '{source_ws}', 'old-{i}', 'local', '{source_runtime}')"
                          for i, a in enumerate(old_agents))

        def file_row(row_id, size, **links):
            columns = ", ".join(["id", "workspace_id", "uploader_type", "uploader_id", "filename",
                                 "url", "content_type", "size_bytes", *links])
            values = ", ".join(f"'{v}'" for v in [
                row_id, source_ws, "member", stranger, "f.txt",
                f"/uploads/workspaces/{source_ws}/{row_id}.txt", "text/plain", size, *links.values()])
            return f"INSERT INTO attachment ({columns}) VALUES ({values});"

        sql(f"""
BEGIN;
CREATE TABLE IF NOT EXISTS history_import_isolation (purpose text PRIMARY KEY);
INSERT INTO history_import_isolation VALUES ('NEX-4149:{marker}');
INSERT INTO workspace (id, name, slug, issue_counter) VALUES
 ('{source_ws}', 'source', '{source_ws}', 2), ('{target_ws}', 'target', '{target_ws}', 1);
INSERT INTO "user" (id, name, email) VALUES
 ('{source_member}', 'f', '{source_member}@example.invalid'),
 ('{target_member}', 'f', '{target_member}@example.invalid'),
 ('{stranger}', 'f', '{stranger}@example.invalid');
INSERT INTO member (workspace_id, user_id, role) VALUES
 ('{source_ws}', '{source_member}', 'member'), ('{target_ws}', '{target_member}', 'member');
INSERT INTO agent_runtime (id, workspace_id, name, runtime_mode, provider) VALUES
 ('{source_runtime}', '{source_ws}', 'f', 'local', 'codex'),
 ('{target_runtime}', '{target_ws}', 'f', 'local', 'codex');
INSERT INTO agent (id, workspace_id, name, runtime_mode, runtime_id) VALUES {agents};
INSERT INTO issue (id, workspace_id, parent_issue_id, creator_type, creator_id, title, number) VALUES
 ('{parent}', '{source_ws}', NULL, 'member', '{source_member}', 'p', 1),
 ('{child}', '{source_ws}', '{parent}', 'member', '{stranger}', 'c', 2),
 ('{kept_issue}', '{target_ws}', NULL, 'member', '{target_member}', 'existing', 1);
INSERT INTO comment (id, workspace_id, issue_id, author_type, author_id, content, type) VALUES
 ('{comment}', '{source_ws}', '{child}', 'agent', '{old_agents[0]}', 'x', 'comment');
INSERT INTO chat_session (id, workspace_id, agent_id, creator_id, title) VALUES
 ('{session}', '{source_ws}', '{old_agents[1]}', '{source_member}', 's'),
 ('{lost_session}', '{source_ws}', '{old_agents[1]}', '{stranger}', 's');
INSERT INTO chat_message (id, chat_session_id, role, content) VALUES
 ('{message}', '{session}', 'assistant', 'a'), ('{lost_message}', '{lost_session}', 'user', 'u');
{file_row(linked, 3, issue_id=child)}
{file_row(orphan, 3)}
{file_row(missing, 9, issue_id=parent)}
{file_row(lost_chat_file, 3, chat_session_id=lost_session)}
COMMIT;
""")
        self.addCleanup(sql, f"""
DELETE FROM workspace WHERE id IN ('{source_ws}', '{target_ws}');
DELETE FROM "user" WHERE id IN ('{source_member}', '{target_member}', '{stranger}');
DELETE FROM history_import_isolation WHERE purpose = 'NEX-4149:{marker}';
""")
        with tempfile.TemporaryDirectory() as tmp:
            tmp = Path(tmp).resolve()
            files, uploads = tmp / "source", tmp / "uploads"
            (files / "workspaces" / source_ws).mkdir(parents=True)
            uploads.mkdir()
            (uploads / ".history-import-v2-isolation").write_text(marker)
            for row_id in (linked, orphan):
                (files / "workspaces" / source_ws / f"{row_id}.txt").write_bytes(b"abc")

            (tmp / "dump.jsonl").write_text(sql(dump_sql(source_ws)))
            rows, counts = read_dump(tmp / "dump.jsonl")
            self.assertEqual(counts["attachment"], 4)
            target = json.loads(next(line for line in sql(target_sql(target_ws)).splitlines()
                                     if line.startswith("{")))
            mapping = dict(target_workspace=target_ws, users={source_member: target_member},
                           unlinked_users=[stranger], archive_agents=old_agents)
            ledger = [{"id": missing, "declared_bytes": 9}]

            # No decision for a member, or a new missing file, stops the build.
            with self.assertRaisesRegex(ValueError, "without a mapping decision"):
                build(rows, target, mapping | {"unlinked_users": []}, ledger, files)
            with self.assertRaisesRegex(ValueError, "missing outside the ledger"):
                build(rows, target, mapping, [], files)

            built = build(rows, target, mapping, ledger, files)
            report = write_batches(tmp / "out", uuid4(), built, max_rows=1, max_bytes=3)
            self.assertEqual(report["archived_agents"], 12)
            self.assertEqual(report["archived_agents_not_listed"], 0)
            self.assertEqual(report["number_conflicts"], 1)
            self.assertEqual(report["attachment_without_parent"], 1)
            self.assertEqual(report["attachment_404_exceptions"], 1)
            self.assertEqual(report["identity_exceptions"],
                             {"chat_session": 1, "chat_message": 1, "attachment": 1})
            self.assertEqual(report["unlinked_member_rows_kept"], {"attachment": 2, "issue": 1})
            self.assertEqual(report["batches"], 9)  # prepare + 7 one-row batches + ledger

            # Source rows share the database here, so move them away before importing.
            sql(f"DELETE FROM workspace WHERE id = '{source_ws}';")

            # The deployed schema allows an agent without a runtime; repository migrations here do not.
            sql("ALTER TABLE agent ALTER COLUMN runtime_id DROP NOT NULL;")
            first = run_batches("apply", tmp / "out", uploads, files)
            self.assertEqual(first["inserted"], 19)  # 12 agents + 7 history rows
            # Only the deployed schema has parent wake-up events.
            events = (f"SELECT count(*) FROM issue_child_event WHERE workspace_id = '{target_ws}';"
                      if sql("SELECT to_regclass('issue_child_event') IS NOT NULL;") == "t" else "SELECT 0;")
            self.assertEqual(sql(events), "0")  # the imported child issue queues no parent wake-up
            replay = run_batches("apply", tmp / "out", uploads, files)
            self.assertEqual(replay["inserted"], 0)
            checked = verify(tmp / "out")
            self.assertTrue(all(r["missing"] == 0 and r["extra"] == 0 for r in checked.values()))
            self.assertEqual(sql(f"""
SELECT count(*), count(archived_at), count(runtime_id), count(*) FILTER (WHERE instructions <> '')
FROM agent WHERE workspace_id = '{target_ws}';
SELECT string_agg(number::text, ',' ORDER BY number) FROM issue WHERE workspace_id = '{target_ws}';
SELECT number FROM issue WHERE id = '{kept_issue}';
SELECT issue_counter FROM workspace WHERE id = '{target_ws}';
SELECT count(*) FROM member WHERE user_id = '{stranger}' AND workspace_id = '{target_ws}';
""").splitlines(), ["12|12|0|0", "1,2,3", "3", "3", "0"])

            undone = run_batches("rollback", tmp / "out", uploads)
            self.assertEqual(undone["deleted"], 19)
            self.assertEqual(sql(f"""
SELECT count(*) FROM agent WHERE workspace_id = '{target_ws}';
SELECT id, number FROM issue WHERE workspace_id = '{target_ws}';
SELECT issue_counter FROM workspace WHERE id = '{target_ws}';
""").splitlines(), ["0", f"{kept_issue}|1", "1"])
            self.assertEqual(sql(events), "0")
            self.assertFalse(any((uploads / "history-import-v2").rglob("*.meta.json")))
            print(json.dumps({"report": report, "apply": first, "replay": replay,
                              "verify": checked, "rollback": undone}))


if __name__ == "__main__":
    unittest.main()
