#!/usr/bin/env python3
"""Run the complete two-account cutover path using disposable local services."""

import hashlib
import json
import os
import pathlib
import shutil
import secrets
import socket
import subprocess
import tempfile
import time
import uuid
import urllib.request
import urllib.error
import urllib.parse


REPO = pathlib.Path(__file__).resolve().parents[4]
CUTOVER = pathlib.Path(__file__).resolve().parent
IMPORTER = CUTOVER.parent / "history_batches.py"
IMAGE = "golang:1.26.1"


def free_port():
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


def run(args, *, env=None, input_text=None, capture=False, check=True):
    return subprocess.run(
        [str(value) for value in args], env=env, input=input_text, text=True,
        check=check, capture_output=capture,
    )


def psql(container, database, sql):
    return run(["docker", "exec", container, "psql", "-XqAt", "-v", "ON_ERROR_STOP=1",
                "-U", "postgres", "-d", database, "-c", sql], capture=True).stdout.strip()


def wait_port(port, timeout=90):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        try:
            with socket.create_connection(("127.0.0.1", port), timeout=1):
                return
        except OSError:
            time.sleep(1)
    raise RuntimeError("disposable service did not start in time")


def screen_request(port, path, host="aido.nexai.co.kr", origin="https://aido.nexai.co.kr", cookie=None):
    headers = {"Host": host, "Origin": origin}
    if cookie:
        headers["Cookie"] = cookie
    request = urllib.request.Request(f"http://127.0.0.1:{port}{path}", headers=headers)
    class NoRedirect(urllib.request.HTTPRedirectHandler):
        def redirect_request(self, *_args, **_kwargs):
            return None
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect)
    try:
        response = opener.open(request, timeout=5)
    except urllib.error.HTTPError as exc:
        response = exc
    with response:
        return response.status, response.headers.get("Location", ""), response.headers, response.read()


def write_fake_tools(bin_dir, serve_state):
    sudo = bin_dir / "sudo"
    sudo.write_text('#!/bin/sh\n[ "$1" = "-n" ] && shift\nexec "$@"\n')
    sudo.chmod(0o700)
    systemctl = bin_dir / "systemctl"
    systemctl.write_text('#!/bin/sh\nexit 0\n')
    systemctl.chmod(0o700)
    tailscale = bin_dir / "tailscale"
    tailscale.write_text("""#!/usr/bin/env python3
import json, os, sys
path = os.environ["FAKE_SERVE_STATE"]
args = sys.argv[1:]
data = json.load(open(path))
if args[:3] == ["serve", "status", "--json"]:
    json.dump(data, sys.stdout)
    print()
    raise SystemExit(0)
if not args or args[0] != "serve" or "--https=443" not in args:
    raise SystemExit(0)
web = data.setdefault("Web", {})
keys = [key for key in web if key.endswith(":443")]
if "off" in args:
    for key in keys:
        del web[key]
else:
    key = keys[0] if keys else "https://screen.test:443"
    config = web.setdefault(key, {"Handlers": {}})
    handlers = config.setdefault("Handlers", {})
    route = next((arg.split("=", 1)[1] for arg in args if arg.startswith("--set-path=")), "/")
    target = next((arg for arg in reversed(args) if arg.startswith(("http://", "https://"))), None)
    if target:
        handlers[route] = {"Proxy": target}
    else:
        handlers.pop(route, None)
json.dump(data, open(path, "w"), sort_keys=True)
""")
    tailscale.chmod(0o700)
    docker = bin_dir / "docker"
    docker.write_text("""#!/bin/bash
args=()
for arg in "$@"; do [[ "$arg" == nex4149-postgres ]] && arg="$NEX4406_DB_CONTAINER"; args+=("$arg"); done
exec /usr/bin/docker "${args[@]}"
""")
    docker.chmod(0o700)


