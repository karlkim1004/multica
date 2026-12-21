"""Integration rehearsal using only the disposable NEX-4149 PostgreSQL database."""
import hashlib
import json
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from uuid import uuid4

from history_import import V2_PSQL


def sql(query):
    result = subprocess.run(V2_PSQL, input=query, text=True, capture_output=True)
    if result.returncode:
        raise AssertionError(result.stderr)
    return result.stdout.strip()


class HistoryImportTest(unittest.TestCase):
    def test_batch_lifecycle(self):
        marker, workspace, member, agent, batch, runtime = (str(uuid4()) for _ in range(6))
        parent, child, comment, reply, system = (str(uuid4()) for _ in range(5))
        session, user_message, assistant_message = (str(uuid4()) for _ in range(3))
        issue_file, comment_file, chat_file, session_file = (str(uuid4()) for _ in range(4))
        stamp = "2026-01-01T00:00:00Z"
        later = "2026-01-01T00:00:01Z"
        timestamps = {"created_at": stamp, "updated_at": stamp}

        def issue(row_id, parent_id, kind, author, number):
            return dict(id=row_id, workspace_id=workspace, parent_issue_id=parent_id,
                        creator_type=kind, creator_id=author, title="합성", description="fixture",
                        status="done", priority="none", number=number,
                        metadata={"fixture": True}, **timestamps)

        def note(row_id, parent_id, kind, author, note_type):
            return dict(id=row_id, workspace_id=workspace, issue_id=child, parent_id=parent_id,
                        author_type=kind, author_id=author, type=note_type, content="fixture",
                        **timestamps)

        def attachment(row_id, kind, uploader, **links):
            data = b"\x00fixture\xff" + row_id.encode()
            parents = dict.fromkeys(("issue_id", "comment_id", "chat_session_id", "chat_message_id"))
            return dict(id=row_id, workspace_id=workspace, uploader_type=kind,
                        uploader_id=uploader, filename=f"{kind}.txt", content_type="text/plain",
                        created_at=stamp, source_key=f"fixture/{row_id}",
                        sha256=hashlib.sha256(data).hexdigest(), data_hex=data.hex(),
                        **(parents | links))

        manifest = {
            "version": 2,
            "issue": [issue(child, parent, "agent", agent, 2),
                      issue(parent, None, "member", member, 1)],
            "comment": [note(reply, comment, "agent", agent, "comment"),
                        note(comment, None, "member", member, "comment"),
                        note(system, None, "system", "00000000-0000-0000-0000-000000000000", "system")],
            "chat_session": [dict(id=session, workspace_id=workspace, creator_id=member,
                                  agent_id=agent, title="fixture", status="archived", **timestamps)],
            "chat_message": [
                dict(id=user_message, chat_session_id=session, role="user",
                     sender=dict(type="member", id=member), content="fixture 1", created_at=stamp),
                dict(id=assistant_message, chat_session_id=session, role="assistant",
                     sender=dict(type="agent", id=agent), content="fixture 2", created_at=later),
            ],
            "attachment": [
                attachment(issue_file, "member", member, issue_id=parent),
                attachment(comment_file, "agent", agent, issue_id=child, comment_id=reply),
                attachment(chat_file, "member", member, chat_session_id=session,
                           chat_message_id=user_message),
                attachment(session_file, "agent", agent, chat_session_id=session),
            ],
        }
        sql(f"""
BEGIN;
CREATE TABLE IF NOT EXISTS history_import_isolation (purpose text PRIMARY KEY);
INSERT INTO history_import_isolation VALUES ('NEX-4149:{marker}');
INSERT INTO workspace (id, name, slug) VALUES ('{workspace}', 'fixture', '{workspace}');
INSERT INTO "user" (id, name, email) VALUES ('{member}', 'fixture', '{member}@example.invalid');
INSERT INTO member (workspace_id, user_id, role) VALUES ('{workspace}', '{member}', 'member');
INSERT INTO agent_runtime (id, workspace_id, name, runtime_mode, provider)
VALUES ('{runtime}', '{workspace}', 'fixture', 'local', 'codex');
INSERT INTO agent (id, workspace_id, name, runtime_mode, runtime_id)
VALUES ('{agent}', '{workspace}', 'fixture', 'local', '{runtime}');
COMMIT;
""")
        self.addCleanup(sql, f"""
DELETE FROM workspace WHERE id = '{workspace}';
DELETE FROM "user" WHERE id = '{member}';
DELETE FROM history_import_isolation WHERE purpose = 'NEX-4149:{marker}';
""")

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / ".history-import-v2-isolation").write_text(marker)
            path = root / "fixture.json"
            path.write_text(json.dumps(manifest), encoding="utf-8")
            files = root / "history-import-v2" / batch
            script = Path(__file__).with_name("history_import.py")

            def run(action, *extra, ok=True):
                result = subprocess.run(
                    [sys.executable, str(script), action, "--batch", batch,
                     "--upload-root", str(root), *extra],
                    capture_output=True, text=True,
                )
                self.assertEqual(result.returncode == 0, ok, result.stderr)
                if not ok:
                    return result.stderr
                return [json.loads(line) for line in result.stdout.splitlines()]

            def load(ok=True):
                return run("import", "--manifest", str(path), ok=ok)

            def check_outputs(output, expected):
                for item in expected:
                    self.assertIn(item, output)
                self.assertIn(dict(inbox_before=0, inbox_after=0, tasks_before=0, tasks_after=0,
                                   webhooks_before=0, webhooks_after=0), output)

            first = load()
            check_outputs(first, [{"inserted": 12}, {"attachment_files": 4}])
            self.assertEqual(run("export"), [manifest])
            targets = sql(f"""
SELECT id, parent_issue_id, creator_type, creator_id FROM issue WHERE id = '{child}';
SELECT id, parent_id, author_type, author_id FROM comment WHERE id = '{reply}';
SELECT creator_id, agent_id FROM chat_session WHERE id = '{session}';
SELECT id, role, sender_id FROM chat_message WHERE chat_session_id = '{session}' ORDER BY created_at;
SELECT issue_id, comment_id, uploader_type, uploader_id, content_type, url
FROM attachment WHERE id = '{comment_file}';
SELECT chat_session_id, chat_message_id FROM attachment WHERE id = '{chat_file}';
""").splitlines()
            self.assertEqual(targets, [
                f"{child}|{parent}|agent|{agent}", f"{reply}|{comment}|agent|{agent}",
                f"{member}|{agent}", f"{user_message}|user|{member}", f"{assistant_message}|assistant|",
                f"{child}|{reply}|agent|{agent}|text/plain|/uploads/history-import-v2/{batch}/{comment_file}",
                f"{session}|{user_message}",
            ])
            for row in manifest["attachment"]:
                self.assertEqual(hashlib.sha256((files / row["id"]).read_bytes()).hexdigest(), row["sha256"])
                sidecar = json.loads((files / (row["id"] + ".meta.json")).read_text())
                self.assertEqual(sidecar, {"filename": row["filename"], "content_type": "text/plain"})
            check_outputs(load(), [{"inserted": 0}, {"attachment_files": 4}])

            # A changed replay cannot overwrite either PostgreSQL or a file.
            manifest["issue"][0]["title"] = "changed"
            path.write_text(json.dumps(manifest), encoding="utf-8")
            load(ok=False)
            manifest["issue"][0]["title"] = "합성"
            self.assertEqual(run("export"), [manifest])

            # Repair an interrupted file publish without rewriting the database.
            (files / chat_file).unlink()
            check_outputs(run("sync"), [{"attachment_files": 4}])
            self.assertEqual((files / chat_file).read_bytes(),
                             bytes.fromhex(manifest["attachment"][2]["data_hex"]))

            external = str(uuid4())
            sql(f"""INSERT INTO issue (id, workspace_id, parent_issue_id, creator_type,
                     creator_id, title, number) VALUES ('{external}', '{workspace}', '{child}',
                     'agent', '{agent}', 'fixture external reference', 3);""")
            run("rollback", ok=False)
            self.assertTrue(files.is_dir())
            self.assertEqual(run("export"), [manifest])
            sql(f"DELETE FROM issue WHERE id = '{external}';")

            rolled_back = run("rollback")
            check_outputs(rolled_back, [{"physical_rows_remaining": 0}, {"remaining": 0},
                                        {"attachment_files": 0}])
            self.assertFalse(files.exists())
            run("export", ok=False)
            check_outputs(run("rollback"), [{"physical_rows_remaining": 0}, {"attachment_files": 0}])

            # A database error late in import must leave every table and upload empty.
            manifest["attachment"][-1]["chat_session_id"] = str(uuid4())
            path.write_text(json.dumps(manifest), encoding="utf-8")
            load(ok=False)
            self.assertFalse(files.exists())
            self.assertEqual(sql(f"SELECT count(*) FROM issue WHERE workspace_id = '{workspace}';"), "0")
            run("export", ok=False)
            manifest["attachment"][-1]["chat_session_id"] = session
            path.write_text(json.dumps(manifest), encoding="utf-8")
            files.parent.rmdir()
            files.parent.touch()
            self.assertIn("DB 커밋 완료", load(ok=False))
            self.assertEqual(run("export"), [manifest])
            files.parent.unlink()
            check_outputs(run("sync"), [{"attachment_files": 4}])
            check_outputs(load(), [{"inserted": 0}, {"attachment_files": 4}])
            check_outputs(run("rollback"), [{"physical_rows_remaining": 0}, {"attachment_files": 0}])
            self.assertFalse(files.exists())
            print(json.dumps({"import": first, "rollback": rolled_back}, ensure_ascii=False))


if __name__ == "__main__":
    unittest.main()
