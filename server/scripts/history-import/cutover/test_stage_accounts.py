import contextlib
import hashlib
import io
import json
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import stage_accounts


class StageAccountsTest(unittest.TestCase):
    def test_existing_owner_token_and_new_member_token_are_idempotent_and_reversible(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            home_root = root / "accounts"
            home_root.mkdir(mode=0o700)
            home_one = root / "owner-home"
            home_one.mkdir(mode=0o700)
            users = {
                "owner@example.test": "00000000-0000-4000-8000-000000000001",
                "karen@example.test": "00000000-0000-4000-8000-000000000002",
            }
            source_token = "mul_" + "a" * 40
            source_hash = hashlib.sha256(source_token.encode()).hexdigest()
            account_input = root / "accounts.tsv"
            account_input.write_text(
                f"owner@example.test\tOwner\t00000000-0000-4000-8000-000000000010\towner\n"
                f"karen@example.test\tKaren\t00000000-0000-4000-8000-000000000010\tmember\n"
            )
            current = root / "current.json"
            current.write_text(json.dumps({"owner": {
                "salt": "00" * 16, "password_hash": "11" * 32,
                "home": str(home_one), "profile": "owner-profile",
                "server_url": "http://127.0.0.1:8080",
                "workspace_id": "00000000-0000-4000-8000-000000000010",
                "token": source_token, "writes": True, "google_email": "owner@example.test",
            }}))
            output = root / "screen-accounts.json"
            manifest = root / "manifest.json"
            arguments = ["stage_accounts.py", "--input", str(account_input), "--current", str(current),
                         "--output", str(output), "--manifest", str(manifest), "--home-root", str(home_root),
                         "--server-url", "http://127.0.0.1:18100", "--container", "nex4406-isolated", "--database", "nex4149_isolated", "apply"]

            member_hashes = set()
            deleted = []
            def fake_psql(_container, _database, sql):
                if 'SELECT lower(email)' in sql:
                    return "\n".join(f"{email}\t{user_id}" for email, user_id in users.items())
                if "token_hash=" in sql and sql.startswith("SELECT EXISTS"):
                    if source_hash in sql:
                        return "t"
                    import re
                    token_hash = re.search(r"token_hash='([0-9a-f]+)'", sql).group(1)
                    return "t" if token_hash in member_hashes else "f"
                if sql.startswith("INSERT INTO personal_access_token"):
                    import re
                    token_hash = re.search(r"VALUES \('[0-9a-f-]+'::uuid,'[^']+','([0-9a-f]+)'", sql).group(1)
                    member_hashes.add(token_hash)
                    return "pat-id"
                if sql.startswith("DELETE FROM personal_access_token"):
                    import re
                    token_hash = re.search(r"token_hash='([0-9a-f]+)'", sql).group(1)
                    deleted.append(token_hash)
                    member_hashes.discard(token_hash)
                    return ""
                self.fail("unexpected psql statement")

            stdout = io.StringIO()
            with patch("sys.argv", arguments), patch.object(stage_accounts, "psql", side_effect=fake_psql), \
                    contextlib.redirect_stdout(stdout):
                stage_accounts.main()
            staged = json.loads(output.read_text())
            owner = staged["account1"]
            member = staged["account2"]
            self.assertEqual(owner["server_url"], "http://127.0.0.1:18100")
            self.assertEqual(owner["token"], source_token)
            self.assertRegex(member["token"], r"^mul_[0-9a-f]{40}$")
            self.assertEqual(member["home"], str(home_root / users["karen@example.test"]))
            self.assertEqual(Path(member["home"]).stat().st_mode & 0o777, 0o700)
            self.assertEqual(output.stat().st_mode & 0o777, 0o600)
            token_hash = hashlib.sha256(member["token"].encode()).hexdigest()
            self.assertEqual(member_hashes, {token_hash})
            self.assertNotIn(member["token"], stdout.getvalue())

            with patch("sys.argv", arguments), patch.object(stage_accounts, "psql", side_effect=fake_psql), \
                    contextlib.redirect_stdout(io.StringIO()):
                stage_accounts.main()
            self.assertEqual(len(member_hashes), 1)
            self.assertEqual(json.loads(output.read_text())["account2"]["token"], member["token"])

            rollback_args = arguments[:-1] + ["rollback"]
            with patch("sys.argv", rollback_args), patch.object(stage_accounts, "psql", side_effect=fake_psql), \
                    contextlib.redirect_stdout(io.StringIO()):
                stage_accounts.main()
            self.assertEqual(deleted, [token_hash])
            self.assertFalse(output.exists())
            self.assertFalse(Path(member["home"]).exists())


if __name__ == "__main__":
    unittest.main()
