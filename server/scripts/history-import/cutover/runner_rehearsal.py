#!/usr/bin/env python3
"""NEX-4405: rehearse runner.py end to end with synthetic data on a Linux Docker host.

Real: PostgreSQL, the backend, compose, volumes, cutover.sh, the import tools, file transfer, locks.
Stubbed: launchctl, systemctl, ps/pgrep, multica (keeps its rows per database volume and refuses to
answer while the backend behind it is down) and the ssh hop. accounts.sh is real; screen.sh and
public.sh are stand-ins that follow the same check/apply/rollback contract (rehearse.py and
rehearse_public.py cover the real ones). Everything is named after --prefix.

  runner_rehearsal.py --root <new dir> --selfhost <compose dir> --schema <schema.sql> --secret-tool <binary>
"""
from __future__ import annotations

import argparse
import concurrent.futures
import fcntl
import hashlib
import json
import os
import plistlib
import re
import shutil
import socket
import subprocess
import sys
import time
import uuid
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
PROD = json.loads((HERE / "production.json").read_text())
SRC_WS, TGT_WS = PROD["source"]["workspace"], PROD["target_workspace"]
new = lambda n: str(uuid.uuid5(uuid.NAMESPACE_URL, f"nex4405/{n}"))
CEO, KAREN, QA, TCEO, SECRET = (new(x) for x in ("ceo", "karen", "qa", "tceo", "secret"))
RUNTIMES = {new(f"rs{i}"): new(f"rt{i}") for i in range(2)}
BOTS = list(RUNTIMES)
AGENTS = {new(f"s{i}"): new(f"t{i}") for i in range(3)}
OLD_TOKEN = "mul_" + "a" * 40
KEY = "bmV4NDQwNS1zeW50aGV0aWMtcmVoZWFyc2FsLWtleSE="  # synthetic, made for this file
CIPHER = "a3134e448a269e014fa39647c88d0853169b81384bf44aeb9f1e6a67c247db34a3abd5b0f1"
STUBS = "launchctl systemctl systemd-run sudo multica ps pgrep docker ssh-box".split()
PILOT = PROD["pilot"]["args"]
NOTE = "> [컷오버 전 대기] 기다린다.\n\n"


# -- stubs -----------------------------------------------------------------------------------------
def stub(name: str, args: list) -> int:
    box = Path(os.environ["STUB_BOX"])
    if name == "docker":  # the import tools use one fixed container name; give each scenario its own
        fixed = [re.sub(r"\bnex4149-postgres", box.name + "-stage", a) for a in args]
        os.execv("/usr/bin/docker", ["docker", *fixed])
    if name == "ssh-box":  # the last argument is what sshd would hand to the login shell
        os.environ.update(HOME=str(box / "srv"), STUB_SIDE="srv")
        os.execv("/bin/bash", ["bash", "-c", args[-1]])
    if name == "sudo":
        args = [a for a in args if a != "-n"]
        if args[:1] == ["-u"]:
            args = args[3:]  # drop the rehearsal-only user and -H switches
        if "history_batches.py" in " ".join(args):  # writes into a Docker volume: needs the real root
            os.execv("/usr/bin/sudo", ["sudo", "-n", "env", f"PATH={os.environ['PATH']}", f"STUB_BOX={box}", *args[1:]])
        os.execvp(args[0], args)
    if name == "ps":
        print("1 rehearsal")
        return 0
    with (box / "state.lock").open("w") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        state = json.loads((box / "state.json").read_text())
        code, out = act(box, state, name, args)
        temp = box / "state.tmp"
        temp.write_text(json.dumps(state))
        os.replace(temp, box / "state.json")
    if out:
        print(out)
    return code


def act(box, st, name, args):
    if name == "launchctl":
        verb, label = args[0], Path(args[-1]).name.replace(".plist", "")
        if verb == "print":
            return (0 if label in st["loaded"] else 113), ""
        if verb == "disable":
            st["disabled"] = sorted({*st["disabled"], label})
        if verb == "enable":
            st["disabled"] = [x for x in st["disabled"] if x != label]
        if verb == "bootout":
            if label not in st["loaded"]:
                return 3, ""
            st["loaded"].remove(label)
        if verb == "bootstrap":
            if not Path(args[-1]).is_file() or label in st["disabled"]:
                return 5, ""
            st["loaded"] = sorted({*st["loaded"], label})
        return 0, ""
    if name == "pgrep":
        return (0, "4242 multica " + st["pilot"] if "-af" in args else "4242") if st["pilot"] else (1, "")
    if name == "systemd-run":
        st["pilot"] = " ".join(args[next(i for i, a in enumerate(args) if a.endswith("/multica")) + 1:])
        return 0, ""
    if name == "systemctl":
        verb, units = args[0], [a for a in args[1:] if not a.startswith("-")]
        if verb == "is-active":
            return (0 if units[0] in st["units"] else 3), ""
        if verb == "enable":
            st["units"] = sorted({*st["units"], *units})
        if verb in ("stop", "disable"):
            st["units"] = [u for u in st["units"] if u not in units]
            st["pilot"] = "" if PROD["pilot"]["unit"] in units else st["pilot"]
        return 0, ""
    return multica(box, st, args)


def multica(box, st, args):
    server = os.environ.get("STUB_SIDE") == "srv"
    profile = args[args.index("--profile") + 1] if "--profile" in args else ""
    args = [a for i, a in enumerate(args) if a != "--profile" and (i == 0 or args[i - 1] != "--profile")]
    cfg = json.loads((box / "config.json").read_text())
    if args[:2] == ["daemon", "status"]:
        if not server:
            label = cfg["source"]["daemon"] if profile == cfg["source"]["profile"] else cfg["mac_daemon"]
            if label not in st["loaded"]:
                return 0, json.dumps({"status": "stopped"})
        st["busy"] -= st["busy"] > 0
        return 0, json.dumps({"status": "running", "active_task_count": int(st["busy"] > 0)})
    if server:
        kind, url = "target", os.environ["MULTICA_SERVER_URL"] + "/health"
    else:
        config = json.loads((box / "mac/.multica/profiles" / profile / "config.json").read_text())
        kind = "source" if config["workspace_id"] == SRC_WS else "target"
        url = cfg["source"]["health"] if kind == "source" else f"http://127.0.0.1:{cfg['backend_port']}/health"
    if subprocess.run(["curl", "-fs", "-m", "5", "-o", "/dev/null", url]).returncode:
        print(f"connection refused: {kind}", file=sys.stderr)
        return 1, ""
    if kind == "target":  # rows live in the database, so they follow the volume
        moved = f"MULTICA_PGDATA_VOLUME={cfg['project']}_pgdata_mig\n" in (box / "srv/selfhost" / cfg["compose_env_file"]).read_text()
        if moved and "target-new" not in st["api"]:
            st["api"]["target-new"] = json.loads(json.dumps(st["api"]["target"]))
        kind = "target-new" if moved else "target"
    api, noun, verb = st["api"][kind], args[0], args[1]
    flags = {args[i]: args[i + 1] for i in range(2, len(args) - 1) if args[i].startswith("--")}
    if noun == "issue":
        if verb == "create":
            row = {"id": str(uuid.uuid4()), "agent": flags["--assignee-id"]}
            api["issues"].append(row)
            return 0, json.dumps(row)
        if args[1:3] == ["comment", "list"]:
            return 0, json.dumps([{"author_id": r["agent"]} for r in api["issues"] if r["id"] == args[3] and not st.get("mute")])
        return 0, "{}"
    if noun == "runtime":
        mac, linux = cfg["mac_daemon"] in st["loaded"], bool(st["pilot"])
        return 0, json.dumps([{"id": r, "status": "online" if (mac if i % 2 == 0 else linux) else "offline"}
                              for i, r in enumerate(cfg["runtimes"].values())])
    if verb == "list":
        return 0, json.dumps(api[noun])
    if verb == "create":
        row = {"id": str(uuid.uuid4()), "status": "paused", "triggers": [], "title": flags["--title"], "description": flags["--description"]}
        api[noun].append(row)
        return 0, json.dumps(row)
    row = next(r for r in api[noun] if r["id"] == args[2])
    if verb == "get":
        return 0, json.dumps(row)
    if verb == "trigger-add":
        trigger = {"id": str(uuid.uuid4()), "kind": "schedule", "enabled": True, "cron_expression": flags["--cron"], "timezone": flags["--timezone"]}
        row["triggers"].append(trigger)
        return 0, json.dumps(trigger)
    for key, value in flags.items():
        key = {"agent": "assignee_id", "delivery-chat-session": "delivery_chat_session_id"}.get(key[2:], key[2:].replace("-", "_"))
        if key != "output":
            row[key] = int(value) if key == "max_concurrent_tasks" else value
    return 0, "{}"