def add_history(repo, root, container, database, workspace, user_ids, upload_root, path_env):
    source_ids = [str(uuid.uuid4()), str(uuid.uuid4())]
    stamp = "2026-12-25T00:00:00Z"
    rows = []
    for index, (source_id, target_id) in enumerate(zip(source_ids, user_ids), 1):
        issue_id, comment_id = str(uuid.uuid4()), str(uuid.uuid4())
        rows.extend([
            {"table": "issue", "row": {
                "id": issue_id, "workspace_id": workspace, "parent_issue_id": None,
                "creator_type": "member", "creator_id": source_id,
                "title": f"NEX4406 synthetic imported history {index}", "description": "fixture",
                "status": "done", "priority": "low", "number": index, "created_at": stamp,
                "updated_at": stamp, "metadata": {}, "assignee_type": None, "assignee_id": None,
                "project_id": None, "stage": None, "due_date": None, "position": index,
                "origin_type": None, "origin_id": None, "first_executed_at": None,
            }},
            {"table": "comment", "row": {
                "id": comment_id, "workspace_id": workspace, "issue_id": issue_id,
                "parent_id": None, "author_type": "member", "author_id": source_id,
                "type": "comment", "content": "synthetic imported comment", "created_at": stamp,
                "updated_at": stamp, "verdict": None, "verified_ref": None,
                "criteria_version": None, "verifier_agent_id": None,
            }},
        ])
    counts = {key: 0 for key in (
        "project", "issue_label", "issue_to_label", "issue_subscriber", "issue", "comment",
        "chat_session", "chat_secret", "chat_message", "attachment",
    )}
    counts["issue"] = counts["comment"] = 2
    dump = root / "source.jsonl"
    dump.write_text("\n".join(json.dumps(row) for row in rows + [
        {"table": "counts", "row": counts | {"attachment_other_workspaces": 0}},
    ]) + "\n")
    target = root / "target.json"
    target.write_text(json.dumps({"workspace": workspace, "issue_counter": 0, "agents": [],
                                  "labels": [], "members": user_ids, "issues": []}))
    mapping = root / "mapping.json"
    mapping.write_text(json.dumps({"target_workspace": workspace,
        "users": dict(zip(source_ids, user_ids)), "unlinked_users": [], "agents": {},
        "archive_agents": []}))
    exceptions = root / "exceptions.jsonl"
    exceptions.write_text("")
    files = root / "source-files"
    files.mkdir()
    out = root / "batches"
    upload_root.mkdir()
    marker = str(uuid.uuid4())
    (upload_root / ".history-import-v2-isolation").write_text(marker)
    psql(container, database, "CREATE TABLE IF NOT EXISTS history_import_isolation (purpose text PRIMARY KEY);")
    psql(container, database, f"INSERT INTO history_import_isolation VALUES ('NEX-4149:{marker}') ON CONFLICT DO NOTHING;")
    env = os.environ | {"PATH": f"{path_env}:{os.environ['PATH']}", "NEX4406_DB_CONTAINER": container}
    run(["python3", IMPORTER, "build", "--dump", dump, "--target", target, "--mapping", mapping,
         "--exceptions", exceptions, "--files-root", files, "--out", out, "--run", str(uuid.uuid4())], env=env)
    run(["python3", IMPORTER, "apply", "--out", out, "--upload-root", upload_root,
         "--files-root", files], env=env)
    run(["python3", IMPORTER, "verify", "--out", out], env=env)
    return out


