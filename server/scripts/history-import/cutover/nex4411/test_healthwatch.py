import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import healthwatch


class HealthwatchTests(unittest.TestCase):
    def run_check(self, values, state, config):
        with patch.object(healthwatch, "probe_http", side_effect=[values["backend"], values["screen"]]), \
             patch.object(healthwatch, "probe_ssh", side_effect=[values["backend"], values["database"], values["daemon"]]), \
             patch.object(healthwatch, "send_alert") as alert:
            code = healthwatch.check(config, state)
            return code, alert

    def test_healthy_sends_no_alert(self):
        with tempfile.TemporaryDirectory() as directory:
            config = {"ssh_host": "test", "backend_ready_url": "http://test/ready", "screen_url": "https://test/"}
            code, alert = self.run_check(dict(backend=True, database=True, daemon=True, screen=True),
                                         Path(directory) / "state.json", config)
            self.assertEqual(code, 0)
            alert.assert_not_called()

    def test_backend_incident_alerts_once_and_recovery_is_silent(self):
        with tempfile.TemporaryDirectory() as directory:
            state = Path(directory) / "state.json"
            config = {"ssh_host": "test", "backend_ready_url": "http://test/ready", "screen_url": "https://test/"}
            down = dict(backend=False, database=True, daemon=True, screen=True)
            up = dict(backend=True, database=True, daemon=True, screen=True)
            code, alert = self.run_check(down, state, config)
            self.assertEqual(code, 1)
            alert.assert_called_once()
            code, alert = self.run_check(down, state, config)
            self.assertEqual(code, 1)
            alert.assert_not_called()
            code, alert = self.run_check(up, state, config)
            self.assertEqual(code, 0)
            alert.assert_not_called()

    def test_daemon_incident_alerts_once(self):
        with tempfile.TemporaryDirectory() as directory:
            config = {"ssh_host": "test", "backend_ready_url": "http://test/ready", "screen_url": "https://test/"}
            code, alert = self.run_check(dict(backend=True, database=True, daemon=False, screen=True),
                                         Path(directory) / "state.json", config)
            self.assertEqual(code, 1)
            alert.assert_called_once()
            self.assertIn("daemon", alert.call_args.args[1])

    def test_isolated_delivery_deduplicates_backend_and_daemon_incidents(self):
        with tempfile.TemporaryDirectory() as directory:
            state = Path(directory) / "state.json"
            alerts = Path(directory) / "alerts.log"
            config = {
                "ssh_host": "test",
                "backend_ready_url": "http://test/ready",
                "screen_url": "https://test/",
                "notify_file": str(alerts),
            }
            def check_values(backend, database, daemon, screen):
                with patch.object(healthwatch, "probe_http", return_value=screen), \
                     patch.object(healthwatch, "probe_ssh",
                                  side_effect=[backend, database, daemon]):
                    return healthwatch.check(config, state)

            self.assertEqual(check_values(True, True, True, True), 0)
            self.assertFalse(alerts.exists())
            self.assertEqual(check_values(False, True, True, True), 1)
            self.assertEqual(check_values(False, True, True, True), 1)
            self.assertEqual(check_values(True, True, True, True), 0)
            self.assertEqual(check_values(True, True, False, True), 1)
            self.assertEqual(alerts.read_text(encoding="utf-8").splitlines(), [
                "[NEX-4411 자체 서버 장애] 확인 실패: backend",
                "[NEX-4411 자체 서버 장애] 확인 실패: daemon",
            ])


if __name__ == "__main__":
    unittest.main()