HOOKS = {
    "screen": """#!/bin/bash
set -euo pipefail
F="$DIR/../screen"
case $1 in
check) grep -q old "$F";;
apply)  # what the real one needs from accounts.sh: each staged token opens the account it was made for
  python3 - "$DIR/../multica-migration/stage11/screen-accounts.json" "$VERIFY_PORT" "$SCREEN_SERVER_URL" <<'P'
import json, os, subprocess, sys, urllib.request
accounts = json.load(open(sys.argv[1])).values()
assert len(accounts) == 2
for a in accounts:
    assert a["server_url"] == sys.argv[3]
    head = {"Authorization": "Bearer " + a["token"], "X-Workspace-ID": a["workspace_id"]}
    me = json.load(urllib.request.urlopen(urllib.request.Request(f"http://127.0.0.1:{sys.argv[2]}/api/me", headers=head), timeout=5))
    sql = "select id from \\"user\\" where email = '" + a["google_email"] + "'"
    want = subprocess.run(["docker", "exec", os.environ["STAGE"], "psql", "-XqAt", "-U", "postgres", "-d", os.environ["STAGE_DB"], "-c", sql],
                          capture_output=True, text=True, check=True).stdout.strip()
    assert want and me["id"] == want
P
  echo new > "$F";;
rollback) echo old > "$F";;
esac
""",
    "public": """#!/bin/bash
set -euo pipefail
case $1 in check) grep -q old "$HOME/public";; apply) [ ! -e "$HOME/public-broken" ]; echo new > "$HOME/public";; rollback) echo old > "$HOME/public";; esac
"""}

# Stand-ins for NEX-4411, whose own tests cover the real unit and the real checks.
FILES = {
    "nex4411/pilot_unit.sh": """#!/bin/bash
set -euo pipefail
[ "$1" = apply ] || exit 0
[ ! -e "$HOME/pilot-unit-broken" ]
sudo systemd-run --unit=x $(sed -n 's/^ExecStart=//p' "$(dirname "$0")/pilot.service")
""",
    "nex4411/healthwatch.py": """import json, sys
from pathlib import Path
config, state = Path(sys.argv[2]), Path(sys.argv[4])
state.write_text(json.loads(config.read_text())["ssh_host"])
raise SystemExit((config.parents[3] / "watch-broken").exists())
"""}


def stand_ins(cutover: Path) -> None:
    """accounts.sh is not here: it is the real one."""
    for name, text in {**{f"{hook}.sh": text for hook, text in HOOKS.items()}, **FILES}.items():
        (cutover / name).write_text(text)


# -- world -----------------------------------------------------------------------------------------
def sh(script: str, **kw) -> str:
    done = subprocess.run(["bash", "-euo", "pipefail", "-c", script], capture_output=True, text=True, **kw)
    if done.returncode:
        raise RuntimeError(f"{script[:200]}: {done.stderr[-600:]}")
    return done.stdout.strip()


def wait(check: str, tries=120) -> None:
    sh(f"for i in $(seq {tries}); do {check} >/dev/null 2>&1 && exit 0; sleep 0.5; done; exit 1")


