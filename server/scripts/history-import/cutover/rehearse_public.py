#!/usr/bin/env python3
"""Rehearse public.sh end to end without touching production (NEX-4379). Needs Docker.

    python3 rehearse_public.py --original DIR --workbench DIR [--folder DIR]

--original   the two live site files, read from the public host: aido.nexai.co.kr, multica.nexai.co.kr
--workbench  platform/nexai-workbench of the nexai repository, at the version screen.sh installs
--folder     the folder holding public.sh and its two target files (default: this one)

The edge is nginx 1.18, as on the public host. Behind it the real new-screen server.py answers through
the same path table that screen.sh sets on port 443. Only the backend and the Mac app are stand-ins;
they repeat the status codes the live services returned on 2026-12-25. ssh and scp are replaced by
docker exec and docker cp, so public.sh itself runs unchanged.
"""
import argparse
import hashlib
import os
import shutil
import subprocess
import sys
import tempfile
import time
import uuid
from pathlib import Path

HERE = Path(__file__).resolve().parent
TS = "nexai-server-1.tail96baca.ts.net"
AIDO = "https://aido.nexai.co.kr"
MAC_IP = "100.112.247.102"
SITES = ("aido.nexai.co.kr", "multica.nexai.co.kr")

STUB = r'''
import fcntl, http.client, http.server, json, os, socket, ssl, struct, subprocess, sys, threading
sys.path.insert(0, "/wb")
role, origin, flaky = sys.argv[1], sys.argv[2], sys.argv[3] == "1"
MAC = {"/api/aido/": 404, "/api/aido/app/latest": 200, "/api/v1/ai/": 404, "/api/v1/auth/": 404, "/api/calls/": 303,
       "/api/location/place-name": 422, "/health": 200, "/api/upload-file": 405}
calls = 0

class Base(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.0"
    def log_message(self, *a): pass
    def answer(self, code, headers=()):
        self.send_response(code)
        for k, v in headers: self.send_header(k, v)
        self.send_header("Content-Length", "0"); self.end_headers()

class Mac(Base):
    def do_GET(self):
        global calls
        path = self.path.split("?")[0]
        if path == "/api/calls/":
            calls += 1
            if flaky and calls > 1: return self.answer(500)
        self.answer(MAC.get(path, 200))

class Tailnet(Base):
    """The 443 path table of screen.sh."""
    def do_GET(self):
        path = self.path.split("?")[0]
        if path == "/ws":
            if self.headers.get("Origin") not in (None, "https://aido.nexai.co.kr"):
                return self.answer(403)
            if "workspace_slug=nexai" not in self.path: return self.answer(400)
            if self.headers.get("Upgrade", "").lower() != "websocket": return self.answer(426)
            self.wfile.write(b"HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
            self.wfile.flush(); self.connection.settimeout(10)
            try: self.rfile.read(1)
            except OSError: pass
            return
        if path == "/api/dashboard/llm-limit-status": return self.answer(401)
        if path == "/api/upload-file": return self.answer(405)
        if path.startswith("/api"): return self.answer(404)
        if path.startswith(("/_next", "/login", "/auth/callback")): return self.answer(200)
        c = http.client.HTTPConnection("127.0.0.1", 8765, timeout=10)  # the real new screen
        c.putrequest("GET", self.path, skip_host=True)
        for k, v in self.headers.items(): c.putheader(k, v)
        c.endheaders(); r = c.getresponse(); body = r.read()
        self.send_response_only(r.status)
        for k, v in r.getheaders(): self.send_header(k, v)
        self.end_headers(); self.wfile.write(body)

def serve(addr, handler, tls=False):
    s = http.server.ThreadingHTTPServer(addr, handler)
    if tls:
        x = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER); x.load_cert_chain("/tls/fullchain.pem", "/tls/privkey.pem")
        s.socket = x.wrap_socket(s.socket, server_side=True)
    threading.Thread(target=s.serve_forever).start()

if role == "mac":  # the address exists only on the loopback of the test container
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    fcntl.ioctl(s, 0x8916, struct.pack("16sH2s4s8s", b"lo:1", socket.AF_INET, b"\0\0", socket.inet_aton("100.112.247.102"), b"\0" * 8))
    for port in (3006, 8000, 8081, 8419, 18001): serve(("100.112.247.102", port), Mac)
else:
    from web_auth import password_hash
    json.dump({"ceo": dict(salt="0" * 32, password_hash=password_hash("x", "0" * 32), home="/tmp", profile="t", server_url="http://127.0.0.1:1",
                           workspace_id="w", token="t", writes=True, google_email="owner@example.com")}, open("/tmp/a.json", "w"))
    os.chmod("/tmp/a.json", 0o600)
    subprocess.Popen([sys.executable, "/wb/server.py", "--auth-config", "/tmp/a.json", "--https-origin", origin, "--cli-binary", "/bin/true",
                      "--google-env", "--google-only", "--enable-writes"], stderr=subprocess.DEVNULL,
                     env={**os.environ, "NEXAI_GOOGLE_CLIENT_ID": "cid", "NEXAI_GOOGLE_CLIENT_SECRET": "s", "NEXAI_GOOGLE_ALLOWED_EMAIL": "owner@example.com"})
    serve(("0.0.0.0", 443), Tailnet, tls=True)
print("ready", flush=True)
'''

