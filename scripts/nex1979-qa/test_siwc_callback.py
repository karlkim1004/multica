import json
import base64
import hashlib
from threading import Thread
from urllib.error import HTTPError
from urllib.request import urlopen
import unittest

from siwc_callback import CallbackServer


class SIWCCallbackTests(unittest.TestCase):
    def setUp(self):
        self.server = CallbackServer(("127.0.0.1", 0))
        self.port = self.server.server_address[1]
        self.thread = Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()

    def tearDown(self):
        self.server.shutdown()
        self.server.server_close()
        self.thread.join()

    def get(self, path):
        with urlopen(f"http://127.0.0.1:{self.port}{path}") as response:
            return response.status, json.load(response)

    def test_url_readiness_and_single_use_callback(self):
        status, prepared = self.get("/_qa/prepare")
        self.assertEqual(status, 200)
        self.assertEqual(prepared["status"], "prepared")
        self.assertTrue(prepared["authorization_url_ready"])
        self.assertNotIn("url", prepared)
        attempt = self.server.pending
        self.assertIn("code_challenge_method=S256", attempt["url"])
        self.assertIn("redirect_uri=http%3A%2F%2F127.0.0.1%3A1455%2Fauth%2Fcallback", attempt["url"])
        expected = base64.urlsafe_b64encode(hashlib.sha256(attempt["verifier"].encode()).digest()).rstrip(b"=").decode()
        self.assertEqual(attempt["challenge"], expected)
        self.assertEqual(prepared["state"], attempt["state"])
        self.assertEqual(prepared["code_challenge"], attempt["challenge"])
        status, body = self.get(f"/auth/callback?code=synthetic-discard-me&state={prepared['state']}")
        self.assertEqual(status, 200)
        self.assertEqual(body, {"status": "callback_received", "code_exchanged": False})
        self.assertIsNone(self.server.pending)
        self.assertEqual(self.server.last_result, "callback_code_received_discarded")

    def test_rejects_wrong_state_without_consuming_attempt(self):
        self.get("/_qa/prepare")
        attempt = self.server.pending
        with self.assertRaises(HTTPError) as error:
            urlopen(f"http://127.0.0.1:{self.port}/auth/callback?code=synthetic&state=wrong")
        self.assertEqual(error.exception.code, 400)
        self.assertIs(self.server.pending, attempt)

    def test_health_has_no_credentials(self):
        status, body = self.get("/health")
        self.assertEqual(status, 200)
        self.assertEqual(body, {"status": "ready", "mode": "callback-only-no-exchange"})


if __name__ == "__main__":
    unittest.main()