def rows_sql() -> tuple:
    """Same tables on both sides; only the source has history worth moving."""
    q = lambda v: "'" + str(v).replace("'", "''") + "'"
    s = [f"INSERT INTO workspace(id,name,slug,issue_counter) VALUES ('{SRC_WS}','source','source',40);"]
    for user, mail in ((CEO, "ceo"), (KAREN, "karen"), (QA, "qa")):
        s += [f"INSERT INTO \"user\"(id,name,email) VALUES ('{user}','{mail}','{mail}@example.com');",
              f"INSERT INTO member(workspace_id,user_id,role) VALUES ('{SRC_WS}','{user}','member');"]
    s += [f"INSERT INTO agent(id,workspace_id,name,runtime_mode) VALUES ('{a}','{SRC_WS}','bot{i}','local');" for i, a in enumerate(AGENTS)]
    bots, files = list(AGENTS), {}
    for i in range(40):
        s.append(f"INSERT INTO issue(id,workspace_id,creator_type,creator_id,assignee_type,assignee_id,title,number,status) VALUES "
                 f"('{new(f'i{i}')}','{SRC_WS}','member','{(CEO, KAREN)[i % 2]}','agent','{bots[i % 3]}','issue {i}',{i + 1},'{('todo', 'done')[i % 2]}');")
        s += [f"INSERT INTO comment(id,workspace_id,issue_id,author_type,author_id,content,type) VALUES "
              f"('{new(f'c{i}.{j}')}','{SRC_WS}','{new(f'i{i}')}','agent','{bots[j]}',{q('본문 ' * 50)},'comment');" for j in range(3)]
    s += [f"INSERT INTO chat_session(id,workspace_id,creator_id,agent_id,title) VALUES ('{new(f'h{i}')}','{SRC_WS}','{(CEO, KAREN)[i]}','{bots[0]}','chat');" for i in range(2)]
    s += [f"INSERT INTO chat_message(id,chat_session_id,role,content) VALUES ('{new(f'm{i}')}','{new(f'h{i % 2}')}','user','hello');" for i in range(6)]
    s.append(f"INSERT INTO chat_secret(secret_ref,workspace_id,chat_session_id,ciphertext) VALUES ('{SECRET}','{SRC_WS}','{new('h0')}',decode('{CIPHER}','hex'));")
    for i in range(12):
        name, data = new(f"a{i}"), os.urandom(5000 + i)
        s.append(f"INSERT INTO attachment(id,workspace_id,issue_id,uploader_type,uploader_id,filename,url,content_type,size_bytes) VALUES "
                 f"('{name}','{SRC_WS}','{new(f'i{i}')}','member','{CEO}','f.bin','/uploads/{name}.bin','application/octet-stream',{len(data)});")
        if i < 11:  # the last one is the approved 404
            files[f"{name}.bin"] = data
    # Settings that changed on the source after the target was set up.
    s += [f"UPDATE agent SET instructions='ask {bots[1]} in {SRC_WS}', custom_args='[]', is_validator=true, avatar_url='/uploads/workspaces/{SRC_WS}/{new('a1')}.bin' WHERE id='{bots[0]}';",
          f"UPDATE workspace SET repos='[{{\"url\": \"https://example.com/a\"}}, {{\"url\": \"https://example.com/b\"}}]' WHERE id='{SRC_WS}';",
          f"UPDATE \"user\" SET language='ko' WHERE id='{CEO}';",
          f"INSERT INTO pinned_item(id,workspace_id,user_id,item_type,item_id,position) VALUES ('{new('pin')}','{SRC_WS}','{CEO}','issue','{new('i0')}',1);"]
    t = [f"INSERT INTO workspace(id,name,slug,issue_counter) VALUES ('{TGT_WS}','target','target',22);",
         f"INSERT INTO \"user\"(id,name,email) VALUES ('{TCEO}','ceo','ceo@example.com');",
         f"INSERT INTO member(workspace_id,user_id,role) VALUES ('{TGT_WS}','{TCEO}','owner');"]
    t += [f"INSERT INTO agent(id,workspace_id,name,runtime_mode) VALUES ('{a}','{TGT_WS}','bot{i}','local');" for i, a in enumerate(AGENTS.values())]
    t += [f"INSERT INTO issue(id,workspace_id,creator_type,creator_id,title,number) VALUES ('{new(f'x{i}')}','{TGT_WS}','member','{TCEO}','existing {i}',{i + 21});" for i in range(2)]
    t.append(f"UPDATE agent SET custom_args='[\"-c\", \"old\"]', instructions='stale' WHERE workspace_id='{TGT_WS}';")
    # Half of the source was imported once before, and people kept writing on the target since.
    mapped = list(AGENTS.values())
    t += [f"INSERT INTO issue(id,workspace_id,creator_type,creator_id,title,number,status) VALUES ('{new(f'i{i}')}','{TGT_WS}','member','{TCEO}','stale {i}',{i + 1},'todo');" for i in range(20)]
    t += [f"INSERT INTO comment(id,workspace_id,issue_id,author_type,author_id,content,type) VALUES ('{new(f'c{i}.{j}')}','{TGT_WS}','{new(f'i{i}')}','agent','{mapped[j]}','stale','comment');" for i in range(20) for j in range(3)]
    t += [f"INSERT INTO chat_session(id,workspace_id,creator_id,agent_id,title) VALUES ('{new('h0')}','{TGT_WS}','{TCEO}','{mapped[0]}','chat');",
          f"INSERT INTO chat_message(id,chat_session_id,role,content) VALUES ('{new('m0')}','{new('h0')}','user','hello');",
          f"INSERT INTO attachment(id,workspace_id,issue_id,uploader_type,uploader_id,filename,url,content_type,size_bytes) VALUES "
          f"('{new('a0')}','{TGT_WS}','{new('i0')}','member','{TCEO}','f.bin','/uploads/history-import-v2/old/{new('a0')}','application/octet-stream',5);",
          f"INSERT INTO comment(id,workspace_id,issue_id,parent_id,author_type,author_id,content,type) VALUES ('{new('own-c')}','{TGT_WS}','{new('i0')}','{new('c0.0')}','member','{TCEO}','written on the target','comment');",
          f"INSERT INTO chat_message(id,chat_session_id,role,content) VALUES ('{new('own-m')}','{new('h0')}','user','written on the target');"]
    return "\n".join(s), "\n".join(t), files


def template(root: Path, prefix: str, schema: Path, sides=("src", "tgt")) -> None:
    """Build both databases once; scenarios copy the volumes."""
    source, target, files = rows_sql()
    (root / "files").mkdir()
    for name, data in files.items():
        (root / "files" / name).write_bytes(data)
    for side, sql in (("src", source), ("tgt", target)):
        if side not in sides:
            continue
        name = f"{prefix}-tpl-{side}"
        sh(f"docker run -d --name {name} --network none -e POSTGRES_PASSWORD=x -e POSTGRES_USER=multica -e POSTGRES_DB=multica "
           f"-v {name}:/var/lib/postgresql/data {PROD['pg_image']}")
        wait(f"docker exec {name} pg_isready -q -h 127.0.0.1 -U multica -d multica")
        sh(f"docker exec -i {name} psql -Xq -v ON_ERROR_STOP=1 -U multica -d multica > /dev/null < {schema}")
        sh(f"docker exec -i {name} psql -Xq -v ON_ERROR_STOP=1 -U multica -d multica", input=sql)
        sh(f"docker stop {name} && docker rm {name}")


def settings(folder: Path) -> str:
    """Settings that only the source backend has. Returns `docker run` options."""
    (folder / "mapping.json").write_text('{"홍길동고객": "고객A"}')
    return (f"-e MULTICA_BOUNDED_CLAUDE_CHAT_AGENT_ID={list(AGENTS)[0]} -e MULTICA_CHAT_WATCHDOG_SESSIONS={new('h0')} "
            f"-e MULTICA_POOL_DISPATCH_INTERVAL=30s -e PII_REDACT_MAPPING=/run/pii/mapping.json -v {folder}/mapping.json:/run/pii/mapping.json:ro")


def clone(source: str, dest: str, labels="") -> None:
    sh(f"docker volume create {labels} {dest} && docker run --rm --network none -v {source}:/a:ro -v {dest}:/b {PROD['pg_image']} cp -a /a/. /b/")