EDGE = r'''
set -e
mkdir -p /etc/nginx/sites-enabled /etc/letsencrypt /var/cache/nginx/aido-static
for h in aido.nexai.co.kr multica.nexai.co.kr; do
  mkdir -p /etc/letsencrypt/live/$h; cp /tls/fullchain.pem /tls/privkey.pem /etc/letsencrypt/live/$h/
  cp /original/$h /etc/nginx/sites-enabled/$h
done
: > /etc/letsencrypt/options-ssl-nginx.conf; cp /tls/dh.pem /etc/letsencrypt/ssl-dhparams.pem
rm /etc/nginx/conf.d/default.conf
cat > /etc/nginx/conf.d/a.conf <<'CONF'
proxy_cache_path /var/cache/nginx/aido-static keys_zone=aido_static:1m;
log_format aido_timing '$status';
map $args $nexai_img_ok {
    default 0;
    "~^url=(%2F|/)(images|_next(%2F|/)static)((%2F|/)([A-Za-z0-9_@-]|%[89A-F][0-9A-F])([A-Za-z0-9_@.~-]|%20|%[89A-F][0-9A-F])*)+&w=[0-9]+&q=[0-9]+(&dpl=[A-Za-z0-9_.-]*)?$" 1;
}
CONF
echo 'include /etc/nginx/sites-enabled/*;' > /etc/nginx/conf.d/z.conf
printf '#!/bin/sh\nexec "$@"\n' > /usr/local/bin/sudo
printf '#!/bin/sh\n[ "$1 $2" = "reload nginx" ] && exec nginx -s reload\nexit 1\n' > /usr/local/bin/systemctl
chmod +x /usr/local/bin/sudo /usr/local/bin/systemctl
exec nginx -g 'daemon off;'
'''


def run(*args, check=True, **kw):
    p = subprocess.run(args, text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, **kw)
    if check and p.returncode:
        raise SystemExit(f"{' '.join(args[:4])} failed:\n{p.stdout}")
    return p


