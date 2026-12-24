"""Integration rehearsal using only the disposable NEX-4149 PostgreSQL database."""
import hashlib
import json
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from uuid import uuid4

from history_import import TABLES, V2_PSQL, insert, manifest_records, reconcile_attachments


def sql(query):
    result = subprocess.run(V2_PSQL, input=query, text=True, capture_output=True)
    if result.returncode:
        raise AssertionError(result.stderr)
    return result.stdout.strip()


def exception(**links):
    parents = dict.fromkeys(("issue_id", "comment_id", "chat_session_id", "chat_message_id"))
    base = dict(id=str(uuid4()), size_bytes=10, http_status=404, filename="lost.png")
    return base | parents | {"issue_id": str(uuid4())} | links


class ReconcileTest(unittest.TestCase):
    """ID-set completeness. Pure function, no database."""

    def setUp(self):
        self.imported = str(uuid4())
        self.lost = exception()
        self.manifest = {"source_attachment_ids": [self.imported, self.lost["id"]],
                         "attachment_exceptions": [self.lost]}

    def rejects(self, message, imported=None):
        with self.assertRaisesRegex(ValueError, message):
            reconcile_attachments(self.manifest, [self.imported] if imported is None else imported)

    def test_excepted_id_passes(self):
        self.assertEqual(
            reconcile_attachments(self.manifest, [self.imported]),
            dict(source=2, imported=1, exceptions=1, union=2, missing=0, extra=0, overlap=0,
                 filenames_recorded=1, filenames_unrecorded=0))

    def test_id_in_neither_set_fails(self):
        self.manifest["source_attachment_ids"].append(str(uuid4()))
        self.rejects("missing=1 extra=0 overlap=0")

    def test_dropped_exception_fails(self):
        self.manifest["attachment_exceptions"] = []
        self.rejects("missing=1 extra=0 overlap=0")

    def test_id_outside_source_fails(self):
        self.manifest["attachment_exceptions"].append(exception())
        self.rejects("missing=0 extra=1 overlap=0")

    def test_id_in_both_sets_fails(self):
        self.rejects("missing=0 extra=0 overlap=1", [self.imported, self.lost["id"]])

    def test_duplicate_ids_fail(self):
        self.manifest["source_attachment_ids"].append(self.imported)
        self.rejects("duplicate ID in source_attachment_ids")
        self.manifest["source_attachment_ids"].pop()
        self.manifest["attachment_exceptions"].append(self.lost)
        self.rejects("duplicate ID in attachment_exceptions")

    def test_malformed_entries_fail(self):
        for change, message in [
            (dict(sha256=""), "unexpected fields"),
            (dict(data_hex=""), "unexpected fields"),
            (dict(http_status=200), "404"),
            (dict(size_bytes=None), "size"),
            (dict(filename=""), "filename"),
            (dict(issue_id=None), "parent"),
            (dict(issue_id="not-a-uuid"), "UUID"),
        ]:
            with self.subTest(change=change):
                self.manifest["attachment_exceptions"] = [self.lost | change]
                self.rejects(message)


