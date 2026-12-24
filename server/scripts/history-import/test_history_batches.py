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


class ChatSecretBuildTest(unittest.TestCase):
    def test_imports_secrets_only_for_sessions_that_migrate(self):
        source_ws, target_ws, source_user, target_user, unlinked_user = (new() for _ in range(5))
        source_agent, target_agent, session, skipped_session = (new() for _ in range(4))
        kept_secret, skipped_secret = new(), new()
        rows = {name: [] for name in (
            "project", "issue_label", "issue_to_label", "issue_subscriber", "issue", "comment",
            "chat_session", "chat_secret", "chat_message", "attachment", "agent")}
        rows["agent"] = [dict(id=source_agent, name="agent", created_at="2026-01-01T00:00:00Z")]
        rows["chat_session"] = [
            dict(id=session, creator_id=source_user, agent_id=source_agent, title="s", status="active",
                 created_at="2026-01-01T00:00:00Z", updated_at="2026-01-01T00:00:00Z"),
            dict(id=skipped_session, creator_id=unlinked_user, agent_id=source_agent, title="s2",
                 status="active", created_at="2026-01-01T00:00:00Z", updated_at="2026-01-01T00:00:00Z"),
        ]
        rows["chat_secret"] = [
            dict(id=kept_secret, chat_session_id=session, ciphertext_hex="010203",
                 created_at="2026-01-01T00:00:00Z"),
            dict(id=skipped_secret, chat_session_id=skipped_session, ciphertext_hex="040506",
                 created_at="2026-01-01T00:00:00Z"),
        ]
        target = dict(workspace=target_ws, issue_counter=0,
                      agents=[dict(id=target_agent, name="agent")], members=[target_user],
                      labels=[], issues=[])
        mapping = dict(target_workspace=target_ws, users={source_user: target_user},
                       unlinked_users=[unlinked_user], agents={source_agent: target_agent})
        with tempfile.TemporaryDirectory() as root:
            built = build(rows, target, mapping, [], Path(root))

        self.assertEqual(built[1]["chat_secret"], [dict(
            id=kept_secret, workspace_id=target_ws, chat_session_id=session,
            ciphertext_hex="010203", created_at="2026-01-01T00:00:00Z")])
        self.assertEqual(built[6]["source"]["chat_secret"], 2)
        self.assertEqual(built[6]["planned"]["chat_secret"], 1)
        self.assertEqual(built[6]["identity_exceptions"]["chat_secret"], 1)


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
        secret, lost_secret = new(), new()
        linked, orphan, missing, lost_chat_file = (new() for _ in range(4))
        sibling, unassigned, squad, project, verified = (new() for _ in range(5))
        bug, fresh, target_bug, target_extra, old_comment = (new() for _ in range(5))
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
INSERT INTO project (id, workspace_id, title, status, priority, lead_type, lead_id) VALUES
 ('{project}', '{source_ws}', 'proj', 'in_progress', 'high', 'agent', '{old_agents[2]}');
INSERT INTO issue (id, workspace_id, parent_issue_id, creator_type, creator_id, title, number, status,
                   assignee_type, assignee_id, stage) VALUES
 ('{sibling}', '{source_ws}', '{parent}', 'member', '{source_member}', 's2', 3, 'todo', 'agent', '{old_agents[3]}', 2),
 ('{unassigned}', '{source_ws}', NULL, 'member', '{source_member}', 'u', 4, 'todo', 'member', '{stranger}', NULL),
 ('{squad}', '{source_ws}', NULL, 'member', '{source_member}', 'q', 5, 'done', 'squad', '{squad}', NULL);
UPDATE issue SET stage = 1, status = 'todo', project_id = '{project}', due_date = '2026-12-31',
    position = 2.5, origin_type = 'autopilot', origin_id = '{squad}',
    first_executed_at = '2026-01-02T00:00:00Z', assignee_type = 'member',
    assignee_id = '{source_member}' WHERE id = '{child}';
INSERT INTO comment (id, workspace_id, issue_id, author_type, author_id, content, type,
                     verdict, verified_ref, criteria_version, verifier_agent_id) VALUES
 ('{verified}', '{source_ws}', '{child}', 'agent', '{old_agents[0]}', 'v', 'comment',
  'PASS', 'abc123', 'v1', '{old_agents[4]}');
-- Written in the target before the placeholder agent with this UUID existed.
INSERT INTO comment (id, workspace_id, issue_id, author_type, author_id, content, type) VALUES
 ('{old_comment}', '{target_ws}', '{kept_issue}', 'agent', '{old_agents[0]}', 'old', 'comment');
INSERT INTO issue_label (id, workspace_id, name, color) VALUES
 ('{bug}', '{source_ws}', 'bug', '#f00'), ('{fresh}', '{source_ws}', 'fresh', '#0f0'),
 ('{target_bug}', '{target_ws}', 'Bug', '#f00'), ('{target_extra}', '{target_ws}', 'extra', '#00f');
