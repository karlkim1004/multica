from contextlib import ExitStack
from io import StringIO
from pathlib import Path
import json
import subprocess
import tempfile
import unittest
from unittest.mock import patch
from urllib.error import HTTPError, URLError

import watchdog


class WatchdogRecoveryTests(unittest.TestCase):
    def test_server_order_disambiguates_inputs_in_the_same_second(self):
        earlier = {"role": "user", "id": "z", "task_id": "old", "created_at": "2026-12-22T06:08:33Z"}
        latest = dict(earlier, id="a", task_id="new")
        notice = dict(latest, role="assistant")
        self.assertIs(watchdog.pending_input({"id": "new"}, [earlier, latest, notice]), latest)
        self.assertIs(watchdog.pending_input({"id": "old"}, [earlier, latest, notice]), earlier)

    @patch.object(watchdog, "SESSION", "10000000-0000-4000-8000-000000000001")
    @patch.object(watchdog, "build_opener")
    @patch.object(watchdog.time, "sleep")
    @patch.dict(watchdog.os.environ, {
        "MULTICA_SERVER_URL": "https://watchdog.example.test",
        "MULTICA_WORKSPACE_ID": "fixture",
        "MULTICA_TOKEN": "fixture",
    })
    def test_transient_retries_are_bounded(self, sleep, build_opener):
        opener = build_opener.return_value
        opener.open.side_effect = URLError("fixture")
        with self.assertRaisesRegex(RuntimeError, "retries exhausted"):
            watchdog.watchdog_request(watchdog.SESSION, watchdog.SESSION, "POST")
        self.assertEqual(opener.open.call_count, 3)
        self.assertEqual([call.args for call in sleep.call_args_list], [(1,), (2,)])
        self.assertTrue(all(call.kwargs == {"timeout": 5} for call in opener.open.call_args_list))

        opener.reset_mock()
        sleep.reset_mock()
        opener.open.side_effect = HTTPError("", 403, "fixture", {}, None)
        with self.assertRaisesRegex(RuntimeError, "rejected"):
            watchdog.watchdog_request(watchdog.SESSION, watchdog.SESSION, "POST")
        self.assertEqual(opener.open.call_count, 1)
        sleep.assert_not_called()

    @patch.object(watchdog, "notify")
    @patch.object(watchdog, "log")
    @patch.object(watchdog, "watchdog_request")
    def test_ineligible_and_failure_notify_with_static_text(self, request, log, notify):
        for outcome in ({"status": "ineligible"}, RuntimeError("sensitive error fixture")):
            with self.subTest(outcome=type(outcome)):
                request.side_effect = [outcome]
                watchdog.recover_chat("sensitive task fixture", "sensitive message fixture")
        self.assertEqual(notify.call_count, 2)
        for call in notify.call_args_list:
            self.assertNotIn("sensitive", call.args[0])
        self.assertEqual(
            [call.kwargs["reason"] for call in log.call_args_list if "reason" in call.kwargs],
            ["ineligible", "api_failure"],
        )