class ChatSecretManifestTest(unittest.TestCase):
    def test_ciphertext_is_imported_as_bytes_under_secret_ref(self):
        secret_ref, workspace, session = (str(uuid4()) for _ in range(3))
        manifest = {"version": 2, "source_attachment_ids": [], "attachment_exceptions": []}
        manifest.update({table: [] for table in TABLES})
        manifest["chat_secret"] = [dict(
            id=secret_ref, workspace_id=workspace, chat_session_id=session,
            ciphertext_hex="001122aabb", created_at="2026-12-24T00:00:00Z")]

        record, = [row for row in manifest_records(str(uuid4()), manifest)
                   if row[0] == "chat_secret"]
        self.assertEqual(record[1], secret_ref)
        self.assertEqual(record[2][0],
                         "secret_ref, workspace_id, chat_session_id, ciphertext, created_at")
        self.assertEqual(record[2][1][3], bytes.fromhex("001122aabb"))
        self.assertIn("decode('001122aabb', 'hex')", insert(record[0], *record[2]))

    def test_malformed_ciphertext_is_rejected(self):
        manifest = {"version": 2, "source_attachment_ids": [], "attachment_exceptions": []}
        manifest.update({table: [] for table in TABLES})
        manifest["chat_secret"] = [dict(
            id=str(uuid4()), workspace_id=str(uuid4()), chat_session_id=str(uuid4()),
            ciphertext_hex="not-hex", created_at="2026-12-24T00:00:00Z")]

        with self.assertRaisesRegex(ValueError, "invalid chat_secret ciphertext"):
            list(manifest_records(str(uuid4()), manifest))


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
                        metadata={"fixture": True}, assignee_type=None, assignee_id=None,
                        project_id=None, stage=None, due_date=None, position=0, origin_type=None,
                        origin_id=None, first_executed_at=None, **timestamps)

        def note(row_id, parent_id, kind, author, note_type):
            return dict(id=row_id, workspace_id=workspace, issue_id=child, parent_id=parent_id,
                        author_type=kind, author_id=author, type=note_type, content="fixture",
                        verdict=None, verified_ref=None, criteria_version=None,
                        verifier_agent_id=None, **timestamps)

        def attachment(row_id, kind, uploader, **links):
            data = b"\x00fixture\xff" + row_id.encode()
            parents = dict.fromkeys(("issue_id", "comment_id", "chat_session_id", "chat_message_id"))
            blobs[row_id] = data
            return dict(id=row_id, workspace_id=workspace, uploader_type=kind,
                        uploader_id=uploader, filename=f"{kind}.txt", content_type="text/plain",
                        created_at=stamp, source_key=f"fixture/{row_id}",
                        sha256=hashlib.sha256(data).hexdigest(), size_bytes=len(data),
                        **(parents | links))

        blobs = {}
        # 149 synthetic exceptions shaped like the real ledger: 133 named, 16 chat without a name.
        lost = [exception(issue_id=child, comment_id=reply) for _ in range(133)]
        lost += [exception(issue_id=None, chat_session_id=session,
                           chat_message_id=user_message, filename=None) for _ in range(16)]
        files_ids = [issue_file, comment_file, chat_file, session_file]
        manifest = {
            "version": 2,
            "source_attachment_ids": files_ids + [row["id"] for row in lost],
            "attachment_exceptions": lost,
            "issue": [issue(child, parent, "agent", agent, 2),
                      issue(parent, None, "member", member, 1)],
            "comment": [note(reply, comment, "agent", agent, "comment"),
                        note(comment, None, "member", member, "comment"),
                        note(system, None, "system", "00000000-0000-0000-0000-000000000000", "system")],
            "chat_secret": [],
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
            originals = root / "originals"
            (originals / "fixture").mkdir(parents=True)
            for row_id, data in blobs.items():
                (originals / "fixture" / row_id).write_bytes(data)
            script = Path(__file__).with_name("history_import.py")

            def run(action, *extra, ok=True):
                result = subprocess.run(
                    [sys.executable, str(script), action, "--batch", batch,
                     "--upload-root", str(root), *extra,
                     *(["--files-root", str(originals)] if action in ("import", "sync") else [])],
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

            # An ID that is neither imported nor excepted stops the batch before any write.
            dropped = manifest["attachment_exceptions"].pop()
            path.write_text(json.dumps(manifest), encoding="utf-8")
            self.assertIn("missing=1", load(ok=False))
            self.assertEqual(sql(f"SELECT count(*) FROM issue WHERE workspace_id = '{workspace}';"), "0")
            self.assertEqual(sql(f"SELECT count(*) FROM attachment WHERE workspace_id = '{workspace}';"), "0")
            manifest["attachment_exceptions"].append(dropped)
            path.write_text(json.dumps(manifest), encoding="utf-8")

            first = load()
            reconciled = dict(attachment_reconciliation=dict(
                source=153, imported=4, exceptions=149, union=153, missing=0, extra=0, overlap=0,
                filenames_recorded=133, filenames_unrecorded=16))
            self.assertIn(reconciled, first)
            ids = ",".join(f"'{row['id']}'" for row in lost)
            self.assertEqual(sql(f"SELECT count(*) FROM attachment WHERE id IN ({ids});"), "0")
            self.assertEqual(sql(f"""SELECT jsonb_array_length(manifest->'attachment_exceptions')
                FROM history_import_batch WHERE id = '{batch}';"""), "149")

            # A later batch cannot turn an excepted ID into an attachment row.
            revived = attachment(lost[0]["id"], "member", member, issue_id=parent)
            (originals / "fixture" / revived["id"]).write_bytes(blobs[revived["id"]])
            later_batch = {**{table: [] for table in ("issue", "comment", "chat_session", "chat_message")},
                           "version": 2, "attachment": [revived],
                           "source_attachment_ids": [revived["id"]], "attachment_exceptions": []}
            later_path = root / "later.json"
            later_path.write_text(json.dumps(later_batch), encoding="utf-8")
            result = subprocess.run(
                [sys.executable, str(script), "import", "--batch", str(uuid4()),
                 "--upload-root", str(root), "--manifest", str(later_path),
                 "--files-root", str(originals)],
                capture_output=True, text=True,
            )
            self.assertNotEqual(result.returncode, 0, result.stdout)
            self.assertEqual(sql(f"SELECT count(*) FROM attachment WHERE id = '{revived['id']}';"), "0")
            check_outputs(first, [{"inserted": 12}, {"attachment_files": 4}])
            self.assertEqual(run("export"), [manifest])
            # The ledger records the digest and size only, never the bytes.
            self.assertEqual(sql(f"""
SELECT count(*) FROM information_schema.columns
WHERE table_name = 'history_import_row' AND data_type = 'bytea';
SELECT count(*), sum(attachment_size) FROM history_import_row
WHERE import_batch_id = '{batch}' AND table_name = 'attachment';
""").splitlines(), ["0", f"4|{sum(len(blobs[row_id]) for row_id in files_ids)}"])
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

            # The ledger is part of the batch payload, so an edited ledger is a changed replay.
            manifest["attachment_exceptions"][0]["size_bytes"] += 1
            path.write_text(json.dumps(manifest), encoding="utf-8")
            load(ok=False)
            manifest["attachment_exceptions"][0]["size_bytes"] -= 1
            self.assertEqual(run("export"), [manifest])

            # A changed original stops the replay and the repair: no other bytes are published.
            (files / chat_file).unlink()
            original = originals / "fixture" / chat_file
            original.write_bytes(b"x" * len(blobs[chat_file]))
            self.assertIn("digest", load(ok=False))
            self.assertIn("DB 커밋 완료", run("sync", ok=False))
            self.assertFalse((files / chat_file).exists())
            original.write_bytes(blobs[chat_file])

            # Repair an interrupted file publish without rewriting the database.
            check_outputs(run("sync"), [{"attachment_files": 4}])
            self.assertEqual((files / chat_file).read_bytes(), blobs[chat_file])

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