def build(root: Path, prefix: str, name: str, number: int, selfhost: Path, secret_tool: Path) -> tuple:
    box, project = root / name, f"{prefix}-{name}"
    box = root / project  # the directory name doubles as the container prefix in the docker stub
    port = 21000 + number * 10
    home, srv = box / "mac", box / "srv"
    (srv / "selfhost").mkdir(parents=True)
    (srv / "base").mkdir()
    (srv / "screen").write_text("old\n")
    # Inputs of the real accounts.sh, at the places it looks for them on the server.
    people = "".join(f"{who}@example.com\t{who}\t{TGT_WS}\t{role}\n" for who, role in (("ceo", "owner"), ("karen", "member")))
    # As on the real server: the screen, both CLI profiles and a retired job hold tokens from before.
    login = {"owner": {"google_email": "ceo@example.com", "workspace_id": TGT_WS,
                       "token": OLD_TOKEN, "server_url": "http://127.0.0.1:8080"}}
    srv_login = f".multica/profiles/{PROD['srv_profile']}/config.json"
    for path, text in (("multica-migration/stage11/accounts.tsv", people), (".config/nexai-workbench-preview/accounts.json", json.dumps(login)),
                       (srv_login, json.dumps({"server_url": "x", "workspace_id": TGT_WS, "token": OLD_TOKEN}))):
        (srv / path).parent.mkdir(parents=True)
        (srv / path).write_text(text)
        (srv / path).chmod(0o600)
    home.mkdir()
    (home / "public").write_text("old\n")
    # Target: a compose project shaped like production, on cloned volumes named in its environment file.
    # Production names its volumes in the environment file, and not the way Compose would.
    clone(f"{prefix}-tpl-tgt", f"{project}_live_pgdata")
    sh(f"docker volume create {project}_live_uploads; docker run --rm -v {project}_live_uploads:/u {PROD['pg_image']} sh -c 'echo existing > /u/existing.txt; mkdir -p /u/history-import-v2/old; echo old > /u/history-import-v2/old/{new('a0')}'")
    compose_files = PROD.get("compose_files") or ["docker-compose.selfhost.yml"]
    compose = (selfhost / "docker-compose.selfhost.yml").read_text()
    # Small explicit subnets: Docker's default pool has about 30 networks, shared with everything else here.
    compose += f"\nnetworks:\n  default:\n    ipam:\n      config:\n        - subnet: 10.243.{number}.0/28\n"
    (srv / "selfhost/docker-compose.selfhost.yml").write_text(compose)
    for name in compose_files:
        if name != "docker-compose.selfhost.yml":
            source = selfhost / name
            target = srv / "selfhost" / name
            data = source.read_text()
            if name == "docker-compose.sub-bind.yml":
                data = data.replace("100.96.48.73:8100:8080", f"127.0.0.1:{port}:8080")
                data = data.replace("100.96.48.73:3100:3000", f"127.0.0.1:{port + 1}:3000")
            target.write_text(data)
    env = srv / "selfhost/.env"
    signing_key = uuid.uuid4().hex
    env.write_text(f"POSTGRES_PASSWORD=x\nJWT_SECRET={signing_key}\nBACKEND_PORT={port}\nFRONTEND_PORT={port + 1}\nAPP_ENV=production\nALLOW_SIGNUP=false\n"
                   f"ALLOWED_EMAILS=ceo@example.com\nMULTICA_CHAT_SECRET_KEY={KEY}\nAIDO_API_URL=http://127.0.0.1:{port}\n"
                   f"AIDO_ALLOWED_MULTICA_USER_ID={TCEO}\nNEXAI_LLM_LIMIT_RELAY_TOKEN=synthetic-test-relay-token\n"
                   f"MULTICA_PGDATA_VOLUME={project}_live_pgdata\nMULTICA_UPLOADS_VOLUME={project}_live_uploads\n")
    env.chmod(0o600)
    env_sub = srv / "selfhost/.env.sub"
    env_sub.write_text(env.read_text())
    env_sub.chmod(0o600)
    images = {s: sh(f"docker inspect {PROD['project']}-{s}-1 -f '{{{{.Config.Image}}}}'") for s in ("backend", "frontend")}
    (box / "images.yml").write_text("services:\n" + "".join(f"  {s}:\n    image: {i}\n" for s, i in images.items()))
    compose_args = " ".join(f"-f {srv}/selfhost/{name}" for name in compose_files)
    sh(f"docker compose --project-directory {srv}/selfhost -p {project} {compose_args} -f {box}/images.yml up -d")
    token_hash = hashlib.sha256(login["owner"]["token"].encode()).hexdigest()
    test_user = new("target-stale-credentials")
    sh(f"docker exec -i {project}-postgres-1 psql -Xq -v ON_ERROR_STOP=1 -U multica -d multica",
       input=f"""
INSERT INTO "user" (id,name,email) VALUES ('{test_user}', 'Synthetic QA', 'stale@example.invalid');
INSERT INTO member (workspace_id,user_id,role) VALUES ('{TGT_WS}','{test_user}','member');
INSERT INTO personal_access_token (user_id,name,token_hash,token_prefix,created_at)
VALUES ('{TCEO}','Synthetic existing screen token','{token_hash}','mul_aaaaaaaa',now()-interval '1 day'),
       ('{test_user}','Synthetic QA token','{'0' * 64}','mul_00000000',now()-interval '1 day');
""")
    sh(f"docker create --name {project}-stage --network none {PROD['pg_image']} true")  # a leftover, as on the real server
    # Source: the other backend, on its own network.
    clone(f"{prefix}-tpl-src", f"{project}-src-pg")
    sh(f"docker volume create {project}-src-up; docker run --rm -v {project}-src-up:/u -v {root}/files:/f:ro {PROD['pg_image']} cp -r /f/. /u/\n"
       f"docker network create --subnet 10.243.{number}.16/28 {project}-src\n"
       f"docker run -d --name {project}-src-postgres --network {project}-src -e POSTGRES_PASSWORD=x -e POSTGRES_USER=multica -e POSTGRES_DB=multica -v {project}-src-pg:/var/lib/postgresql/data {PROD['pg_image']}")
    wait(f"docker exec {project}-src-postgres pg_isready -q -h 127.0.0.1 -U multica -d multica")
    sh(f"docker run -d --name {project}-src-backend --restart unless-stopped --network {project}-src -p 127.0.0.1:{port + 3}:8080 -e JWT_SECRET={signing_key} -e APP_ENV=production "
       f"-e DATABASE_URL='postgres://multica:x@{project}-src-postgres:5432/multica?sslmode=disable' -v {project}-src-up:/app/data/uploads {settings(box)} {images['backend']}")
    for p in (port, port + 3):
        wait(f"curl -fs http://127.0.0.1:{p}/health")
    # Mac: profiles, scripts with IDs, launch agents, one job reached through a link as on the real Mac.
    jobs = {"stop": ["co.x.recovery", "co.x.deploy"], "pause": ["co.x.controller", "co.x.guard"], "keep": ["co.x.trading"]}
    agents, scripts = home / "Library/LaunchAgents", home / "nexai/scripts"
    agents.mkdir(parents=True)
    (home / "nexai/real").mkdir(parents=True)
    scripts.symlink_to(home / "nexai/real")
    ids = f"OWNER='{list(AGENTS)[0]}'\nRT='{BOTS[0]}'\nWS='{SRC_WS}'\nROOT='/x/workspaces/{SRC_WS}/a'\nCLI='bin/multica'\n"
    (scripts / "controller.py").write_text(ids)
    (scripts / "controller.py").chmod(0o755)
    (srv / "roles.py").write_text(ids)
    for x in [*jobs["stop"], *jobs["pause"], *jobs["keep"], "co.x.source-daemon", "co.x.target-daemon", "co.x.unrelated"]:
        args = ["/bin/true", "--max-concurrent-tasks", "2"] if x == "co.x.target-daemon" else [str(scripts / "controller.py")] if x == "co.x.controller" else ["/bin/true"]
        (agents / f"{x}.plist").write_bytes(plistlib.dumps({"Label": x, "ProgramArguments": args}))
    profiles = ["config.json", "profiles/orig/config.json"]
    for rel, ws in ((profiles[0], SRC_WS), (profiles[1], SRC_WS), ("profiles/target/config.json", TGT_WS)):
        path = home / ".multica" / rel
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(json.dumps({"server_url": ws[:4], "app_url": ws[:4], "workspace_id": ws, "token": OLD_TOKEN if ws == TGT_WS else "synthetic-" + ws[:4]}))
        path.chmod(0o600)
    autop = {new("p-move"): new("q-move"), new("p-new"): "create", new("p-drop"): "drop"}
    trigger = lambda n: [{"id": new("tr" + n), "kind": "schedule", "enabled": True, "cron_expression": "0 9 * * *", "timezone": "Asia/Seoul"}]
    api = {"source": {"issues": [], "agent": [{"id": a, "name": f"bot{i}", "runtime_id": BOTS[i % 2], "model": f"m{i}", "thinking_level": "low",
                                               "max_concurrent_tasks": i + 1, "instructions": "x"} for i, a in enumerate(AGENTS)],
                      "autopilot": [{"id": p, "title": p[:4], "status": "active", "assignee_id": list(AGENTS)[0], "execution_mode": "run_only",
                                     "delivery_chat_session_id": new("h0") if n == "p-move" else None, "triggers": trigger(n),
                                     "description": f"self {p} {p[:8]} trigger {new('tr' + n)} agent {list(AGENTS)[1]}"}
                                    for n, p in (("p-move", new("p-move")), ("p-new", new("p-new")), ("p-drop", new("p-drop")))]},
           "target": {"issues": [], "agent": [{"id": a, "name": f"bot{i}", "runtime_id": "old", "model": "old", "thinking_level": "", "max_concurrent_tasks": 6,
                                               "instructions": (NOTE if i == 0 else "") + "y"} for i, a in enumerate([*AGENTS.values(), new("only-target")])],
                      "autopilot": [{"id": new("q-move"), "title": "m", "status": "paused", "triggers": [], "description": "stale"}]}}
    loaded = sorted(p.stem for p in agents.glob("*.plist"))
    units = sorted(PROD["srv_units"])
    (box / "state.json").write_text(json.dumps({"loaded": loaded, "disabled": [], "units": units, "pilot": PILOT, "busy": 4, "api": api}))
    # Tools, with stand-in hooks.
    tools = box / "code"
    sh(f"cp -Rp {HERE.parent} {tools}; cp {secret_tool} {tools}/verify_chat_secrets; chmod 755 {tools}/verify_chat_secrets")
    stand_ins(tools / "cutover")
    inputs = srv / "inputs"
    inputs.mkdir()
    (inputs / "exceptions.jsonl").write_text(json.dumps({"id": new("a11"), "declared_bytes": 5011}) + "\n")
    (inputs / "mapping-agents.json").write_text(json.dumps({"agents": AGENTS, "archive_agents": []}))
    stubs = box / "stubs"
    stubs.mkdir()
    for x in STUBS:
        (stubs / x).write_text(f'#!/bin/sh\nexport STUB_BOX={box}\nexec {sys.executable} {HERE}/runner_rehearsal.py --stub {x} -- "$@"\n')
        (stubs / x).chmod(0o755)
    cfg = {**PROD, "label": "co.x.cutover", "mac_home": str(home), "mac_python": sys.executable, "host": "server", "ssh": [str(stubs / "ssh-box")],
           "srv_base": str(srv / "base"), "srv_dir": str(srv / "selfhost"), "srv_inputs": str(inputs), "project": project, "backend_port": port, "frontend_port": port + 1,
           "old_backend": f"{project}-src-backend", "verify_port": port + 2, "srv_free_gb": 5, "mac_free_gb": 5, "inputs_sha256": {p.name: hashlib.sha256(p.read_bytes()).hexdigest() for p in inputs.iterdir()},
           "source": {**PROD["source"], "profile": "orig", "daemon": "co.x.source-daemon", "postgres": f"{project}-src-postgres", "backend": f"{project}-src-backend",
                      "uploads": f"{project}-src-up", "health": f"http://127.0.0.1:{port + 3}/health"},
           "mac_daemon": "co.x.target-daemon", "mac_profile": "target", "mac_profiles": profiles, "jobs": jobs, "runner_cgroup": "/nonexistent",
           "runtimes": RUNTIMES, "autopilots": autop, "probe_agents": list(AGENTS.values())[:2],
           "previous_dumps": [], "srv_needs": {str(inputs / "exceptions.jsonl"): hashlib.sha256((inputs / "exceptions.jsonl").read_bytes()).hexdigest()}, "watch": "co.x.watch",
           "rewrite": ["nexai/scripts/controller.py"], "srv_rewrite": [str(srv / "roles.py")], "poll_seconds": 0.05, "settle_seconds": 1,
           "quiet_seconds": 3, "probe_seconds": 5, "drain_seconds": 60, "notify_file": str(box / "notices"), "notify_issue": new("i0"), "not_migrated": ["issue.revision", "comment.revision"]}
    (box / "config.json").write_text(json.dumps(cfg))
    return box, cfg


