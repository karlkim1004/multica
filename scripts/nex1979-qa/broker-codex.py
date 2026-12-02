#!/usr/bin/env python3
"""Adapt the sandbox's private loopback HTTP to the broker's Unix socket."""

import http.client
import http.server
import socket
import subprocess
import threading


class BrokerConnection(http.client.HTTPConnection):
    def connect(self):
        self.sock = socket.socket(socket.AF_UNIX)
        self.sock.settimeout(self.timeout)
        self.sock.connect("/qa/provider.sock")


class Handler(http.server.BaseHTTPRequestHandler):
    def log_message(self, *_args):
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
            if size < 1 or size > 2 * 1024 * 1024 or self.headers.get("Transfer-Encoding"):
                raise ValueError
            body = self.rfile.read(size)
        except (ValueError, TimeoutError):
            self.send_error(400)
            return

        connection = BrokerConnection("qa-broker", timeout=95)
        try:
            connection.request("POST", self.path, body, {"Content-Type": "application/json"})
            response = connection.getresponse()
            self.send_response(response.status)
            self.send_header("Content-Type", response.headers.get_content_type())
            self.end_headers()
            while chunk := response.read1(65536):
                self.wfile.write(chunk)
        except (OSError, http.client.HTTPException):
            self.close_connection = True
        finally:
            connection.close()


def main():
    with http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler) as relay:
        port = relay.server_address[1]
        worker = threading.Thread(target=relay.serve_forever, daemon=True)
        worker.start()
        try:
            return subprocess.call([
                "/usr/bin/codex", "app-server", "--listen", "stdio://",
                "-c", 'model_provider="qa_broker"',
                "-c", 'model_providers.qa_broker.name="OpenAI QA broker"',
                "-c", f'model_providers.qa_broker.base_url="http://127.0.0.1:{port}/v1"',
                "-c", 'model_providers.qa_broker.wire_api="responses"',
                "-c", "model_providers.qa_broker.requires_openai_auth=false",
                "-c", "model_providers.qa_broker.supports_websockets=false",
                "-c", 'approval_policy="never"',
                "-c", 'sandbox_mode="read-only"',
            ])
        finally:
            relay.shutdown()
            worker.join()


if __name__ == "__main__":
    raise SystemExit(main())
