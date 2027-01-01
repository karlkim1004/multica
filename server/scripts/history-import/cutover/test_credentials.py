"""Rules of the credential step that need no database."""
import json
import os
import tempfile
import types
import unittest
from pathlib import Path
from unittest.mock import patch

import credentials

ONE, TWO = "mul_" + "1" * 40, "mul_" + "2" * 40
digest = credentials.digest


class CredentialsTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        root = Path(self.tmp.name)
        self.args = types.SimpleNamespace(screen=root / "screen.json", profile=root / "profile.json", env=root / ".env.sub", hash=[digest(ONE)])
        self.args.screen.write_text(json.dumps({"account1": {"token": ONE, "x": 1}, "account2": {"token": TWO}}))
        self.args.profile.write_text(json.dumps({"token": ONE}))
        self.args.env.write_text("A=1\nJWT_SECRET=old\nB=2\n")
        self.backup, self.sql = root / "backup", []

    def run_apply(self, usable):
        def answer(sql):
            self.sql.append(sql)
            return str(usable)
        with patch.object(credentials, "staged", answer):
            credentials.apply(self.args, self.backup)

    def test_shared_token_gets_one_successor_and_values_stay_out_of_sql(self):
        self.run_apply(2)
        screen = json.loads(self.args.screen.read_text())
        successors = json.loads((self.backup / "successors.json").read_text())
        self.assertEqual(set(successors), {digest(ONE), digest(TWO)})
        self.assertEqual(screen["account1"], {"token": successors[digest(ONE)], "x": 1})
        self.assertEqual(screen["account2"]["token"], successors[digest(TWO)])
        for token in (ONE, TWO, *successors.values()):
            self.assertNotIn(token, self.sql[-1])
        env = self.args.env.read_text()
        self.assertRegex(env, r"\AA=1\nJWT_SECRET=[0-9a-f]{64}\nB=2\n\Z")
        self.assertEqual(json.loads(self.args.profile.read_text()), {"token": ONE})  # in daily use: not yet
        self.assertEqual((self.backup / "successors.json").stat().st_mode & 0o777, 0o600)

    def test_unusable_consumer_stops_before_any_change(self):
        before = [p.read_text() for p in (self.args.screen, self.args.env)]
        with self.assertRaises(credentials.Stop):
            self.run_apply(1)
        self.assertEqual([p.read_text() for p in (self.args.screen, self.args.env)], before)
        self.assertEqual(len(self.sql), 1)

    def test_only_the_staging_copy_is_accepted(self):
        with patch.dict(os.environ, {"STAGE": "multica-sub-postgres-1", "STAGE_DB": "multica"}), self.assertRaises(credentials.Stop):
            credentials.staged("select 1")

    def test_gate_and_step_share_one_definition_of_a_test_account(self):
        gate = (Path(__file__).parent / "cutover_check.sh").read_text()
        line = next(x for x in gate.splitlines() if x.startswith("TEST="))
        self.assertEqual(line[6:-1].replace('\\"', '"'), credentials.TEST)


if __name__ == "__main__":
    unittest.main()
