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
        self.assertIsNone(watchdog.pending_input({"id": "old"}, [earlier, latest, notice]))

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


if __name__ == "__main__":
    unittest.main()