class Bench:
    def __init__(self, a, tmp):
        self.a, self.tmp, self.failed = a, tmp, 0
        (tmp / "stub.py").write_text(STUB)
        (tmp / "edge.sh").write_text(EDGE)
        tls = tmp / "tls"
        tls.mkdir()
        run("openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "2", "-subj", "/CN=test",
            "-keyout", str(tls / "privkey.pem"), "-out", str(tls / "fullchain.pem"))
        run("openssl", "dhparam", "-dsaparam", "-out", str(tls / "dh.pem"), "2048")
        os.chmod(tls / "privkey.pem", 0o644)

    def expect(self, what, ok, detail=""):
        print(("PASS " if ok else "FAIL ") + what + ("" if ok else f"\n{detail}"), flush=True)
        self.failed += not ok

    def up(self, origin=AIDO, flaky=False):
        self.name = "nex4379-" + uuid.uuid4().hex[:8]
        n, t = self.name, self.tmp
        run("docker", "network", "create", n)
        py = ["-v", f"{t}/stub.py:/stub.py:ro", "-v", f"{t}/tls:/tls:ro", "-v", f"{self.a.workbench}:/wb:ro", "-e", "PYTHONDONTWRITEBYTECODE=1"]
        run("docker", "run", "-d", "--name", f"{n}-ts", "--network", n, "--network-alias", TS, *py, self.a.python, "python3", "/stub.py", "ts", origin, "0")
        run("docker", "run", "-d", "--name", f"{n}-edge", "--network", n, "-v", f"{t}/edge.sh:/edge.sh:ro", "-v", f"{t}/tls:/tls:ro",
            "-v", f"{self.a.original}:/original:ro", "nginx:1.18", "bash", "/edge.sh")
        run("docker", "run", "-d", "--name", f"{n}-mac", "--network", f"container:{n}-edge", "--cap-add", "NET_ADMIN", *py,
            self.a.python, "python3", "/stub.py", "mac", "-", str(int(flaky)))
        shims = t / n
        shims.mkdir()
        (shims / "ssh").write_text(f'#!/bin/bash\nexec docker exec -i {n}-edge bash -c "${{@: -1}}"\n')
        (shims / "scp").write_text(f'#!/bin/bash\nto=${{@: -1}}; exec docker cp -q "${{@: -2:1}}" "{n}-edge:${{to#*:}}"\n')
        # `check` also asks the public address from outside; keep that inside the bench too.
        for f in shims.iterdir():
            f.chmod(0o755)
        for host in SITES:
            run("docker", "exec", f"{n}-edge", "bash", "-c", f"echo 127.0.0.1 {host} >> /etc/hosts")
        self.env = {**os.environ, "PATH": f"{shims}:{os.environ['PATH']}", "SMOKE_WAIT": "1"}
        for _ in range(40):
            if self.get("/health")[0] == "200" and run("docker", "exec", f"{n}-ts", "python3", "-c",
                                                       "import socket;socket.create_connection(('127.0.0.1',8765),1)", check=False).returncode == 0:
                return self
            time.sleep(0.25)
        raise SystemExit("bench did not start:\n" + run("docker", "logs", f"{n}-edge", check=False).stdout)

    def __enter__(self):
        return self

    def __exit__(self, *_):
        run("docker", "rm", "-f", *(f"{self.name}-{x}" for x in ("mac", "edge", "ts")), check=False)
        run("docker", "network", "rm", self.name, check=False)

    def get(self, path, host="aido.nexai.co.kr"):
        p = run("docker", "exec", f"{self.name}-edge", "curl", "-sk", "--max-time", "5", "-D-", "-o", "/dev/null",
                "--resolve", f"{host}:443:127.0.0.1", f"https://{host}{path}", check=False)
        return (p.stdout.split() + ["", ""])[1], p.stdout.lower()

    def public(self, action):
        return run("bash", str(self.a.folder / "public.sh"), action, check=False, env=self.env)

    def sites(self):
        out = run("docker", "exec", f"{self.name}-edge", "sha256sum", *(f"/etc/nginx/sites-enabled/{s}" for s in SITES)).stdout
        return [line.split()[0] for line in out.splitlines()]


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--original", type=lambda s: Path(s).resolve(), required=True)
    p.add_argument("--workbench", type=lambda s: Path(s).resolve(), required=True)
    p.add_argument("--folder", type=lambda s: Path(s).resolve(), default=HERE)
    p.add_argument("--python", default="python:3.12-slim")
    a = p.parse_args()
    sha = lambda folder: [hashlib.sha256((folder / s).read_bytes()).hexdigest() for s in SITES]
    before, after = sha(a.original), sha(a.folder)
    tmp = Path(tempfile.mkdtemp(prefix="nex4379-", dir=Path.home()))
    try:
        b = Bench(a, tmp)
        with b.up():
            r = b.public("check")
            b.expect("check passes and changes nothing", r.returncode == 0 and b.sites() == before, r.stdout)
            r = b.public("apply")
            print(r.stdout)
            b.expect("apply passes against the real screen", r.returncode == 0 and "APPLY PASS" in r.stdout and b.sites() == after, r.stdout)
            r = b.public("apply")
            b.expect("a second apply passes", r.returncode == 0 and "already target" in r.stdout and b.sites() == after, r.stdout)
            _, h = b.get("/_next/static/x.js")
            b.expect("static files carry the five headers and the cache status", all(x in h for x in (
                "strict-transport-security:", "x-content-type-options:", "x-frame-options:", "referrer-policy:", "permissions-policy:", "x-aido-static-cache:")), h)
            codes = [b.get("/auth/google/start")[0] for _ in range(8)]
            b.expect(f"repeated sign-in starts are limited {codes}", codes[0] == "302" and codes[-1] == "429", codes)
            for path in ("/api/aido/app/download/latest", "/api/aido/board/", "/_next/image?url=/login&w=64&q=75"):
                code, _ = b.get(path)
                b.expect(f"restricted AIDO path returns 404: {path}", code == "404", code)
            code, _ = b.get("/_next/image?url=/images/logo.png&w=64&q=75")
            b.expect("allowed static image optimizer path is reachable", code == "200", code)
            r = b.public("rollback")
            b.expect("rollback restores both files byte for byte", r.returncode == 0 and b.sites() == before, r.stdout)
            r = b.public("rollback")
            b.expect("a second rollback passes", r.returncode == 0 and b.sites() == before, r.stdout)
        with b.up():
            b.public("apply")
            run("docker", "exec", f"{b.name}-edge", "cp", f"/original/{SITES[1]}", f"/etc/nginx/sites-enabled/{SITES[1]}")
            r = b.public("apply")
            b.expect("apply finishes a half-done switch", r.returncode == 0 and b.sites() == after, r.stdout)
        with b.up(origin=f"https://{TS}"):
            r = b.public("apply")
            b.expect("a screen that refuses this address is caught and undone", r.returncode != 0 and "/ status=403" in r.stdout and b.sites() == before, r.stdout)
        with b.up(flaky=True):
            r = b.public("apply")
            b.expect("an app endpoint that breaks is caught and undone", r.returncode != 0 and "/api/calls/ status=500 before=303" in r.stdout and b.sites() == before, r.stdout)
    finally:
        shutil.rmtree(tmp, ignore_errors=True)
    print("REHEARSAL FAILED" if b.failed else "REHEARSAL PASS")
    return bool(b.failed)


if __name__ == "__main__":
    sys.exit(main())