def tree(root: Path) -> dict:
    return {str(p.relative_to(root)): [oct(p.stat().st_mode), hashlib.sha256(p.read_bytes()).hexdigest()]
            for p in sorted(root.rglob("*")) if p.is_file()}


TABLES = ("workspace", '"user"', "member", "agent", "issue", "comment", "chat_session", "chat_message", "chat_secret", "attachment",
          "personal_access_token")


def database(container: str, name="multica") -> str:
    sql = "\n".join(f"select '{t}', count(*), md5(coalesce(string_agg(t::text, ',' order by t::text), '')) from {t} t;" for t in TABLES)
    return sh(f"docker exec -i {container} psql -XqAt -v ON_ERROR_STOP=1 -U multica -d {name}", input=sql)


def world(box: Path, cfg: dict) -> dict:
    """Everything a rollback has to restore, read from the real things."""
    state, project = json.loads((box / "state.json").read_text()), cfg["project"]
    inspect = lambda c: sh(f"docker inspect {c} -f '{{{{.State.Running}}}} {{{{.HostConfig.RestartPolicy.Name}}}} {{{{range .Mounts}}}}{{{{.Name}}}} {{{{end}}}}'")
    return {"jobs": state["loaded"], "disabled": state["disabled"], "units": state["units"], "pilot": state["pilot"],
            "source_api": state["api"]["source"], "target_api": state["api"]["target"],
            "multica": tree(box / "mac/.multica"), "scripts": tree(box / "mac/nexai/real"), "agents": tree(box / "mac/Library/LaunchAgents"),
            "selfhost": tree(box / "srv/selfhost"), "roles": (box / "srv/roles.py").read_text(), "screen": (box / "srv/screen").read_text(),
            "public": (box / "mac/public").read_text(), "logins": [tree(box / "srv" / x) for x in (".config", ".multica", "multica-migration")],
            "homes": [p.name for p in (box / "srv/.local/share/nexai-workbench-preview/accounts").glob("*")],
            "containers": [inspect(f"{project}-{c}") for c in ("src-postgres", "src-backend", "postgres-1", "backend-1", "frontend-1")],
            "allowed": sh(f"docker exec {project}-backend-1 printenv ALLOWED_EMAILS"),
            "volumes": sh(f"docker volume ls -q | grep '^{project}[_-]' | sort"), "names": sh(f"docker ps -a --format '{{{{.Names}}}}' | grep '^{project}-' | sort"),
            "source_db": database(f"{project}-src-postgres"), "target_db": database(f"{project}-postgres-1"),
            "uploads": sh(f"docker run --rm -v {project}_live_uploads:/u:ro {PROD['pg_image']} sh -c 'cd /u; find . -type f -exec sha256sum {{}} +'")}


