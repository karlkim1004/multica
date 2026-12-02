#!/usr/bin/python3
"""QA-only loopback SIWC callback readiness receiver.

This intentionally validates and discards callback codes. It never exchanges,
stores, returns, or logs authorization codes or credentials.
"""

import base64
import hashlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import secrets
from threading import Lock
from urllib.parse import parse_qs, urlencode

HOST = "127.0.0.1"
PORT = 1455
REDIRECT_URI = f"http://{HOST}:{PORT}/auth/callback"
AUTHORIZE_ENDPOINT = "https://auth.openai.com/api/accounts/authorize"
SCOPE = "openid profile email offline_access resource.invoke chatgpt.tokens.use.direct"


def make_attempt():
    state = secrets.token_urlsafe(32)
    verifier = secrets.token_urlsafe(64)
    nonce = secrets.token_urlsafe(32)
    challenge = base64.urlsafe_b64encode(hashlib.sha256(verifier.encode()).digest()).rstrip(b"=").decode()
    params = {
        "client_id": "dynamic_agent_client",
        "agent_name_hint": "NexAI QA",
        "ext_agent_host_id": "urn:uuid:4e540000-2453-4a00-8000-000000000001",
        "response_type": "code",
        "redirect_uri": REDIRECT_URI,
        "scope": SCOPE,
        "resource": "https://api.openai.com/v1",
        "state": state,
        "nonce": nonce,
        "code_challenge_method": "S256",
        "code_challenge": challenge,
    }
    return {"state": state, "verifier": verifier, "nonce": nonce, "challenge": challenge,
            "url": f"{AUTHORIZE_ENDPOINT}?{urlencode(params)}"}


class CallbackServer(ThreadingHTTPServer):
    daemon_threads = True
    allow_reuse_address = False

    def __init__(self, address=(HOST, PORT)):
        super().__init__(address, Handler)
        self.pending = None
        self.last_result = "idle"
        self.lock = Lock()


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *_args):
        pass

    def setup(self):
        self.request.settimeout(10)
        super().setup()

    def _reply(self, status, body):
        raw = json.dumps(body, separators=(",", ":")).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Cache-Control", "no-store")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def do_GET(self):
        server = self.server
        if self.path == "/health":
            self._reply(200, {"status": "ready", "mode": "callback-only-no-exchange"})
            return
        if self.path == "/_qa/prepare":
            with server.lock:
                if server.pending is not None:
                    self._reply(409, {"error": "attempt_pending"})
                    return
                server.pending = make_attempt()
                server.last_result = "prepared"
                attempt = server.pending
            # Do not issue or expose the authorization URL at this readiness gate.
            self._reply(200, {"status": "prepared", "authorization_url_ready": bool(attempt["url"]),
                              "redirect_uri": REDIRECT_URI, "pkce_method": "S256",
                              "state": attempt["state"], "nonce": attempt["nonce"],
                              "code_challenge": attempt["challenge"]})
            return
        if not self.path.startswith("/auth/callback?"):
            self._reply(404, {"error": "not_found"})
            return
        try:
            query = parse_qs(self.path.partition("?")[2], keep_blank_values=True,
                             strict_parsing=True, max_num_fields=16)
        except ValueError:
            self._reply(400, {"error": "invalid_callback"})
            return
        state_values = query.get("state", [])
        code_values = query.get("code", [])
        error_values = query.get("error", [])
        if len(error_values) > 1 or len(code_values) > 1 or (bool(error_values) == bool(code_values)):
            self._reply(400, {"error": "invalid_callback"})
            return
        with server.lock:
            attempt = server.pending
            if attempt is None or len(state_values) != 1 or not secrets.compare_digest(state_values[0], attempt["state"]):
                self._reply(400, {"error": "invalid_state"})
                return
            if code_values:
                # The synthetic/real code is deliberately discarded: no exchange,
                # persistence, forwarding, or logging occurs in this readiness unit.
                server.last_result = "callback_code_received_discarded"
            else:
                server.last_result = "authorization_denied"
            server.pending = None
        self._reply(200, {"status": "callback_received", "code_exchanged": False})

    def do_POST(self):
        self._reply(405, {"error": "method_not_allowed"})


def main():
    server = CallbackServer()
    try:
        server.serve_forever(poll_interval=0.2)
    finally:
        server.server_close()


if __name__ == "__main__":
    main()