INSERT INTO issue_to_label (issue_id, label_id) VALUES
 ('{child}', '{bug}'), ('{child}', '{fresh}'), ('{squad}', '{fresh}');
INSERT INTO issue_subscriber (issue_id, user_type, user_id, reason) VALUES
 ('{child}', 'member', '{source_member}', 'manual'), ('{child}', 'member', '{stranger}', 'manual'),
 ('{child}', 'agent', '{old_agents[5]}', 'commenter'), ('{squad}', 'member', '{source_member}', 'manual');
INSERT INTO chat_session (id, workspace_id, agent_id, creator_id, title) VALUES
 ('{session}', '{source_ws}', '{old_agents[1]}', '{source_member}', 's'),
 ('{lost_session}', '{source_ws}', '{old_agents[1]}', '{stranger}', 's');
INSERT INTO chat_secret (secret_ref, workspace_id, chat_session_id, ciphertext) VALUES
 ('{secret}', '{source_ws}', '{session}', decode('010203', 'hex')),
 ('{lost_secret}', '{source_ws}', '{lost_session}', decode('040506', 'hex'));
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
            self.assertEqual(counts["chat_secret"], 2)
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
            self.assertEqual(report["assignee_exceptions"],
                             {"issue.assignee:member": 1, "issue.assignee:squad": 1})
            self.assertEqual(report["links"], {"issue_to_label": 3, "issue_subscriber": 1})
            self.assertEqual(report["unmapped_subscribers"], 2)  # unlinked person, unmapped agent
            self.assertEqual(report["labels_not_created"], 1)
            index = json.loads((tmp / "out" / "index.json").read_text())
            self.assertEqual({(r["id"], r["source_id"]) for r in index["assignee_exceptions"]},
                             {(unassigned, stranger), (squad, squad)})
            # An unlinked account's chat attachment is the only other ID that may be left out.
            wrong = {**rows, "attachment": [
                dict(r, issue_id=child) if r["id"] == lost_chat_file else r for r in rows["attachment"]]}
            with self.assertRaisesRegex(ValueError, "also belongs to an issue"):
                build(wrong, target, mapping, ledger, files)
            self.assertEqual(report["attachment_without_parent"], 1)
            self.assertEqual(report["attachment_404_exceptions"], 1)
            self.assertEqual(report["identity_exceptions"],
                             {"chat_session": 1, "chat_secret": 1, "chat_message": 1, "attachment": 1})
            self.assertEqual(report["source"]["chat_secret"], 2)
            self.assertEqual(report["planned"]["chat_secret"], 1)
            self.assertEqual(report["unlinked_member_rows_kept"], {"attachment": 2, "issue": 1})
            # prepare + 14 one-row batches + 3 label links + 1 subscriber + ledger
            self.assertEqual(report["batches"], 20)

            # Source rows share the database here, so move them away before importing.
            sql(f"DELETE FROM workspace WHERE id = '{source_ws}';")
            # Wake-up rows have no workspace foreign key. A real target never holds the source's.
            for table in ("issue_wakeup", "issue_child_event"):
                if sql(f"SELECT to_regclass('{table}') IS NOT NULL;") == "t":
                    sql(f"DELETE FROM {table} WHERE workspace_id = '{source_ws}';")

            # The deployed schema allows an agent without a runtime; repository migrations here do not.
            sql("ALTER TABLE agent ALTER COLUMN runtime_id DROP NOT NULL;")
            def table_counts():
                # The search index outbox records every change, including removals.
                return sql("""
SELECT table_name || '=' || (xpath('/row/n/text()', query_to_xml(
    format('SELECT count(*) AS n FROM public.%I', table_name), false, true, '')))[1]::text
FROM information_schema.tables WHERE table_schema = 'public' AND table_type = 'BASE TABLE'
  AND table_name NOT LIKE 'history_import%' AND table_name <> 'search_index_change'
ORDER BY 1;""")

            before = table_counts()
            first = run_batches("apply", tmp / "out", uploads, files)
            self.assertEqual(first["inserted"], 30)  # includes one encrypted chat secret
            # No other table gains a row: no inbox, task, wake-up or activity side effects.
            changed = {line.split("=")[0] for line in set(table_counts().splitlines()) - set(before.splitlines())}
            self.assertEqual(changed, {"agent", "project", "issue_label", "issue", "comment", "chat_session",
                                       "chat_secret", "chat_message", "attachment", "issue_to_label", "issue_subscriber"})
            self.assertEqual(sql(f"SELECT count(*) FROM chat_secret WHERE secret_ref = '{secret}' AND ciphertext = decode('010203', 'hex');"), "1")
            # Only the deployed schema has parent wake-up events.
            events = (f"SELECT count(*) FROM issue_child_event WHERE workspace_id = '{target_ws}';"
                      if sql("SELECT to_regclass('issue_child_event') IS NOT NULL;") == "t" else "SELECT 0;")
            self.assertEqual(sql(events), "0")  # the imported child issue queues no parent wake-up
            replay = run_batches("apply", tmp / "out", uploads, files)
            self.assertEqual(replay["inserted"], 0)
            checked = verify(tmp / "out")
            self.assertTrue(all(r["missing"] == 0 and r["extra"] == 0 for r in checked.values()))
            self.assertEqual(sql(f"""
SELECT assignee_type, assignee_id, project_id, stage, due_date, position, origin_type, origin_id,
       first_executed_at = '2026-01-02T00:00:00Z' FROM issue WHERE id = '{child}';
SELECT assignee_type, assignee_id, stage FROM issue WHERE id = '{sibling}';
SELECT count(*) FROM issue WHERE id IN ('{unassigned}', '{squad}')
    AND assignee_type IS NULL AND assignee_id IS NULL;
SELECT title, status, priority, lead_type, lead_id FROM project WHERE workspace_id = '{target_ws}';
SELECT verdict, verified_ref, criteria_version, verifier_agent_id FROM comment WHERE id = '{verified}';
SELECT string_agg(l.name, ',' ORDER BY l.name) FROM issue_to_label t
    JOIN issue_label l ON l.id = t.label_id WHERE t.issue_id = '{child}';
SELECT issue_id, user_type, user_id FROM issue_subscriber;
""").splitlines(), [
                f"member|{target_member}|{project}|1|2026-12-31|2.5|autopilot|{squad}|t",
                f"agent|{old_agents[3]}|2", "2", f"proj|in_progress|high|agent|{old_agents[2]}",
                f"PASS|abc123|v1|{old_agents[4]}", "Bug,fresh", f"{child}|member|{target_member}",
            ])
            if sql("SELECT to_regclass('issue_wakeup') IS NOT NULL;") == "t":
                self.assertEqual(sql(f"SELECT count(*) FROM issue_wakeup WHERE workspace_id = '{target_ws}';"), "0")
            self.assertEqual(sql(f"""
SELECT count(*), count(archived_at), count(runtime_id), count(*) FILTER (WHERE instructions <> '')
FROM agent WHERE workspace_id = '{target_ws}';
SELECT string_agg(number::text, ',' ORDER BY number) FROM issue WHERE workspace_id = '{target_ws}';
SELECT number FROM issue WHERE id = '{kept_issue}';
SELECT issue_counter FROM workspace WHERE id = '{target_ws}';
SELECT count(*) FROM member WHERE user_id = '{stranger}' AND workspace_id = '{target_ws}';
""").splitlines(), ["12|12|0|0", "1,2,3,4,5,6", "6", "6", "0"])

            # References written after the import still stop the rollback.
            sql(f"INSERT INTO issue_to_label VALUES ('{child}', '{target_extra}');")
            with self.assertRaisesRegex(ValueError, "external reference in issue_to_label"):
                run_batches("rollback", tmp / "out", uploads)
            sql(f"DELETE FROM issue_to_label WHERE label_id = '{target_extra}';")
            later = new()
            sql(f"""INSERT INTO comment (id, workspace_id, issue_id, author_type, author_id, content, type)
VALUES ('{later}', '{target_ws}', '{kept_issue}', 'agent', '{old_agents[0]}', 'new', 'comment');""")
            with self.assertRaisesRegex(ValueError, "still referenced outside the batch"):
                run_batches("rollback", tmp / "out", uploads)
            sql(f"DELETE FROM comment WHERE id = '{later}';")

            undone = run_batches("rollback", tmp / "out", uploads)
            self.assertEqual(undone["deleted"], 12)  # only the placeholder batch was left
            self.assertEqual(table_counts(), before)
            self.assertEqual(sql(f"""
SELECT count(*) FROM agent WHERE workspace_id = '{target_ws}';
SELECT id, number FROM issue WHERE workspace_id = '{target_ws}';
SELECT issue_counter FROM workspace WHERE id = '{target_ws}';
SELECT count(*) FROM comment WHERE id = '{old_comment}';
SELECT (SELECT count(*) FROM history_import_row) + (SELECT count(*) FROM history_import_link)
     + (SELECT count(*) FROM history_import_prior_ref);
""").splitlines(), ["0", f"{kept_issue}|1", "1", "1", "0"])

            # The same plan applies again and rolls back cleanly in one pass.
            self.assertEqual(run_batches("apply", tmp / "out", uploads, files)["inserted"], 30)
            again = run_batches("rollback", tmp / "out", uploads)
            self.assertEqual(again["deleted"], 29)
            self.assertEqual(table_counts(), before)
            self.assertEqual(sql(events), "0")
            self.assertFalse(any((uploads / "history-import-v2").rglob("*.meta.json")))
            print(json.dumps({"report": report, "apply": first, "replay": replay,
                              "verify": checked, "rollback": again}))


if __name__ == "__main__":
    unittest.main()
