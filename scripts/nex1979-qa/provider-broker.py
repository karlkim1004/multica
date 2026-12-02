#!/usr/bin/env python3
"""Forward only the QA model's streaming Responses requests over a private socket."""

import http.client
import http.server
import ipaddress
import json
import os
from pathlib import Path
import socket
import socketserver
import ssl
import sys

MAX_REQUEST_BYTES = 2 * 1024 * 1024
MODEL = "gpt-6-luna"
PROVIDER_HOST = "api.openai.com"


class ProviderConnection(http.client.HTTPSConnection):
    def __init__(self, address):
        super().__init__(PROVIDER_HOST, 443, timeout=90)
        self.address = address

    def connect(self):
        raw = socket.create_connection((self.address, self.port), self.timeout)
        try:
            self.sock = ssl.create_default_context().wrap_socket(raw, server_hostname=PROVIDER_HOST)
        except BaseException:
            raw.close()
            raise


class Handler(http.server.BaseHTTPRequestHandler):
    def log_message(self, *_args):
        # Requests, credentials, and upstream error bodies must stay out of logs.
        pass

    def setup(self):
        self.request.settimeout(30)
        super().setup()

    def do_POST(self):
        if self.path != "/v1/responses":
            self.send_error(404)
            return
        try:
            size = int(self.headers.get("Content-Length", "0"))
            if size < 1 or size > MAX_REQUEST_BYTES or self.headers.get("Transfer-Encoding"):
                raise ValueError
            payload = json.loads(self.rfile.read(size))
            if not isinstance(payload, dict):
                raise ValueError
        except (ValueError, TimeoutError):
            self.send_error(400)
            return
        if payload.get("model") != MODEL or payload.get("stream") is not True:
            self.send_error(403)
            return

        payload["store"] = False
        upstream = ProviderConnection(self.server.provider_address)
        try:
            upstream.request(
                "POST", "/v1/responses", body=json.dumps(payload).encode(),
                headers={
                    "Authorization": "Bearer " + self.server.token,
                    "Content-Type": "application/json",
                    "Accept": "text/event-stream",
                },
            )
            response = upstream.getresponse()
            if response.status != 200 or response.headers.get_content_type() != "text/event-stream":
                self.send_error(502, "Provider rejected request")
                upstream.close()
                return
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.end_headers()
        except (OSError, http.client.HTTPException):
            self.send_error(502)
            upstream.close()
            return

        try:
            while chunk := response.read1(65536):
                self.wfile.write(chunk)
        except (OSError, http.client.HTTPException):
            pass
        finally:
            upstream.close()


def main():
    token_path, = sys.argv[1:]
    if os.geteuid() == 0:
        raise SystemExit("Run under the dedicated QA broker identity")
    try:
        address = ipaddress.ip_address(os.environ.get("QA_PROVIDER_IP", ""))
        if not address.is_global or address.is_multicast:
            raise ValueError
    except ValueError:
        raise SystemExit("A public QA provider IP is required")
    token = Path(token_path).read_text().strip()
    if not token or any(not char.isascii() or char.isspace() for char in token):
        raise SystemExit("Invalid QA broker credential")
    if os.environ.get("LISTEN_PID") != str(os.getpid()) or os.environ.get("LISTEN_FDS") != "1":
        raise SystemExit("Expected exactly one systemd listener")
    with socket.socket(fileno=3) as listener:
        if listener.family != socket.AF_UNIX or not listener.getsockopt(socket.SOL_SOCKET, socket.SO_ACCEPTCONN):
            raise SystemExit("Expected a listening Unix socket")
        with socketserver.UnixStreamServer(listener.getsockname(), Handler, bind_and_activate=False) as server:
            server.socket.close()
            server.socket = listener
            server.token = token
            server.provider_address = str(address)
            server.serve_forever()


if __name__ == "__main__":
    main()