class WatchdogScanTests(unittest.TestCase):
    def setUp(self):
        stack = ExitStack()
        self.addCleanup(stack.close)
        self.base = Path(stack.enter_context(tempfile.TemporaryDirectory()))
        (self.base / "state").mkdir()
        self.statepath = self.base / "state/chat-watchdog.json"
        self.task_id = "10000000-0000-4000-8000-000000000001"
        self.message_id = "10000000-0000-4000-8000-000000000002"
        self.task = dict(id=self.task_id, kind="chat", status="running",
                         chat_session_id=watchdog.SESSION)
        self.message = dict(id=self.message_id, task_id=self.task_id, role="user",
                            created_at="2026-12-22T06:00:00Z")
        stack.enter_context(patch.dict(watchdog.os.environ, {
            "MULTICA_SERVER_URL": "https://watchdog.example.test",
            "MULTICA_WORKSPACE_ID": "fixture",
            "MULTICA_TOKEN": "fixture",
        }))
        stack.enter_context(patch.object(watchdog.sys, "argv", ["watchdog", "--apply"]))
        stack.enter_context(patch.object(watchdog.time, "time", return_value=watchdog.stamp("2026-12-22T06:09:00Z")))
        self.sleep = stack.enter_context(patch.object(watchdog.time, "sleep"))
        for name, value in {
            "BASE": self.base, "host_resources": lambda: {},
            "read_chat_messages": lambda _: [self.message],
            "still_working": lambda *_: False, "session_file_age": lambda *_: None,
            "processes": lambda: {1: {"born": "fixture", "comm": "fixture"}},
            "match": lambda *_: 1,
        }.items():
            stack.enter_context(patch.object(watchdog, name, value))
        self.tasks = stack.enter_context(patch.object(watchdog, "scheduling_tasks", return_value=[self.task]))
        self.notify = stack.enter_context(patch.object(watchdog, "notify"))
        self.terminate = stack.enter_context(patch.object(watchdog, "terminate"))
        self.open = stack.enter_context(patch.object(watchdog, "build_opener")).return_value.open
        self.log = stack.enter_context(patch.object(watchdog, "log"))

    def methods(self):
        return [call.args[0].method for call in self.open.call_args_list]

    def test_persistent_lookup_alerts_once_across_scans(self):
        self.open.side_effect = URLError("private fixture")
        watchdog.main()
        watchdog.main()
        self.assertEqual(self.methods(), ["GET"] * 6)
        self.assertEqual([call.args for call in self.sleep.call_args_list], [(1,), (2,)] * 2)
        self.terminate.assert_not_called()
        self.notify.assert_called_once()
        self.assertIn("최종 답변 조회 장애", self.notify.call_args.args[0])
        self.assertNotIn("private", self.notify.call_args.args[0])
        self.assertEqual(json.loads(self.statepath.read_text())["delay_alerts"][
            f"answer_lookup:{self.message_id}"]["status"], "sent")

    def test_revalidation_outage_preserves_next_scan_recovery(self):
        self.open.side_effect = [
            StringIO('{"status":"pending"}'), *[URLError("fixture")] * 3,
            StringIO('{"status":"pending"}'), StringIO('{"status":"pending"}'),
            StringIO('{"status":"recovered"}'),
        ]
        watchdog.main()
        self.terminate.assert_not_called()
        self.notify.assert_called_once()
        self.assertFalse(json.loads(self.statepath.read_text())[watchdog.SESSION])
        self.tasks.side_effect = [[self.task], [self.task], [dict(self.task, status="failed")]]
        watchdog.main()
        self.terminate.assert_called_once()
        self.assertEqual(self.methods(), ["GET"] * 6 + ["POST"])
        self.assertEqual(self.notify.call_count, 2)
        self.assertIn("복구 중", self.notify.call_args.args[0])

    def test_transient_lookup_then_final_answer_needs_no_notification(self):
        self.open.side_effect = [URLError("fixture"), StringIO('{"status":"already_answered"}')]
        watchdog.main()
        self.assertEqual(self.methods(), ["GET", "GET"])
        self.notify.assert_not_called()
        self.terminate.assert_not_called()

    def test_transient_lookup_failure_recovers_pending_input(self):
        self.open.side_effect = [
            URLError("fixture"), StringIO('{"status":"pending"}'),
            StringIO('{"status":"pending"}'), StringIO('{"status":"recovered"}'),
        ]
        self.tasks.side_effect = [[self.task], [self.task], [dict(self.task, status="failed")]]
        watchdog.main()
        self.assertEqual(self.methods(), ["GET", "GET", "GET", "POST"])
        self.terminate.assert_called_once()
        self.notify.assert_called_once()
        self.assertIn("복구 중", self.notify.call_args.args[0])

    def test_pending_followup_keeps_original_eligible_for_detection(self):
        followup = dict(self.message, id="followup", task_id="queued")
        with patch.object(watchdog, "read_chat_messages", return_value=[self.message, followup]):
            self.open.side_effect = [
                StringIO('{"status":"pending"}'), StringIO('{"status":"pending"}'),
                StringIO('{"status":"ineligible","reason":"followup_pending"}'),
            ]
            self.tasks.side_effect = [[self.task], [self.task], [dict(self.task, status="failed")]]
            watchdog.main()
        self.terminate.assert_called_once()
        self.assertEqual(self.methods(), ["GET", "GET", "POST"])
        self.assertTrue(all(call.args[0].full_url.endswith(self.message_id)
                            for call in self.open.call_args_list))
        self.notify.assert_called_once()
        self.assertIn("복구 중", self.notify.call_args.args[0])

    def test_message_list_outage_counts_scans_until_recovery(self):
        failure = RuntimeError("private fixture")
        with patch.object(watchdog, "read_chat_messages", side_effect=[
            failure, failure, failure, failure, [], failure, failure, failure,
        ]):
            for expected in [0, 0, 1, 1, 1, 1, 1, 2]:
                watchdog.main()
                self.assertEqual(self.notify.call_count, expected)
        self.assertIn("메시지 목록 조회 장애", self.notify.call_args.args[0])
        self.assertNotIn("private", self.notify.call_args.args[0])
        self.terminate.assert_not_called()
        self.open.assert_not_called()

    def test_message_list_revalidation_failures_count_once_per_scan(self):
        self.open.side_effect = lambda *_args, **_kwargs: StringIO('{"status":"pending"}')
        with patch.object(watchdog, "read_chat_messages", side_effect=[
            [self.message], RuntimeError("fixture"),
        ] * 4):
            for expected in [0, 0, 1, 1]:
                watchdog.main()
                self.assertEqual(self.notify.call_count, expected)
        self.assertEqual(self.methods(), ["GET"] * 4)
        self.terminate.assert_not_called()

    def test_direct_issue_does_not_call_chat_api(self):
        direct = dict(self.task, kind="direct", issue_id="fixture", started_at=self.message["created_at"])
        self.tasks.side_effect = [[direct], [direct], [dict(direct, status="failed")]]
        with patch.object(watchdog.sys, "argv", ["watchdog", "--apply", "--kind", "direct", "--test-issue", "fixture"]):
            watchdog.main()
        self.open.assert_not_called()
        self.terminate.assert_called_once()


