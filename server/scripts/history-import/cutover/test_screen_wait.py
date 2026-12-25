"""The screen wait must survive the gap between `systemctl restart` and the first listen."""
import http.server
import re
import socket
import subprocess
import sys
import threading
import time
import unittest
from pathlib import Path

SCREEN = Path(__file__).resolve().parent / "screen.sh"


def probe() -> str:
    found = re.search(r'python3 - "\$\{SCREEN_VERIFY_URL[^\n]*\\\n[^\n]*\n(.*?)\nPY\n', SCREEN.read_text(encoding="utf-8"), re.S)
    return found.group(1)


class Screen(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        ok = self.headers["Host"] == "aido.nexai.co.kr"
        self.send_response(302 if ok else 403)
        self.send_header("Location", "/nexai/issues")
        self.end_headers()

    def log_message(self, *args):
        pass


class ScreenWait(unittest.TestCase):
    def test_waits_until_the_restarted_service_listens(self):
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            port = sock.getsockname()[1]
        started = time.monotonic()
        waiting = subprocess.Popen([sys.executable, "-c", probe(), f"http://127.0.0.1:{port}/"], stderr=subprocess.PIPE)
        try:
            time.sleep(2)  # nothing listens yet: connection refused
            self.assertIsNone(waiting.poll(), "gave up on a refused connection")
            server = http.server.HTTPServer(("127.0.0.1", port), Screen)
            threading.Thread(target=server.serve_forever, daemon=True).start()
            self.addCleanup(server.server_close)
            self.addCleanup(server.shutdown)
            self.assertEqual(waiting.wait(timeout=15), 0)
            self.assertLess(time.monotonic() - started, 15)
        finally:
            waiting.kill()
            waiting.communicate()


if __name__ == "__main__":
    unittest.main()