# -- scenarios ----------------------------------------------------------------------------------------
def scenario(root: Path, prefix: str, name: str, number: int, selfhost: Path, secret_tool: Path) -> list:
    box, cfg = build(root, prefix, name, number, selfhost, secret_tool)
    env = {**os.environ, "PATH": f"{box}/stubs:{os.environ['PATH']}", "STUB_BOX": str(box), "HOME": str(box / "mac")}
    journal = box / "mac/nexai/state/multica-migration/cutover-r1/journal.jsonl"
    notes, project = [], cfg["project"]
    frontend_port = cfg["frontend_port"]
    bind = box / "srv/selfhost/docker-compose.sub-bind.yml"
    # Initial frontend is already up on loopback. Model the extra publish that
    # would collide when Compose recreates it, and keep that socket occupied.
    text = bind.read_text()
    old = f'127.0.0.1:{frontend_port}:3000'
    if text.count(old) != 1:
        raise RuntimeError("expected one frontend publish in the rehearsal override")
    bind.write_text(text.replace(old, f'127.0.0.2:{frontend_port}:3000'))

    def call(command, tool="runner", **extra):
        (box / "config.json").write_text(json.dumps({**cfg, **extra}))
        with socket.socket() as workbench, (box / "out.log").open("a") as out:
            workbench.bind(("127.0.0.2", frontend_port))
            workbench.listen()
            return subprocess.run([sys.executable, str(box / f"code/cutover/{tool}.py"), command, "--run", "r1", "--config", str(box / "config.json")],
                                  env=env, stdout=out, stderr=out, stdin=subprocess.DEVNULL).returncode

    def state(**change):
        data = json.loads((box / "state.json").read_text())
        (box / "state.json").write_text(json.dumps({**data, **change}))
        return data

    def expect(label, value):
        notes.append(("ok " if value else "FAIL ") + label)

    def log() -> list:
        return [json.loads(x) for x in journal.read_text().splitlines()]

    def restored():
        after = world(box, cfg)
        bad = [k for k in before if before[k] != after[k]]
        expect(f"everything as before {bad or ''}".strip(), not bad)
        expect("reported", "되돌림" in (box / "notices").read_text())

    def moved(public="new"):
        after, api = world(box, cfg), json.loads((box / "state.json").read_text())["api"]["target-new"]
        counts = dict(line.split("|")[:2] for line in after["target_db"].splitlines())
        expect(f"history moved {counts}", (counts["issue"], counts["comment"], counts["chat_message"], counts["attachment"], counts["chat_secret"]) == ("42", "121", "7", "11", "1"))
        own = f"select (select count(*) from comment c join issue i on i.id = c.issue_id where c.id = '{new('own-c')}' and i.title = 'issue 0'), (select count(*) from chat_message where id = '{new('own-m')}'), (select count(*) from issue where title like 'stale%')"
        expect("earlier import replaced, the target's own rows kept", sh(f"docker exec -i {project}-postgres-1 psql -XqAt -U multica -d multica", input=own) == "1|1|0")
        sql = "select count(*) from issue i join \"user\" u on u.id = i.creator_id where u.email in ('ceo@example.com','karen@example.com')"
        here = sh(f"docker exec {project}-backend-1 sh -c 'echo $MULTICA_BOUNDED_CLAUDE_CHAT_AGENT_ID $MULTICA_CHAT_WATCHDOG_SESSIONS; cat $PII_REDACT_MAPPING'")
        expect("chat settings and redaction mapping carried over", here.splitlines()[0] == f"{list(AGENTS.values())[0]} {new('h0')}" and "고객A" in here)
        row = f"""select a.instructions = 'ask {list(AGENTS.values())[1]} in {TGT_WS}' and a.is_validator and a.avatar_url = (select url from attachment where id = '{new('a1')}'),
            (select count(*) from agent where custom_args::text like '%old%'), (select jsonb_array_length(repos) from workspace where id = '{TGT_WS}'),
            (select count(*) from "user" where language = 'ko'), (select count(*) from pinned_item where workspace_id = '{TGT_WS}') from agent a where a.id = '{list(AGENTS.values())[0]}'"""
        expect("bots, workspace and people look as on the source", sh(f"docker exec -i {project}-postgres-1 psql -XqAt -U multica -d multica", input=row) == "t|0|2|1|1")
        expect("both people linked", sh(f"docker exec -i {project}-postgres-1 psql -XqAt -U multica -d multica", input=sql) == "42")
        expect("nobody else let in", after["allowed"] == "ceo@example.com,karen@example.com" and counts["member"] == "2")
        now = json.loads((box / f"srv/.multica/profiles/{PROD['srv_profile']}/config.json").read_text())["token"]
        mac = [json.loads((box / "mac/.multica" / p).read_text())["token"] for p in [*cfg["mac_profiles"], "profiles/target/config.json"]]
        me = lambda token: sh(f"curl -s -o /dev/null -w '%{{http_code}}' -H 'Authorization: Bearer {token}' http://127.0.0.1:{cfg['backend_port']}/api/me")
        expect("old token refused, its successor accepted everywhere", me(OLD_TOKEN) == "401" and me(now) == "200" and set(mac) == {now})
        expect("gate passed before and after opening", [r["code"] for r in log() if r["event"] == "cutover_check"][:2] in ([0, 0], [0]))
        expect("no token in the journal", OLD_TOKEN not in journal.read_text() and now not in journal.read_text())
        expect("source untouched and off", after["source_db"] == before["source_db"] and after["containers"][1].startswith("false no"))
        expect("source stays off after a reboot", {"co.x.source-daemon", "co.x.deploy", "co.x.recovery"} <= set(after["disabled"]) and not {"co.x.source-daemon", "co.x.deploy"} & set(after["jobs"]))
        expect("other jobs on", {"co.x.target-daemon", "co.x.trading", "co.x.controller", "co.x.guard"} <= set(after["jobs"]))
        expect("new server watched", "co.x.watch" in after["jobs"] and (box / "mac/nexai/state/nex4411/healthwatch-state.json").read_text() == "server")
        expect("no guard left", not [x for x in after["jobs"] if "guard-r1" in x])
        expect("server units of the source off", after["units"] == [] and after["pilot"] == PILOT)
        bots = {a["id"]: a for a in api["agent"]}
        expect("bots mirror the source", all(bots[t]["max_concurrent_tasks"] == i + 1 and bots[t]["runtime_id"] == cfg["runtimes"][BOTS[i % 2]] and bots[t]["model"] == f"m{i}"
                                             for i, t in enumerate(AGENTS.values())) and bots[new("only-target")]["max_concurrent_tasks"] == 6)
        expect("waiting note removed", not any("컷오버 전 대기" in a["instructions"] for a in api["agent"]))
        text = (box / "mac/nexai/real/controller.py").read_text()
        expect("IDs rewritten, paths kept", list(AGENTS.values())[0] in text and f"WS='{TGT_WS}'" in text and f"/{SRC_WS}/a" in text and list(AGENTS)[0] not in text)
        expect("profiles moved", all(json.loads((box / "mac/.multica" / p).read_text())["workspace_id"] == TGT_WS for p in cfg["mac_profiles"]))
        expect("slots", b"<string>6</string>" in (box / "mac/Library/LaunchAgents/co.x.target-daemon.plist").read_bytes())
        expect("addresses", after["public"] == public + "\n" and after["screen"] == "new\n")
        return api

    def autopilots(api, on=True):
        rows = {a["id"]: a for a in api["autopilot"]}
        active = [a for a in rows.values() if a["status"] == "active"]
        if not on:
            expect("schedules stay off", not active)
            return
        text = rows[new("q-move")]["description"]
        expect("two schedules on, one trigger each", len(active) == 2 and all(len(a["triggers"]) == 1 for a in active))
        expect("schedule text and chat", not any(x in text for x in (new("p-move"), new("p-move")[:8], new("trp-move"), list(AGENTS)[1])) and rows[new("q-move")]["triggers"][0]["id"] in text
               and rows[new("q-move")]["delivery_chat_session_id"] == new("h0"))

    before = world(box, cfg)
    if name == "success":
        expect("check passes and changes nothing", call("check") == 0 and world(box, cfg) == before)
        expect("exit 0", call("apply") == 0)
        if not any(r["event"] == "done" and r.get("step") == "open" for r in log()):
            return notes
        autopilots(moved())
        expect("permanent pilot unit", any(r["event"] == "pilot_unit" for r in log()))
        expect("rollback refused after opening", call("rollback") == 4)
        expect("second apply refused", call("apply") == 3)
    elif name == "failback":  # people wrote on the new server; go back without losing it
        old, here = f"{project}-src-postgres", f"{project}-postgres-1"
        ask = lambda sql, where=here, db="multica": sh(f"docker exec -i {where} psql -XqAt -v ON_ERROR_STOP=1 -U multica -d {db}", input=sql)
        running = lambda: sh(f"docker inspect {project}-src-backend {project}-backend-1 -f '{{{{.State.Running}}}}'").split()
        expect("refused before the cutover", call("apply", "failback") == 3)
        expect("cut over", call("apply") == 0)
        ask(f"INSERT INTO issue(id,workspace_id,creator_type,creator_id,title,number) VALUES ('{new('late-i')}','{TGT_WS}','member','{TCEO}','late',900);"
            f"INSERT INTO comment(id,workspace_id,issue_id,author_type,author_id,content,type) VALUES ('{new('late-c')}','{TGT_WS}','{new('i1')}','member','{TCEO}','late','comment');"
            f"INSERT INTO chat_message(id,chat_session_id,role,content) VALUES ('{new('late-m')}','{new('h0')}','user','late');"
            f"INSERT INTO attachment(id,workspace_id,issue_id,uploader_type,uploader_id,filename,url,content_type,size_bytes) VALUES "
            f"('{new('late-a')}','{TGT_WS}','{new('late-i')}','member','{TCEO}','f.txt','/uploads/late.txt','text/plain',5);")
        sh(f"docker run --rm -v {project}_uploads_mig:/u {PROD['pg_image']} sh -c 'echo late > /u/late.txt'")
        for step in ("new_stop", "restore", "exchange", "old_start"):
            expect(f"failure at {step}: new server goes on", call("apply", "failback", fail_at=f"failback-{step}") == 1 and running() == ["false", "true"]
                   and json.loads((box / "state.json").read_text())["pilot"] == PILOT and database(old) == before["source_db"])
        want = database(here)
        expect("done", call("apply", "failback") == 0)
        expect("old server on, new one off", running() == ["true", "false"])
        expect("every table and every new row there", database(old) == want and ask(f"select count(*) from issue where id='{new('late-i')}'", old) == "1")
        expect("old database kept", database(old, "before_cutover_r1") == before["source_db"])
        files = lambda volume: set(sh(f"docker run --rm -v {volume}:/u:ro {PROD['pg_image']} sh -c 'cd /u; find . -type f -exec sha256sum {{}} +'").splitlines())
        expect("every upload there", files(f"{project}_uploads_mig") <= files(f"{project}-src-up") and any(x.endswith("./late.txt") for x in files(f"{project}_uploads_mig")))
        config = json.loads((box / "mac/.multica/profiles/target/config.json").read_text())
        code = sh(f"curl -s -o /dev/null -w '%{{http_code}}' -H 'Authorization: Bearer {config['token']}' {cfg['source']['health'].replace('/health', '/api/me')}")
        expect("login still good on the old server", code == "200" and config["server_url"] == SRC_WS[:4] and config["workspace_id"] == TGT_WS)
        after = json.loads((box / "state.json").read_text())
        expect("bots, jobs and address back", after["pilot"] == PILOT and {"co.x.target-daemon", "co.x.controller", "co.x.guard"} <= set(after["loaded"])
               and "co.x.watch" not in after["loaded"] and (box / "mac/public").read_text() == "old\n")
        expect("a second one refused", call("apply", "failback") == 3)
    elif name == "missing-file":
        sh(f"docker run --rm -v {project}-src-up:/u {PROD['pg_image']} rm /u/{new('a3')}.bin")
        expect("refused", call("apply") == 3)
        after = world(box, cfg)
        expect("nothing changed", after == before)
    elif name == "missing-input":  # a file that only a later step reads
        expect("refused", call("apply", srv_needs={str(box / "srv/absent"): "0" * 64}) == 3)
        expect("nothing changed", world(box, cfg) == before)
    elif name == "stale-settings":  # what is copied ahead of time and not by the runner
        def target(sql):
            return sh(f"docker exec -i {project}-postgres-1 psql -XqAt -v ON_ERROR_STOP=1 -U multica -d multica", input=sql)
        bot = list(AGENTS.values())[0]
        target(f"UPDATE agent SET custom_env='{{\"A\": \"changed\"}}' WHERE id='{bot}'")
        expect("refused for a changed environment", call("apply") == 3)
        target(f"UPDATE agent SET custom_env='{{}}' WHERE id='{bot}'")
        expect("nothing changed", world(box, cfg) == before)
        target(f"INSERT INTO skill(workspace_id,name,description,content) VALUES ('{TGT_WS}','s','d','c');"
               f"INSERT INTO agent_skill(agent_id,skill_id) SELECT '{bot}', id FROM skill WHERE name='s'")
        expect("refused for a different skill link", call("apply") == 3)
    elif name == "stale-credentials":
        # The gate must still catch a run whose credential step did not retire anything.
        tool = box / "code/cutover/credentials.py"
        text = tool.read_text()
        for old, skip in (("{RETIRE}\n", ""), ('"JWT_SECRET=" + secrets.token_hex(32) if', "line if")):
            if text.count(old) != 1:
                raise RuntimeError("credentials.py changed; update this scenario")
            text = text.replace(old, skip)
        tool.write_text(text)
        expect("stale credentials prevent opening", call("apply") == 1)
        checks = [line for r in log() if r["event"] == "cutover_check" for line in r["checks"]]
        for reason in ("FAIL test account workspace memberships", "FAIL valid test account access tokens",
                       "FAIL valid access tokens created before cutover", "FAIL old login sessions"):
            expect(reason, any(line.startswith(reason) for line in checks))
        expect("never opened", not any(r["event"] == "opened" for r in log()))
        restored()
    elif name == "never-idle":
        state(busy=10 ** 9)
        expect("exit 1", call("apply", drain_seconds=3) == 1)
        expect("daemons never stopped", not any(r.get("step") == "daemons_off" for r in log()))
        restored()
    elif name == "time-limit":  # long enough to reach the import, too short to finish
        expect("exit 1", call("apply", limit_seconds=12) == 1)
        expect("stopped by the clock", any("time limit" in r.get("error", "") or "timed out" in r.get("error", "") for r in log()))
        restored()
    elif name.startswith("fail-"):
        expect("exit 1", call("apply", fail_at=name[5:]) == 1)
        expect("failed at the chosen step", [r["error"] for r in log() if r["event"] == "failed"] == ["StepError: injected failure"]
               and [r["step"] for r in log() if r["event"] == "begin"][-1] == name[5:])
        restored()
    elif name.startswith("kill-") and name != "kill-open":
        expect("killed", call("apply", fail_at=name[5:] + ":kill") == -9)
        expect("died at the chosen step", log()[-1]["event"] != "result" and [r["step"] for r in log() if r["event"] == "begin"][-1] == name[5:])
        expect("guard undoes it", call("guard") == 1)
        restored()
        expect("guard then leaves", call("guard") == 0)
    elif name in ("open-broken", "written-open-broken"):  # `open` cannot bring the backend up
        tool = box / "code/cutover/cutover.sh"
        extra = f"docker exec {project}-postgres-1 psql -U multica -d multica -c \"update issue set title='late', updated_at=now()+interval '1 day' where number=1\" >/dev/null; " if name.startswith("written") else ""
        tool.write_text(tool.read_text().replace("open_(){\n", "open_(){\n  " + extra + "die broken\n"))
        code = call("apply")
        expect("reached and failed the open step",
               any(r["event"] == "failed" and r.get("step") == "open" for r in log()))
        if extra:
            expect("not undone once someone wrote", code == 4 and not any(r["event"] == "undone" for r in log()))
            expect("reported", "자동으로 되돌리지 않음" in (box / "notices").read_text())
        else:
            expect("closed again and undone", code == 1)
            restored()
    elif name == "kill-open":
        expect("killed", call("apply", fail_at="open:kill") == -9)
        expect("guard finishes the rest", call("guard") == 0)
        autopilots(moved())
    elif name == "public-broken":
        (box / "mac/public-broken").touch()
        expect("exit 4, nothing undone", call("apply") == 4 and not any(r["event"] == "undone" for r in log()))
        autopilots(moved(public="old"))
        expect("reported", "public" in (box / "notices").read_text())
    elif name == "pilot-unit-broken":
        (box / "srv/pilot-unit-broken").touch()
        expect("still completes", call("apply") == 0)
        autopilots(moved())
        expect("reported", "pilot_unit_failed" in (box / "notices").read_text())
    elif name == "watch-broken":
        (box / "mac/watch-broken").touch()
        expect("exit 4, nothing undone", call("apply") == 4 and not any(r["event"] == "undone" for r in log()))
        autopilots(moved())
        expect("reported", "watch" in (box / "notices").read_text())
    elif name == "bots-silent":
        state(mute=True)
        expect("exit 4", call("apply") == 4)
        autopilots(moved(), on=False)
    return notes