class ChatMessagesTimeoutTests(unittest.TestCase):
    def check_read(self, responses, expected_timeouts, error=None):
        with tempfile.TemporaryDirectory() as temp, patch.object(watchdog, "BASE", Path(temp)), patch.object(
            watchdog.subprocess, "check_output", side_effect=responses
        ) as command, patch.object(watchdog, "log") as log:
            argv = watchdog.CLI_PREFIX + ["chat", "messages", watchdog.SESSION, "--output", "json"]
            if error:
                with self.assertRaisesRegex(RuntimeError, error):
                    watchdog.read_chat_messages(watchdog.SESSION)
            else:
                self.assertEqual(watchdog.read_chat_messages(watchdog.SESSION), [])
            self.assertEqual([c.args[0] for c in command.call_args_list], [argv] * len(responses))
            self.assertEqual([c.kwargs["timeout"] for c in command.call_args_list], expected_timeouts)
            self.assertTrue(all(
                c.kwargs["operation"] == "chat_messages"
                for c in log.call_args_list if c.args[0].startswith("command_")
            ))

    def test_first_success(self):
        self.check_read(["[]"], [20])

    def test_transient_timeout_recovers(self):
        self.check_read([subprocess.TimeoutExpired("fixture", 20), "[]"], [20, 5])

    def test_persistent_timeout_bounded(self):
        self.check_read([subprocess.TimeoutExpired("fixture", n) for n in (20, 5)], [20, 5], "timed out")

    def test_exit_two_does_not_retry(self):
        self.check_read([subprocess.CalledProcessError(2, "fixture")], [20], "exit_code=2")


if __name__ == "__main__":
    unittest.main()
