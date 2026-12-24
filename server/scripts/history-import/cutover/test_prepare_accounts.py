import contextlib
import io
import json
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import prepare_accounts


class PrepareAccountsTest(unittest.TestCase):
    def test_writes_private_files_with_lowercase_google_emails(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            homes = [root / "home-one", root / "home-two"]
            for home in homes:
                home.mkdir()
            answers = iter([
                "member", str(homes[0]), "profile-one", "http://127.0.0.1:8080",
                "admin", str(homes[1]), "profile-two", "http://127.0.0.1:8080",
            ])
            hidden = iter([
                "ONE@EXAMPLE.TEST", "One", "token-one",
                "TWO@EXAMPLE.TEST", "Two", "token-two",
            ])
            output = io.StringIO()
            with patch("builtins.input", side_effect=lambda _: next(answers)), \
                    patch("getpass.getpass", side_effect=lambda _: next(hidden)), \
                    patch("sys.argv", ["prepare_accounts.py", "--stage-root", str(root / "stage"),
                                        "--workspace-id", "00000000-0000-4000-8000-000000000001"]), \
                    contextlib.redirect_stdout(output):
                prepare_accounts.main()

            stage = root / "stage"
            account_input = stage / "accounts.tsv"
            screen_input = stage / "screen-accounts.json"
            self.assertEqual(stage.stat().st_mode & 0o777, 0o700)
            self.assertEqual(account_input.stat().st_mode & 0o777, 0o600)
            self.assertEqual(screen_input.stat().st_mode & 0o777, 0o600)
            self.assertEqual(account_input.read_text().splitlines()[0].split("\t")[0], "one@example.test")
            self.assertEqual(account_input.read_text().splitlines()[1].split("\t")[0], "two@example.test")
            accounts = json.loads(screen_input.read_text())
            self.assertEqual(accounts["account1"]["google_email"], "one@example.test")
            self.assertEqual(accounts["account2"]["google_email"], "two@example.test")
            self.assertNotIn("token-one", output.getvalue())
            self.assertNotIn("ONE@EXAMPLE.TEST", output.getvalue())
            self.assertIn("Prepared two private account inputs", output.getvalue())


if __name__ == "__main__":
    unittest.main()