def main():
    root = pathlib.Path(tempfile.mkdtemp(prefix="nex4406-rehearse-"))
    suffix = uuid.uuid4().hex[:8]
    db_container = f"nex4406-rehearsal-{suffix}"
    api_container = f"nex4406-api-{suffix}"
    db_port, api_port, screen_port = free_port(), free_port(), free_port()
    server = None
    try:
        admin = root / "admin"
        compose = admin / "multica-selfhost"
        stage = admin / "multica-migration/stage11"
        screen_dir = admin / ".config/nexai-workbench-preview"
        app_dir = admin / "nexai-workbench-preview/app"
        dropins = root / "dropins"
        for directory in (compose, stage, screen_dir, app_dir, dropins):
            directory.mkdir(parents=True, mode=0o700)
        backup = root / "backup"
        home_root = admin / ".local/share/nexai-workbench-preview/accounts"
        bin_dir = root / "bin"
        bin_dir.mkdir(mode=0o700)
        serve = root / "serve.json"
        serve.write_text(json.dumps({"Web": {
            "https://screen.test:443": {"Handlers": {"/": {"Proxy": "http://127.0.0.1:3000"}}},
            "https://screen.test:8443": {"Handlers": {"/": {"Proxy": "http://127.0.0.1:8765"}}},
        }}))
        write_fake_tools(bin_dir, serve)
        path_env = str(bin_dir)
        owner_email, member_email = "owner-e2e@example.test", "member-e2e@example.test"
        workspace = str(uuid.uuid4())
        owner_token = "mul_" + secrets.token_hex(20)
        owner_user = str(uuid.uuid4())
        database = "nex4149_isolated"
        db_url = f"postgres://postgres:rehearsal-only@127.0.0.1:{db_port}/{database}?sslmode=disable"

        run(["docker", "run", "-d", "--name", db_container, "-e", "POSTGRES_PASSWORD=rehearsal-only",
             "-e", f"POSTGRES_DB={database}", "-p", f"127.0.0.1:{db_port}:5432", "postgres:16"])
        deadline = time.monotonic() + 90
        while time.monotonic() < deadline:
            status = run(["docker", "exec", db_container, "pg_isready", "-U", "postgres", "-d", database], check=False, capture=True)
            if status.returncode == 0:
                break
            time.sleep(1)
        else:
            raise RuntimeError("disposable PostgreSQL did not start")

        go_mounts = ["-v", f"{REPO / 'server'}:/src", "-v", "/tmp/nex4406/gomod:/go/pkg/mod",
                     "-v", "/tmp/nex4406/gocache:/root/.cache/go-build", "-w", "/src"]
        run(["docker", "run", "--rm", "--network", "host", *go_mounts, "-e", f"DATABASE_URL={db_url}",
             IMAGE, "go", "run", "./cmd/migrate", "up"], capture=True)

        reviewed = pathlib.Path(os.environ.get("SCREEN_REVIEWED_DIR", "/home/admin/multica-migration/stage11/workbench-screen"))
        previous = pathlib.Path(os.environ.get("SCREEN_PREVIOUS_DIR", "/home/admin/nexai-workbench-preview/app"))
        screen_stage = stage / "workbench-screen"
        screen_stage.mkdir(mode=0o700)
        screen_names = ("server.py", "index.html", "web_auth.py")
        expected_screen = {
            "server.py": "93e0c5dfdb8bfb854a693817118d57b9d610acb28cb4c420affdfcf18457b446",
            "index.html": "be7ea99c29923ce51998e32e2c3777744198cd8db78ab9cecd99bf74b786be23",
            "web_auth.py": "b8279ea251496ad8751a7e53926cebe286b296cbe8e10fe761a77761d431251f",
        }
        def screen_hashes(directory):
            return {name: hashlib.sha256((directory / name).read_bytes()).hexdigest()
                    for name in screen_names}

        if screen_hashes(reviewed) != expected_screen:
            raise RuntimeError("reviewed screen bundle SHA-256 does not match")
        original_screen = screen_hashes(previous)
        if any(original_screen[name] == expected_screen[name] for name in screen_names):
            raise RuntimeError("rehearsal needs the previous version of every screen file")
        for name in screen_names:
            shutil.copyfile(previous / name, app_dir / name)
            shutil.copyfile(reviewed / name, screen_stage / name)
        limit_env = root / "gauge.env"
        limit_env.write_text("NEXAI_LLM_LIMIT_OWNER_ID=rehearsal\nNEXAI_LLM_LIMIT_RELAY_TOKEN=synthetic\n")
        (dropins / "nex3784-google.conf").write_text(
            "[Service]\nExecStart=python server.py --https-origin https://nexai-server-1.tail96baca.ts.net:8443\n")

        accounts = stage / "accounts.tsv"
        accounts.write_text(f"{owner_email}\tOwner\t{workspace}\towner\n{member_email}\tMember\t{workspace}\tmember\n")
        accounts.chmod(0o600)
        owner_home = root / "owner-home"
        owner_home.mkdir(mode=0o700)
        screen_accounts = screen_dir / "accounts.json"
        screen_accounts.write_text(json.dumps({"owner": {
            "salt": "00" * 16, "password_hash": "11" * 32, "home": str(owner_home),
            "profile": "screen-owner", "server_url": f"http://127.0.0.1:{api_port}",
            "workspace_id": workspace, "token": owner_token, "writes": True,
            "google_email": owner_email,
        }}))
        screen_accounts.chmod(0o600)
        google_env = screen_dir / "google.env"
        google_env.write_text(f"NEXAI_GOOGLE_CLIENT_ID=synthetic-client\nNEXAI_GOOGLE_CLIENT_SECRET=synthetic-secret\nNEXAI_GOOGLE_ALLOWED_EMAIL={owner_email}\n")
        google_env.chmod(0o600)
        env_file = compose / ".env"
        env_file.write_text("ALLOWED_EMAILS=legacy@example.test\n")
        env_file.chmod(0o600)

        psql(db_container, database,
            "INSERT INTO workspace (id,name,slug,description,issue_prefix) VALUES "
            f"('{workspace}'::uuid,'Rehearsal','nex4406-{suffix}','synthetic','NCE'); "
            f"INSERT INTO \"user\" (id,name,email) VALUES ('{owner_user}'::uuid,'Owner','{owner_email}'); "
            f"INSERT INTO member (workspace_id,user_id,role) VALUES ('{workspace}'::uuid,'{owner_user}'::uuid,'owner'); "
            f"INSERT INTO personal_access_token (user_id,name,token_hash,token_prefix,expires_at) "
            f"VALUES ('{owner_user}'::uuid,'owner fixture','{hashlib.sha256(owner_token.encode()).hexdigest()}','{owner_token[:12]}',now()+interval '1 year');")

        env = os.environ | {
            "PATH": f"{path_env}:{os.environ['PATH']}", "DIR": str(compose), "BACKUP": str(backup),
            "STAGE": db_container, "STAGE_DB": database, "NEX4406_REHEARSAL": "1",
            "ACCOUNT_INPUT": str(accounts), "ENV_FILE": str(env_file), "SCREEN_ACCOUNTS": str(screen_accounts),
            "SCREEN_ACCOUNTS_CURRENT": str(screen_accounts),
            "SCREEN_ACCOUNTS_INPUT": str(stage / "screen-accounts.json"), "SCREEN_ENV_FILE": str(google_env),
            "ACCOUNT_HOME_ROOT": str(home_root), "SCREEN_SERVER_URL": f"http://127.0.0.1:{api_port}",
            "SCREEN_CONFIG": str(dropins / "zz-nex1957-443.conf"), "SCREEN_SOURCE": str(dropins / "nex3784-google.conf"),
            "SYSTEMD_DROPIN_DIR": str(dropins), "SCREEN_APP_STAGE_DIR": str(screen_stage),
            "SCREEN_APP_DIR": str(app_dir), "SCREEN_LIMIT_ENV": str(limit_env), "SERVE_CMD": str(bin_dir / "tailscale"),
            "SUDO_CMD": str(bin_dir / "sudo"), "FAKE_SERVE_STATE": str(serve),
            "VERIFY_PORT": str(api_port), "SCREEN_VERIFY_URL": f"http://127.0.0.1:{screen_port}/",
        }
        cli = bin_dir / "multica"
        cli.write_text("#!/bin/sh\nexit 0\n")
        cli.chmod(0o700)
        baseline = {
            path: path.read_bytes()
            for path in (env_file, screen_accounts, google_env, serve, *(app_dir / name for name in screen_names))
        }
        for action in ("check", "apply", "apply"):
            run(["bash", CUTOVER / "accounts.sh", action], env=env)

        # Start the real API against the throwaway database.
        run(["docker", "run", "-d", "--name", api_container, "--network", "host", *go_mounts,
             "-e", f"DATABASE_URL={db_url}", "-e", f"PORT={api_port}", "-e", "JWT_SECRET=rehearsal-only",
             IMAGE, "go", "run", "./cmd/server"])
        wait_port(api_port)
        by_email = dict(line.split("\t", 1) for line in psql(db_container, database,
            f"SELECT email || chr(9) || id FROM \"user\" WHERE email IN ('{owner_email}','{member_email}');").splitlines())
        user_ids = [by_email[owner_email], by_email[member_email]]
        upload_root = root / "uploads"
        batches = add_history(REPO, root, db_container, database, workspace, user_ids, upload_root, path_env)
        run(["bash", CUTOVER / "screen.sh", "check"], env=env)
        staged_accounts = stage / "screen-accounts.json"
        valid_staged = staged_accounts.read_bytes()
        broken = json.loads(valid_staged)
        broken["account2"]["token"] = "mul_" + "0" * 40
        staged_accounts.write_text(json.dumps(broken) + "\n")
        staged_accounts.chmod(0o600)
        before_bad_token_routes = serve.read_bytes()
        rejected = run(["bash", CUTOVER / "screen.sh", "apply"], env=env, capture=True, check=False)
        if rejected.returncode == 0 or serve.read_bytes() != before_bad_token_routes:
            raise RuntimeError("invalid staged token did not stop before touching the 443 route")
        staged_accounts.write_bytes(valid_staged)
        staged_accounts.chmod(0o600)
        screen_env = os.environ | {
            "NEXAI_GOOGLE_CLIENT_ID": "synthetic-client",
            "NEXAI_GOOGLE_CLIENT_SECRET": "synthetic-secret",
            "NEXAI_GOOGLE_ALLOWED_EMAIL": f"{owner_email},{member_email}",
            # What the gauge drop-in and its environment file give the real service.
            "NEXAI_LLM_LIMIT_UPSTREAM_URL": "http://127.0.0.1:3000/api/dashboard/llm-limit-status",
            "NEXAI_LLM_LIMIT_RELAY_TOKEN": "synthetic-relay",
            "NEXAI_LLM_LIMIT_OWNER_ID": owner_user,
        }
        server = subprocess.Popen([
            "python3", screen_stage / "server.py", "--auth-config", staged_accounts,
            "--https-origin", "https://aido.nexai.co.kr", "--google-env", "--google-only",
            "--cli-binary", cli, "--port", str(screen_port),
        ], cwd=screen_stage, env=screen_env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        wait_port(screen_port)
        for _ in range(2):
            run(["bash", CUTOVER / "screen.sh", "apply"], env=env)
        if "--https-origin https://aido.nexai.co.kr" not in (dropins / "zz-nex1957-443.conf").read_text():
            raise RuntimeError("screen apply did not install the public AIDO origin")
        if screen_hashes(app_dir) != expected_screen:
            raise RuntimeError("installed screen bundle SHA-256 mismatch")
        dropin_text = (dropins / "zz-nex1957-443.conf").read_text()
        if (f"EnvironmentFile={limit_env}" not in dropin_text or
                "NEXAI_LLM_LIMIT_UPSTREAM_URL=http://127.0.0.1:3000/api/dashboard/llm-limit-status" not in dropin_text):
            raise RuntimeError("screen gauge settings were not applied")
        print("screen apply SHA-256: 3/3")
        wait_port(screen_port)
        root_status, root_location, _, _ = screen_request(screen_port, "/")
        page_status, _, _, _ = screen_request(screen_port, "/nexai/issues")
        if root_status != 302 or root_location != "/nexai/issues" or page_status != 200:
            raise RuntimeError("public Host did not receive the expected issue-board responses")
        tailnet_status, _, _, _ = screen_request(
            screen_port, "/", host="nexai-server-1.tail96baca.ts.net")
        if tailnet_status != 403:
            raise RuntimeError("direct ts.net screen access was not rejected after cutover")
        for _identity in (owner_email, member_email):
            status, location, _, _ = screen_request(screen_port, "/auth/google/start")
            callback = urllib.parse.parse_qs(urllib.parse.urlsplit(location).query).get("redirect_uri", [""])[0]
            if status != 302 or callback != "https://aido.nexai.co.kr/auth/google/callback":
                raise RuntimeError("Google login did not use the public AIDO callback origin")
        routes = json.loads(serve.read_text())["Web"]["https://screen.test:443"]["Handlers"]
        if routes.get("/api/dashboard", {}).get("Proxy") != "http://127.0.0.1:3000/api/dashboard":
            raise RuntimeError("dashboard API route did not remain on the frontend")
        gauge = "/api/dashboard/llm-limit-status"
        if routes.get(gauge, {}).get("Proxy") != f"http://127.0.0.1:8765{gauge}":
            raise RuntimeError("the gauge is not answered by the screen, which alone knows its session")
        gauge_status = screen_request(screen_port, gauge)[0]
        if gauge_status != 401:
            raise RuntimeError(f"the screen's gauge answered {gauge_status} without a login, expected 401")
        run(["docker", "run", "--rm", "--network", "host", *go_mounts, "-e", f"DATABASE_URL={db_url}",
             "-e", f"NEX4406_E2E_EMAILS={owner_email},{member_email}", "-e", f"NEX4406_E2E_WORKSPACE_ID={workspace}",
             IMAGE, "go", "test", "./internal/handler", "-run",
             "TestGoogleLoginAfterAccountsScriptAndHistoryImport|TestGoogleLoginUsesPrecreatedIdentityAndRejectsUnlistedIdentity", "-count=1"])
        run(["python3", IMPORTER, "rollback", "--out", batches, "--upload-root", upload_root],
            env=os.environ | {"PATH": f"{path_env}:{os.environ['PATH']}", "NEX4406_DB_CONTAINER": db_container})
        for _ in range(2):
            run(["bash", CUTOVER / "screen.sh", "rollback"], env=env)
        if screen_hashes(app_dir) != original_screen or (dropins / "zz-nex1957-443.conf").exists():
            raise RuntimeError("screen rollback did not restore the bundle and gauge configuration")
        print("screen rollback SHA-256: 3/3; gauge drop-in restored")
        server.terminate()
        server.wait(timeout=10)
        server = None
        rollback_screen = subprocess.Popen([
            "python3", app_dir / "server.py", "--auth-config", screen_accounts,
            "--https-origin", "https://nexai-server-1.tail96baca.ts.net:8443",
            "--google-env", "--google-only", "--cli-binary", cli, "--port", str(screen_port),
        ], cwd=app_dir, env=os.environ | {
            "NEXAI_GOOGLE_CLIENT_ID": "synthetic-client",
            "NEXAI_GOOGLE_CLIENT_SECRET": "synthetic-secret",
            "NEXAI_GOOGLE_ALLOWED_EMAIL": owner_email,
        }, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        wait_port(screen_port)
        rollback_status, rollback_location, _, _ = screen_request(
            screen_port, "/", host="nexai-server-1.tail96baca.ts.net:8443", origin="")
        if rollback_status != 302 or rollback_location != "/nexai/issues":
            raise RuntimeError("rollback did not restore the original 8443 screen response")
        rollback_screen.terminate()
        rollback_screen.wait(timeout=10)
        rollback_screen = None
        for _ in range(2):
            run(["bash", CUTOVER / "accounts.sh", "rollback"], env=env)
        for path, content in baseline.items():
            if path.read_bytes() != content:
                raise RuntimeError("fixture config or 443 route was not restored exactly")
        if (dropins / "zz-nex1957-443.conf").exists() or staged_accounts.exists():
            raise RuntimeError("cutover generated files remain after rollback")
        psql(db_container, database, f"DELETE FROM workspace WHERE id='{workspace}'::uuid; DELETE FROM \"user\" WHERE id='{owner_user}'::uuid;")
        print("NEX-4406 disposable account→import→screen→two first Google logins and double rollback passed")
    finally:
        if server:
            server.terminate()
            server.wait(timeout=10)
        if "rollback_screen" in locals() and rollback_screen:
            rollback_screen.terminate()
            rollback_screen.wait(timeout=10)
        run(["docker", "rm", "-f", api_container], check=False, capture=True)
        run(["docker", "rm", "-f", db_container], check=False, capture=True)
        shutil.rmtree(root, ignore_errors=True)


if __name__ == "__main__":
    main()
