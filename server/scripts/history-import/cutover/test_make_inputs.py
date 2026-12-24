"""Pure-function tests for the cutover inputs. No database."""
import sys
import unittest
from pathlib import Path
from uuid import uuid4

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))

from history_batches import build
from make_inputs import check_files, mapping, referenced_members

TABLES = ("project", "issue_label", "issue", "comment", "chat_session", "chat_secret", "chat_message", "attachment",
          "issue_to_label", "issue_subscriber", "agent")


class MappingTest(unittest.TestCase):
    def test_build_accepts_the_generated_mapping(self):
        owner, gone, target_user, workspace, issue = (str(uuid4()) for _ in range(5))
        stamp = "2026-01-01T00:00:00Z"
        row = dict(id=issue, parent_issue_id=None, creator_type="member", creator_id=gone, title="t",
                   description=None, status="done", priority="none", number=1,
                   created_at=stamp, updated_at=stamp)
        rows = {table: [] for table in TABLES} | {"issue": [row]}
        dump = [{"table": "issue", "row": row},
                {"table": "chat_session", "row": {"creator_id": owner}}]
        self.assertEqual(referenced_members(dump), {owner, gone})
        made = mapping([{"id": owner, "email": "A@example.invalid"}],
                       [{"id": target_user, "email": "a@example.invalid"}],
                       {"agents": {}, "archive_agents": []}, workspace, referenced_members(dump))
        self.assertEqual(made["users"], {owner: target_user})
        self.assertEqual(made["unlinked_users"], [gone])
        target = dict(workspace=workspace, members=[target_user], agents=[], labels=[], issues=[],
                      issue_counter=0)
        build(rows, target, made, [], Path("/"))

    def test_no_match_and_shared_target_email_fail(self):
        agents = {"agents": {}, "archive_agents": []}
        with self.assertRaisesRegex(ValueError, "no source user"):
            mapping([{"id": "a", "email": ""}], [{"id": "b", "email": ""}], agents, str(uuid4()))
        with self.assertRaisesRegex(ValueError, "share an email"):
            mapping([], [{"id": "b", "email": "x@y"}, {"id": "c", "email": "X@y"}], agents, str(uuid4()))


class CheckFilesTest(unittest.TestCase):
    def test_reports_new_missing_and_ledger_drift(self):
        rows = [{"id": i, "url": f"/uploads/w/{i}", "size_bytes": 3} for i in "abcd"]
        report = check_files(rows, [{"id": "a", "declared_bytes": 3}, {"id": "z", "declared_bytes": 1}],
                             {"w/b": 3, "w/c": 2})
        self.assertEqual(report["new_missing"], ["d"])
        self.assertEqual(report["size_differs"], ["c"])
        self.assertEqual(report["ledger_not_in_source"], ["z"])
        self.assertEqual(report["ledger_file_present"], [])


if __name__ == "__main__":
    unittest.main()