def clean(prefix: str) -> None:
    sh(f"docker ps -aq --filter name=^{prefix}- | xargs -r docker rm -fv >/dev/null\n"
       f"docker network ls -q --filter name=^{prefix}- | xargs -r docker network rm >/dev/null\n"
       f"docker volume ls -q | grep '^{prefix}[_-]' | xargs -r docker volume rm >/dev/null || true")


def main() -> int:
    if sys.argv[1:2] == ["--stub"]:
        return stub(sys.argv[2], sys.argv[4:])
    if sys.argv[1:2] == ["--world"]:
        box = Path(sys.argv[2])
        print(json.dumps(world(box, json.loads((box / "config.json").read_text())), sort_keys=True))
        return 0
    if sys.argv[1:2] == ["--clean"]:
        clean(sys.argv[2])
        return 0
    import runner
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--root", type=Path, required=True)
    parser.add_argument("--prefix", default="n4405")
    parser.add_argument("--selfhost", type=Path, required=True)
    parser.add_argument("--schema", type=Path, required=True)
    parser.add_argument("--secret-tool", type=Path, required=True)
    parser.add_argument("--only", nargs="*")
    parser.add_argument("--jobs", type=int, default=5)
    parser.add_argument("--first", type=int, default=0, help="first subnet and port number, to run beside another rehearsal")
    parser.add_argument("--build", action="store_true", help="only build one box and leave it up (for runner_rehearsal_mac.py)")
    args = parser.parse_args()
    root = args.root.resolve()
    root.mkdir(mode=0o700)
    names = ["success", "stale-credentials", "missing-file", "never-idle", "time-limit", "open-broken", "written-open-broken", "kill-open", "public-broken", "bots-silent",
             "missing-input", "stale-settings", "failback", "pilot-unit-broken", "watch-broken",
             *[f"{how}-{s}" for s in runner.Runner.BEFORE for how in ("fail", "kill")]]
    names = [n for n in names if not args.only or n in args.only]
    clean(args.prefix)
    template(root, args.prefix, args.schema)
    if args.build:
        print(build(root, args.prefix, "mac", 60, args.selfhost, args.secret_tool)[0])
        return 0

    def one(item):
        number, name = item
        started = time.monotonic()
        try:
            notes = scenario(root, args.prefix, name, number, args.selfhost, args.secret_tool)
        except Exception as exc:
            notes = [f"FAIL crashed: {type(exc).__name__}: {str(exc)[-500:]}"]
        finally:
            clean(f"{args.prefix}-{name}")
        return name, time.monotonic() - started, notes

    bad = 0
    with concurrent.futures.ThreadPoolExecutor(args.jobs) as pool:
        for name, seconds, notes in pool.map(one, enumerate(names, args.first)):
            failed = [n for n in notes if n.startswith("FAIL")]
            bad += bool(failed)
            print(f"{'FAIL' if failed else 'PASS'} {name} {seconds:.0f}s checks={len(notes)} {failed or ''}", flush=True)
    clean(args.prefix)
    print(f"scenarios={len(names)} failed={bad}")
    return 1 if bad else 0


if __name__ == "__main__":
    raise SystemExit(main())
