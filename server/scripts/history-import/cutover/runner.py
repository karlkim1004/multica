#!/usr/bin/env python3
"""NEX-4405: one-shot, unattended runner for the whole self-host cutover (runs on the Mac).

check     read-only preflight against the live configuration
launch    copy this folder aside and start `apply` (or `check`) as a one-shot launchd job, because
          the cutover stops the daemon that a bot would be running under
apply     run every step in order
rollback  undo a run from its journal; refused once the new server has been opened
guard     started by launchd every minute: finishes a run whose process died

Before `open`, any failure, a dead process or the time limit undoes every step in reverse order.
From `open` on nothing is undone automatically, because that would lose what people wrote since;
the remaining steps still run where they can, and the failure is recorded and reported.

Every undo is safe to repeat and safe on a half-done step. The journal is written before and after
each step. No original volume, backup or container is deleted. See RUNBOOK.md, "통합 실행기".
"""
from __future__ import annotations

import argparse
import datetime
import fcntl
import hashlib
import json
import os
import plistlib
import re
import shlex
import subprocess
import sys
import time
import urllib.parse
import urllib.request
from pathlib import Path

HERE = Path(__file__).resolve().parent
TOOLS = HERE.parent  # history-import: shipped to both machines as one folder
HOOKS = {"accounts": "srv", "screen": "srv", "public": "mac"}
WAIT_NOTE = re.compile(r"\A> \[컷오버 전 대기\][^\n]*\n+")
PRIVATE = ("jobs", "runtimes", "autopilots", "rewrite", "srv_rewrite", "probe_agents", "inputs_sha256")
UUID = r"[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}"


class StepError(RuntimeError):
    pass


def now() -> str:
    return datetime.datetime.now().astimezone().isoformat(timespec="seconds")


def rewrite(text: str, ids: dict, workspace: tuple) -> str:
    """Replace mapped IDs. The workspace ID inside a path names an old folder on disk, so it stays."""
    text = re.sub(UUID, lambda m: ids.get(m.group(0), m.group(0)), text)
    return re.sub(r"(?<!/)" + re.escape(workspace[0]), workspace[1], text)


class Runner:
    def __init__(self, cfg: dict, run: str):
        self.c, self.run = cfg, run
        self.home = Path(cfg["mac_home"])
        self.b = self.home / "nexai/state/multica-migration" / f"cutover-{run}"
        self.sb = f"{cfg['srv_base']}/cutover-{run}"
        self.agents_dir = self.home / "Library/LaunchAgents"
        self.gui = f"gui/{os.getuid()}"
        self.journal = self.b / "journal.jsonl"
        self.deadline = None  # monotonic; set while a step must end before the time limit
        self.port = None      # backend port on the server that target() talks to
        # Task variables would redirect every --profile call to the bot's own server and token.
        self.env = {k: v for k, v in os.environ.items() if not k.startswith("MULTICA_")}
        self.src, self.pg = cfg["source"], cfg["source"]["postgres"]

    # -- plumbing ---------------------------------------------------------------------------
    def log(self, event: str, **data) -> None:
        line = json.dumps({"at": now(), "t": time.time(), "event": event, **data}, ensure_ascii=False)
        with self.journal.open("a", encoding="utf-8") as out:
            out.write(line + "\n")
            out.flush()
            os.fsync(out.fileno())
        print(line, flush=True)

    def rows(self) -> list:
        if not self.journal.exists():
            return []
        found = []
        for line in self.journal.read_text(encoding="utf-8").splitlines():
            try:
                found.append(json.loads(line))
            except ValueError:  # a line cut short by a crash
                continue
        return found

    def _run(self, argv, data=None, check=True, timeout=180, cwd=None, extra_env=None):
        if self.deadline is not None:
            left = self.deadline - time.monotonic()
            if left <= 0:
                raise StepError("time limit reached before the new server was open")
            timeout = min(timeout, left)
        feed = {"input": data.encode() if isinstance(data, str) else data} if data is not None \
            else {"stdin": subprocess.DEVNULL}
        try:
            result = subprocess.run([str(a) for a in argv], capture_output=True, timeout=timeout, cwd=cwd,
                                    env={**self.env, **(extra_env or {})}, **feed)
        except subprocess.TimeoutExpired:
            raise StepError(f"timed out after {timeout:.0f}s: {str(argv[0])}") from None
        if check and result.returncode:
            text = (result.stderr.decode(errors="replace").strip() or result.stdout.decode(errors="replace").strip())
            raise StepError(f"exit {result.returncode}: {text[-500:]}")
        return result.stdout.decode(errors="replace").strip() if check else result

    def mac(self, *argv, **kw):
        return self._run(argv, **kw)

    def ssh(self, command: str) -> list:
        return [*self.c["ssh"], "-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "-o", "ServerAliveInterval=15",
                self.c["host"], command]

    def srv(self, script: str, check=True, timeout=300):
        """Run bash on the server. The lock makes a rollback wait for a command that outlived its ssh."""
        if self.deadline is not None:
            timeout = max(1, min(timeout, self.deadline - time.monotonic()))
        names = {"B": self.sb, "T": self.sb + "/tools", "SRC": self.sb + "/src", "WORK": self.sb + "/work",
                 "PROJECT": self.c["project"], "DIR": self.c["srv_dir"], "RUN": self.run,
                 "COMPOSE_ENV_FILE": self.c.get("compose_env_file", ".env"),
                 "COMPOSE_FILES": "\n".join(self.c.get("compose_files", ["docker-compose.selfhost.yml"])),
                 "EXPECT_FRONTEND_TAG": self.c.get("expect_frontend_tag", ""),
                 "EXPECT_CURRENT_FRONTEND_TAG": self.c.get("expect_current_frontend_tag", ""),
                 "CUTOVER_FRONTEND_IMAGE": self.c.get("cutover_frontend_image", ""),
                 "TARGET_FRONTEND_IMAGE": self.c.get("cutover_frontend_image", ""),
                 "SCREEN_BACKEND_PORT": str(self.c.get("backend_port", 8080)),
                 "SCREEN_FRONTEND_PORT": str(self.c.get("frontend_port", 3000)),
                 "SCREEN_SERVER_URL": f'http://127.0.0.1:{self.c.get("backend_port", 8080)}',
                 "PILOT_UNIT_SHA256": hashlib.sha256((HERE / "nex4411/pilot.service").read_bytes()).hexdigest(),
                 "VERIFY_PORT": str(self.c["verify_port"]), "MIN_FREE_GB": str(self.c["srv_free_gb"]),
                 "EXPECT_TAG": self.c["expect_tag"], "STAGE": "nex4149-postgres", "STAGE_DB": "nex4149_isolated",
                 "INPUTS": self.c["srv_inputs"], "TGT": self.c["target_workspace"], "PYTHONDONTWRITEBYTECODE": "1"}
        head = "set -euo pipefail\numask 077\n" + self.c["srv_prelude"] + "\n" + \
               "".join(f"export {k}={shlex.quote(v)}\n" for k, v in names.items()) + \
               'if [ -d "$B" ]; then exec 9>"$B/lock"; flock -w 600 9; fi\n' \
               '[[ $COMPOSE_ENV_FILE = /* ]] || export COMPOSE_ENV_FILE="$DIR/$COMPOSE_ENV_FILE"\n' \
               'psq(){ docker exec -i "$STAGE" psql -XqAt -v ON_ERROR_STOP=1 -U postgres -d "$STAGE_DB"; }\n' \
               'live(){ docker exec -i "$PROJECT-postgres-1" sh -c \'psql -XqAt -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"\'; }\n'
        return self._run(self.ssh(f"timeout -k 10 {int(timeout) + 5} bash -s"), head + script, check, timeout + 15)

    def tool(self, step: str, timeout=600) -> str:
        return self.srv(f'"$T/cutover/cutover.sh" {step} </dev/null 2>&1\n', timeout=timeout)

    def srcq(self, sql: str) -> str:
        return self.mac("docker", "exec", "-i", self.pg, "sh", "-c",
                        'psql -XqAt -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"', data=sql)

    def save(self, name: str, value, replace=False) -> None:
        """First value wins: a repeated step must not overwrite the original."""
        path = self.b / name
        if replace or not path.exists():
            temp = path.with_name(path.name + ".tmp")
            temp.write_text(json.dumps(value, ensure_ascii=False), encoding="utf-8")
            os.replace(temp, path)

    def saved(self, name: str, default=None):
        path = self.b / name
        return json.loads(path.read_text(encoding="utf-8")) if path.exists() else default

    def put(self, path: Path, text: str) -> None:
        """Replace a live file, keeping its mode and, once, the original."""
        keep = self.b / "files" / path.relative_to(self.home)
        if not keep.exists():
            keep.parent.mkdir(parents=True, exist_ok=True)
            self.mac("cp", "-p", path, keep)
        temp = path.with_name(path.name + ".cutover-tmp")
        self.mac("cp", "-p", path, temp)
        temp.write_text(text, encoding="utf-8")
        os.replace(temp, path)

    # -- the two Multica servers --------------------------------------------------------------
    def source(self, *argv):
        return self.mac("multica", "--profile", self.src["profile"], *argv)

    def target(self, *argv, data=None):
        """The self-hosted API through the server's loopback, also while only the temporary port is up."""
        url = f"http://127.0.0.1:{self.port or self.c['backend_port']}"
        body = "" if data is None else f"<<'CUTOVER_EOF'\n{data}\nCUTOVER_EOF"
        return self.srv(f"env -u MULTICA_TOKEN MULTICA_SERVER_URL={url} multica --profile {self.c['srv_profile']} "
                        f"{shlex.join(str(a) for a in argv)} {body}\n", timeout=60)

    @staticmethod
    def listing(call, kind: str) -> list:
        data = json.loads(call(kind, "list", "--output", "json"))
        return data if isinstance(data, list) else data[kind + "s"]

    def autopilot(self, call, row: str) -> dict:
        data = json.loads(call("autopilot", "get", row, "--output", "json"))
        return {**data.get("autopilot", data), "triggers": data.get("triggers") or []}

    def ids(self) -> dict:
        maps = self.saved("maps.json")
        return {**maps["agents"], **self.c["runtimes"],
                **{k: v for k, v in self.c["autopilots"].items() if re.fullmatch(UUID, v)}}

    @property
    def workspace(self) -> tuple:
        return self.src["workspace"], self.c["target_workspace"]

    # -- launchd ------------------------------------------------------------------------------
    def loaded(self, label: str) -> bool:
        return self.mac("launchctl", "print", f"{self.gui}/{label}", check=False).returncode == 0

    def job_off(self, label: str) -> None:
        """`disable` outlives a reboot; bootout alone would let RunAtLoad jobs come back."""
        self.mac("launchctl", "disable", f"{self.gui}/{label}")
        if self.loaded(label):
            self.mac("launchctl", "bootout", f"{self.gui}/{label}", check=False)
            for _ in range(60):
                if not self.loaded(label):
                    return
                time.sleep(1)
            raise StepError(f"{label} is still loaded")

    def job_on(self, label: str) -> None:
        self.mac("launchctl", "enable", f"{self.gui}/{label}")
        for _ in range(5):  # launchd can answer EIO for a moment after a bootout
            if self.loaded(label):
                return
            self.mac("launchctl", "bootstrap", self.gui, self.agents_dir / f"{label}.plist", check=False)
            time.sleep(0 if self.loaded(label) else 1)
        raise StepError(f"{label} did not load")

    # -- preflight ----------------------------------------------------------------------------
    def preflight(self) -> dict:
        """Read-only. Collects every problem instead of stopping at the first one."""
        problems, info = [], {}

        def probe(name, call):
            try:
                info[name] = call()
            except Exception as exc:
                problems.append(f"{name}: {exc}")

        for name in ("config", "place", "mac_space", "jobs", "census", "source_api", "target_api", "server", "credentials", "settings", "hooks",
                     "autopilot_plan", "files", "secret_tool", "rewrites", "notify_route"):
            probe(name, getattr(self, "check_" + name))
        return {"problems": problems, "info": info}

    def check_config(self):
        """The lists live outside this public repository; see RUNBOOK.md."""
        jobs = [label for group in self.c["jobs"].values() for label in group]
        twice = sorted({x for x in jobs if jobs.count(x) > 1})
        odd = [v for v in self.c["autopilots"].values() if v not in ("create", "drop") and not re.fullmatch(UUID, v)]
        if twice or odd or set(self.c["jobs"]) != {"stop", "pause", "keep"}:
            raise StepError(f"jobs listed twice: {twice}; unknown autopilot decisions: {odd}")

    def check_place(self):
        pid = os.getpid()
        while pid > 1:
            row = self.mac("ps", "-o", "ppid=,command=", "-p", pid).split(None, 1)
            if re.search(r"multica\S* .*daemon start", row[1]):
                raise StepError("started from inside a Multica daemon; use `launch`")
            pid = int(row[0])

    def check_mac_space(self):
        stat = os.statvfs(self.home)
        free = stat.f_bavail * stat.f_frsize / 1e9
        if free < self.c["mac_free_gb"]:
            raise StepError(f"{free:.0f}GB free, need {self.c['mac_free_gb']}")
        return f"{free:.0f}GB"

    def check_jobs(self):
        need = [self.src["daemon"]]
        off = [label for label in need if not self.loaded(label)]
        if off:
            raise StepError(f"not loaded: {off}")
        missing = [x for x in self.c["jobs"]["stop"] + self.c["jobs"]["pause"]
                   if self.loaded(x) and not (self.agents_dir / f"{x}.plist").is_file()]
        if missing:
            raise StepError(f"loaded without a plist to restore from: {missing}")

    def check_census(self):
        """A job that calls Multica but is not in the reviewed lists stops the cutover."""
        known = {x for group in self.c["jobs"].values() for x in group}
        pattern = re.compile(rb"""bin/multica\b|["']multica["']|\bmultica (?:issue|agent|chat|autopilot|daemon|runtime|--profile)"""
                             rb"""|127\.0\.0\.1:(?:8081|18081|5436)\b|aido-candidate-(?:postgres|backend)|\.multica/""")
        unknown, unreadable, stale = [], [], []
        listed = {str((self.home / name).resolve()) for name in self.c["rewrite"]}
        ids = {**json.loads(self.srv('cat "$INPUTS/mapping-agents.json"\n'))["agents"], **self.c["runtimes"]}
        for plist in sorted(self.agents_dir.glob("*.plist")):
            if plist.stem.startswith(self.c["label"]) or plist.stem in self.c["jobs"]["stop"] or not self.loaded(plist.stem):
                continue
            try:
                args = [str(a) for a in plistlib.loads(plist.read_bytes()).get("ProgramArguments", [])]
            except Exception:
                continue
            hit = pattern.search(" ".join(args).encode())
            todo, seen = [Path(p) for a in args for p in re.findall(r"/[\w./@+-]+", a)], set()
            while todo and len(seen) < 60:
                path = todo.pop()
                if path in seen or path.suffix not in (".py", ".sh", ".mjs", ".js", ".zsh"):
                    continue
                seen.add(path)
                try:
                    if not path.is_file():
                        continue
                    text = path.read_bytes()
                except OSError:
                    if plist.stem not in known:
                        unreadable.append(plist.stem)
                    continue
                hit = hit or pattern.search(text)
                source = text.decode(errors="replace")
                if str(path.resolve()) not in listed and rewrite(source, ids, self.workspace) != source:
                    stale.append(f"{plist.stem}: {path}")
                todo += [Path(p.decode()) for p in re.findall(rb"/Users/[\w./@+-]+\.(?:py|sh|mjs|js)", text)]
                todo += [path.parent / f"{n.decode()}.py" for n in re.findall(rb"^\s*(?:import|from) (\w+)", text, re.M)]
            if hit and plist.stem not in known:
                unknown.append(plist.stem)
        if unknown or unreadable or stale:
            raise StepError(f"unlisted Multica users: {unknown}; unreadable: {sorted(set(unreadable))}; "
                            f"old IDs outside the rewrite list: {sorted(set(stale))}")
        return f"{len(known)} jobs classified"

    def check_source_api(self):
        rows = self.listing(self.source, "agent")
        runtimes = {a["runtime_id"] for a in rows} - self.c["runtimes"].keys()
        if runtimes:
            raise StepError(f"no target runtime for {sorted(runtimes)}")
        policy = self.mac("docker", "inspect", "-f", "{{.State.Running}} {{.HostConfig.RestartPolicy.Name}}", self.src["backend"])
        if not policy.startswith("true "):
            raise StepError(f"source backend: {policy}")
        return f"{len(rows)} agents, backend {policy}"

    def check_target_api(self):
        maps = json.loads(self.srv('cat "$INPUTS/mapping-agents.json"\n'))
        have = {a["id"] for a in self.listing(self.target, "agent")}
        lost = sorted(set(maps["agents"].values()) - have)
        late = [a["name"] for a in self.listing(self.source, "agent")
                if a["id"] not in maps["agents"] and a["id"] not in maps["archive_agents"]]
        runtimes = {r["id"]: r["status"] for r in self.listing(self.target, "runtime")}
        missing_runtimes = [r for r in set(self.c["runtimes"].values()) if r not in runtimes]
        sql = ("select id, md5(concat_ws('|', custom_env, mcp_config, runtime_config)) from agent where workspace_id = '{}' order by id;")
        private = [dict(x.split("|") for x in out.splitlines()) for out in
                   (self.srcq(sql.format(self.src["workspace"])), self.srv(f'live <<"E"\n{sql.format(self.c["target_workspace"])}\nE\n'))]
        differ = [a["name"] for a in self.listing(self.source, "agent")
                  if a["id"] in maps["agents"] and private[0].get(a["id"]) != private[1].get(maps["agents"][a["id"]])]
        if differ:
            raise StepError(f"environment or tool settings changed on the source since they were copied: {differ}")
        # Skills are copied ahead of time, not by this runner.
        skills = """select json_build_object(
          'text', (select json_object_agg(name, md5(concat_ws('|', description, replace(content, '{0}', ''),
                    (select string_agg(path || md5(replace(content, '{0}', '')), ',' order by path) from skill_file where skill_id = k.id)))) from skill k where workspace_id = '{0}'),
          'bound', (select json_agg(json_build_array(b.agent_id, k.name)) from agent_skill b join skill k on k.id = b.skill_id where k.workspace_id = '{0}'));"""
        old, new = (json.loads(x) for x in (self.srcq(skills.format(self.src["workspace"])),
                                           self.srv(f'live <<"E"\n{skills.format(self.c["target_workspace"])}\nE\n')))
        stale = [name for name, text in (old["text"] or {}).items() if (new["text"] or {}).get(name) != text]
        bound = {(maps["agents"][a], k) for a, k in old["bound"] or [] if a in maps["agents"]} ^ \
                {(a, k) for a, k in new["bound"] or [] if a in maps["agents"].values()}
        if stale or bound:
            raise StepError(f"skills differ from the source: {stale}, {len(bound)} bot links; copy them first")
        if lost or late or missing_runtimes:
            raise StepError(f"mapped agents missing: {lost}; unmapped source agents: {late}; target runtimes missing: {missing_runtimes}")
        online = sum(runtimes[r] == "online" for r in set(self.c["runtimes"].values()))
        return f"{len(maps['agents'])} agents mapped, {len(set(self.c['runtimes'].values()))} runtimes present ({online} online before cutover)"

    def check_server(self):
        sums = "".join(f"{v}  {k}\n" for k, v in self.c["inputs_sha256"].items())
        units = shlex.join(self.c["srv_units"])
        out = self.srv(
            'sudo -n true; [ "$(stat -c %a "$COMPOSE_ENV_FILE")" = 600 ]\n'
            'if grep -qxF "MULTICA_PGDATA_VOLUME=${PROJECT}_pgdata_mig" "$COMPOSE_ENV_FILE"; then echo "already swapped; use revert" >&2; exit 1; fi\n'
            'while IFS= read -r f; do [ -r "$DIR/$f" ] || { echo "missing compose file $f" >&2; exit 1; }; done <<< "$COMPOSE_FILES"\n'
            f'(cd "$INPUTS" && printf %s {shlex.quote(sums)} | sha256sum -c --quiet)\n'
            'free=$(df -BG --output=avail /var/lib/docker | tail -1 | tr -dc 0-9); [ "$free" -ge "$MIN_FREE_GB" ] || { echo "free ${free}G" >&2; exit 1; }\n'
            'img=$(docker inspect "$PROJECT-backend-1" -f "{{.Config.Image}}"); case "${img##*:}" in "$EXPECT_TAG"*) ;; *) echo "backend is $img" >&2; exit 1;; esac\n'
            'frontend=$(docker inspect "$PROJECT-frontend-1" -f "{{.Config.Image}}"); [ "${frontend##*:}" = "$EXPECT_CURRENT_FRONTEND_TAG" ] || { echo "frontend is $frontend" >&2; exit 1; }\n'
            'docker image inspect "$CUTOVER_FRONTEND_IMAGE" >/dev/null 2>&1 || { echo "cutover frontend image is missing" >&2; exit 1; }\n'
            'aido_api=$(awk -F= \'$1 == "AIDO_API_URL" {sub(/^[^=]*=/, ""); print; exit}\' "$COMPOSE_ENV_FILE"); '
            'aido_api=${aido_api#\\\"}; aido_api=${aido_api%\\\"}; aido_api=${aido_api#\\\'}; aido_api=${aido_api%\\\'}; '
            'case "$aido_api" in http://*|https://*) ;; *) echo "AIDO_API_URL is missing or invalid" >&2; exit 1;; esac; '
            'api_status=$(curl -sS --max-time 5 -o /dev/null --retry 3 --retry-all-errors -w "%{http_code}" "${aido_api%/}/health" 2>/dev/null || true); '
            '[ "$api_status" = 200 ] || { echo "AIDO_API_URL health is unavailable ($api_status)" >&2; exit 1; }; '
            'for k in AIDO_ALLOWED_MULTICA_USER_ID NEXAI_LLM_LIMIT_RELAY_TOKEN; do grep -Eq "^${k}=.+$" "$COMPOSE_ENV_FILE" || { echo "missing $k in $COMPOSE_ENV_FILE" >&2; exit 1; }; done\n'
            'for v in pgdata_mig uploads_mig stage_pg; do if docker volume inspect "${PROJECT}_$v" >/dev/null 2>&1; then echo "volume ${PROJECT}_$v exists" >&2; exit 1; fi; done\n'
            'if [ "$(docker inspect -f "{{.State.Running}}" "$STAGE" 2>/dev/null)" = true ]; then echo "$STAGE is running" >&2; exit 1; fi\n'
            f'if [ -e /etc/systemd/system/{self.c["pilot"]["unit"]}.service ]; then '
            f'echo "$PILOT_UNIT_SHA256  /etc/systemd/system/{self.c["pilot"]["unit"]}.service" | sha256sum -c --quiet || '
            '{ echo "existing pilot unit differs from the reviewed template" >&2; exit 1; }; fi\n'
            f'for u in {units}; do systemctl is-active -q "$u" || {{ echo "$u is not active" >&2; exit 1; }}; done\n'
            f'p=$(pgrep -af -- {shlex.quote("daemon start .*--profile " + self.c["pilot"]["profile"])} || true); '
            'if [ -n "$p" ]; then printf "%s\\n" "$p"; else echo __PILOT_ABSENT__; fi; echo "free=${free}G"\n')
        if self.c["pilot"]["args"] not in out and "__PILOT_ABSENT__" not in out:
            raise StepError("pilot daemon arguments differ from the config")
        unit = (HERE / "nex4411/pilot.service").read_text(encoding="utf-8")
        if f"ExecStart=/usr/local/bin/multica {self.c['pilot']['args']}\n" not in unit:
            raise StepError("nex4411/pilot.service starts the pilot daemon with other arguments")
        for path in self.c["previous_dumps"]:
            self.srv(f"test -r {shlex.quote(path)} || {{ echo 'an earlier dump is missing' >&2; exit 1; }}\n")
        for path, digest in self.c["srv_needs"].items():  # used only halfway through, so look before the start
            self.srv(f'echo {shlex.quote(digest + "  " + path)} | sha256sum -c --quiet\n')
        return out.splitlines()[-1]

    def mac_login(self) -> tuple:
        path = self.home / ".multica/profiles" / self.c["mac_profile"] / "config.json"
        config = json.loads(path.read_text(encoding="utf-8"))
        return path, config, hashlib.sha256(config["token"].encode()).hexdigest()

    SRV_LOGIN = '"$HOME/.multica/profiles/{}/config.json"'

    def check_credentials(self):
        """Every token that stays in use must be one that `credentials` can replace."""
        tool = (HERE / "credentials.py").read_text(encoding="utf-8")
        return self.srv(f'python3 - check --screen "$(dirname "$DIR")/.config/nexai-workbench-preview/accounts.json" '
                        f'--profile {self.SRV_LOGIN.format(self.c["srv_profile"])} --hash {self.mac_login()[2]} '
                        f"<<'CUTOVER_EOF'\n{tool}\nCUTOVER_EOF\n")

    def settings(self) -> tuple:
        """Backend settings that only the source has: chat behaviour and the customer-name mapping."""
        box = json.loads(self.mac("docker", "inspect", self.src["backend"]))[0]
        env = dict(x.split("=", 1) for x in box["Config"]["Env"])
        missing = [k for k in (*self.c["backend_settings"], "PII_REDACT_MAPPING") if not env.get(k)]
        if missing:
            raise StepError(f"the source backend has no {missing}")
        mapping = self.mac("docker", "exec", self.src["backend"], "cat", env["PII_REDACT_MAPPING"])
        if not json.loads(mapping):
            raise StepError("the redaction mapping is empty")
        return {k: env[k] for k in self.c["backend_settings"]}, mapping

    def check_settings(self):
        return f"{len(self.settings()[0])} values and the redaction mapping"

    def check_hooks(self):
        missing = [n for n in HOOKS if not (HERE / f"{n}.sh").is_file()]
        if missing:
            raise StepError(f"not delivered yet: {missing}")
        for name, side in HOOKS.items():
            self.hook(name, "check", probe=True)
        return "PASS"

    def check_autopilot_plan(self):
        plan, soon = self.c["autopilots"], []
        for row in self.listing(self.source, "autopilot"):
            if row["status"] == "active" and row["id"] not in plan:
                soon.append(f"{row['id'][:8]} {row['title'][:40]}")
        if soon:
            raise StepError(f"active autopilots without a decision: {soon}")
        have = {a["id"]: a["status"] for a in self.listing(self.target, "autopilot")}
        bad = [v for v in plan.values() if re.fullmatch(UUID, v) and have.get(v) != "paused"]
        if bad:
            raise StepError(f"target autopilots missing or not paused: {bad}")
        return f"{len(plan)} decided"

    def check_files(self):
        """RUNBOOK step 0: a new missing attachment would stop the import, so find it before the freeze."""
        ledger = self.srv('cat "$INPUTS/exceptions.jsonl"\n')
        work = Path(self.mac("mktemp", "-d"))
        try:
            rows = self.srcq(self.mac(sys.executable, HERE / "make_inputs.py", "sql", "attachments",
                                      "--workspace", self.src["workspace"]))
            for name, text in (("a", rows), ("e", ledger), ("f", self.source_files())):
                (work / name).write_text(text + "\n", encoding="utf-8")
            report = json.loads(self.mac(sys.executable, HERE / "make_inputs.py", "check-files", "--attachments", work / "a",
                                         "--exceptions", work / "e", "--file-list", work / "f"))
        finally:
            self.mac("rm", "-rf", work)
        return {k: v for k, v in report.items() if v}

    def source_files(self) -> str:
        return self.mac("docker", "run", "--rm", "--network", "none", "-v", f"{self.src['uploads']}:/u:ro", self.c["pg_image"],
                        "sh", "-c", 'cd /u && find . -type f -exec stat -c "%s %n" {} + | LC_ALL=C sort', timeout=300)

    def build_secret_tool(self, out: Path) -> None:
        """The server has no Go, so the RUNBOOK's `go run` is replaced by a binary built here."""
        self.mac(self.c["go"], "build", "-o", out, "./scripts/history-import/verify_chat_secrets.go", cwd=TOOLS.parent.parent,
                 extra_env={"GOOS": "linux", "GOARCH": "amd64", "CGO_ENABLED": "0"}, timeout=300)

    def check_secret_tool(self):
        if (TOOLS / "verify_chat_secrets").is_file():
            return "prebuilt"
        raise StepError("no prebuilt verifier; run through `launch`, which builds it")

    def check_rewrites(self):
        ids = {**json.loads(self.srv('cat "$INPUTS/mapping-agents.json"\n'))["agents"], **self.c["runtimes"],
               **{k: v for k, v in self.c["autopilots"].items() if re.fullmatch(UUID, v)}}
        changed, same = {}, []
        for name in self.c["rewrite"]:
            text = (self.home / name).read_text(encoding="utf-8")
            if rewrite(text, ids, self.workspace) == text:
                same.append(name)
            changed[name] = sum(text.count(k) for k in ids)
        if same:
            raise StepError(f"nothing to change in {same}; edited since the list was made?")
        for name in self.c["srv_rewrite"]:
            self.srv(f"test -w {shlex.quote(name)}\n")
        for name in self.c["mac_profiles"]:
            config = json.loads((self.home / ".multica" / name).read_text())
            if config["workspace_id"] != self.src["workspace"]:
                raise StepError(f"{name} does not point at the source workspace")
        return f"{len(changed)} files, {sum(changed.values())} IDs"

    def check_notify_route(self):
        if self.c["notify_file"]:
            return "file"
        token, chat = self.telegram()
        with urllib.request.urlopen(f"https://api.telegram.org/bot{token}/getChat?chat_id={chat}", timeout=20) as reply:
            if json.load(reply)["result"]["type"] != "private":
                raise StepError("the alert chat is not a private chat")
        return "telegram"

    # -- steps before `open` --------------------------------------------------------------------
    def do_ship(self):
        """Tools and most attachments go first, while everyone can still work."""
        self.mac("mkdir", "-p", self.b / "src")
        self.srv(f'mkdir -p {shlex.quote(self.c["srv_base"])}; mkdir -m 700 "$B"; mkdir -p "$T" "$SRC/files" "$WORK" "$B/hooks"\n')
        self.pipe(["tar", "-cf", "-", "--exclude", "__pycache__", "-C", str(TOOLS), "."], f"tar -xf - -C {shlex.quote(self.sb + '/tools')}")
        self.srv('cp "$INPUTS/exceptions.jsonl" "$INPUTS/mapping-agents.json" "$SRC/"\n')
        self.save("maps.json", json.loads(self.srv('cat "$SRC/mapping-agents.json"\n')))
        self.ship_settings()
        self.log("sent", files=self.send_files())

    def ship_settings(self) -> None:
        values, mapping = self.settings()
        values = {k: rewrite(v, self.ids(), self.workspace) for k, v in values.items()}
        values["PII_REDACT_MAPPING"] = inside = "/run/pii_guard/mapping.json"
        folder = f"{self.sb}/work"
        override = {"services": {"backend": {"environment": {k: v.replace("$", "$$") for k, v in values.items()},
                                             "volumes": [f"{folder}/pii-mapping.json:{inside}:ro"]}}}
        for name, text in (("pii-mapping.json", mapping), ("settings.yml", json.dumps(override)),
                           ("settings.env", "\n".join(f"{k}={v}" for k, v in values.items()))):
            self.srv(f"cat > {shlex.quote(folder + '/' + name)} <<'CUTOVER_EOF'\n{text}\nCUTOVER_EOF\n")

    def pipe(self, argv, remote: str, data=None, timeout=3000) -> None:
        if self.deadline is not None:
            timeout = max(1, min(timeout, self.deadline - time.monotonic()))
        sender = subprocess.Popen(argv, stdout=subprocess.PIPE, env=self.env,
                                  stdin=subprocess.PIPE if data is not None else subprocess.DEVNULL)
        receiver = subprocess.Popen(self.ssh(f"umask 077; timeout {int(timeout)} {remote}"), stdin=sender.stdout,
                                    stderr=subprocess.PIPE, env=self.env)
        sender.stdout.close()
        try:
            if data is not None:
                sender.stdin.write(data.encode())
                sender.stdin.close()
            err = receiver.communicate(timeout=timeout)[1]
            codes = (sender.wait(timeout=30), receiver.returncode)
        except subprocess.TimeoutExpired:
            raise StepError("transfer timed out") from None
        finally:
            for process in (sender, receiver):
                if process.poll() is None:
                    process.kill()
        if any(codes):
            raise StepError(f"transfer failed {codes}: {err.decode(errors='replace')[-300:]}")

    def send_files(self) -> int:
        """Send only what the server does not have yet; upload names are UUIDs and never reused."""
        remote = 'cd "$SRC/files" && find . -type f -exec stat -c "%s %n" {} + | LC_ALL=C sort\n'
        want = self.source_files().splitlines()
        missing = sorted(set(want) - set(self.srv(remote).splitlines()))
        if missing:
            names = "\n".join(line.split(" ", 1)[1] for line in missing) + "\n"
            self.pipe(["docker", "run", "--rm", "-i", "--network", "none", "-v", f"{self.src['uploads']}:/u:ro", self.c["pg_image"],
                       "tar", "-C", "/u", "-cf", "-", "-T", "-"], f"tar -xf - -C {shlex.quote(self.sb + '/src/files')}", data=names)
            left = set(want) - set(self.srv(remote).splitlines())
            if left:
                raise StepError(f"{len(left)} attachments differ after the transfer")
        return len(missing)

    def undo_ship(self):
        pass  # copies only; kept for the next attempt's investigation

    def do_jobs_off(self):
        """First, so that nothing revives or alarms on what the next steps stop."""
        labels = [x for x in self.c["jobs"]["stop"] + self.c["jobs"]["pause"] if x != self.src["daemon"]]
        self.save("jobs.json", [x for x in labels if self.loaded(x)])
        for label in self.saved("jobs.json"):
            self.job_off(label)

    def undo_jobs_off(self):
        for label in self.saved("jobs.json", []):
            self.job_on(label)

    def do_pause(self):
        """A zero concurrency limit makes a server hand out nothing; queued work stays queued."""
        rows = self.listing(self.source, "autopilot")
        self.save("autopilots.json", [self.autopilot(self.source, r["id"]) for r in rows if r["id"] in self.c["autopilots"]])
        for name, call in (("source", self.source), ("target", self.target)):
            agents = self.listing(call, "agent")
            self.save(f"{name}-agents.json", agents)
            for agent in agents:
                if agent["max_concurrent_tasks"]:
                    call("agent", "update", agent["id"], "--max-concurrent-tasks", "0", "--output", "json")
            if any(a["max_concurrent_tasks"] for a in self.listing(call, "agent")):
                raise StepError(f"{name}: an agent can still claim work")

    def undo_pause(self):
        for name, call in (("source", self.source), ("target", self.target)):
            before = {a["id"]: a["max_concurrent_tasks"] for a in self.saved(f"{name}-agents.json", [])}
            for agent in self.listing(call, "agent"):
                if agent["max_concurrent_tasks"] == 0 and before.get(agent["id"]):
                    call("agent", "update", agent["id"], "--max-concurrent-tasks", str(before[agent["id"]]), "--output", "json")
            left = [a["id"] for a in self.listing(call, "agent") if a["max_concurrent_tasks"] == 0 and before.get(a["id"])]
            if left:
                raise StepError(f"{name}: limits not restored: {left}")

    def busy(self) -> list:
        found = []
        for label, profile in ((self.src["daemon"], self.src["profile"]), (self.c["mac_daemon"], self.c["mac_profile"])):
            state = json.loads(self.mac("multica", "--profile", profile, "daemon", "status", "--output", "json"))
            if state.get("status") != "running":
                raise StepError(f"{label}: status {state.get('status')}")
            if state["active_task_count"]:
                found.append(f"{label}={state['active_task_count']}")
        for profile in ("", f"--profile {self.c['pilot']['profile']}"):
            state = json.loads(self.srv(f"env -u MULTICA_TOKEN multica {profile} daemon status --output json\n"))
            if state.get("active_task_count"):
                found.append(f"server {profile}={state['active_task_count']}")
        if self.c.get("sub_daemon_user") and self.c.get("sub_daemon_profile"):
            user, profile = self.c["sub_daemon_user"], self.c["sub_daemon_profile"]
            state = json.loads(self.srv(f"sudo -n -u {shlex.quote(user)} -H multica --profile {shlex.quote(profile)} daemon status --output json\n"))
            if state.get("active_task_count"):
                found.append(f"server sub={state['active_task_count']}")
        extra = int(self.srv(f'f={shlex.quote(self.c["runner_cgroup"])}; [ ! -e "$f" ] || wc -l < "$f"\n') or 0)
        if extra > 1:  # an idle nexai-runner is a single node process
            found.append(f"nexai-runner={extra - 1}")
        return found

    def do_drain(self):
        deadline, quiet, last = time.monotonic() + self.c["drain_seconds"], 0, None
        while quiet < 3:  # three idle readings: a claim made just before the pause must show up
            current = self.busy()
            if current != last:
                self.log("drain", busy=current)
            last, quiet = current, 0 if current else quiet + 1
            if time.monotonic() > deadline:
                raise StepError(f"still busy after {self.c['drain_seconds']}s: {current}")
            time.sleep(self.c["poll_seconds"])

    def do_daemons_off(self):
        self.job_off(self.src["daemon"])
        mac_target_loaded = self.loaded(self.c["mac_daemon"])
        self.save("mac-target-daemon-loaded.json", mac_target_loaded)
        if mac_target_loaded:
            self.job_off(self.c["mac_daemon"])
        units = shlex.join(self.c["srv_units"])
        self.srv(f'sudo systemctl disable --now {units}\n'
                 f'for u in {units}; do if systemctl is-active -q "$u"; then echo "$u is still active" >&2; exit 1; fi; done\n')
        self.pilot_off()

    def pilot_off(self):
        p = shlex.quote("daemon start .*--profile " + self.c["pilot"]["profile"])
        self.srv(f'pid=$(pgrep -f -- {p} | head -1 || true)\n'
                 '[ -z "$pid" ] || [ -s "$B/pilot.path" ] || { tr "\\0" "\\n" < "/proc/$pid/environ" 2>/dev/null | sed -n "s/^PATH=//p" > "$B/pilot.path"; } || true\n'
                 f'sudo systemctl stop {self.c["pilot"]["unit"]} 2>/dev/null || true\n'
                 f'for i in $(seq 40); do pgrep -f -- {p} >/dev/null || exit 0; sleep 1; done; exit 1\n')

    def pilot_on(self):
        pilot = self.c["pilot"]
        self.srv(f'if ! pgrep -f -- {shlex.quote("daemon start .*--profile " + pilot["profile"])} >/dev/null; then\n'
                 f'  P=$(cat "$B/pilot.path" 2>/dev/null || true); sudo systemctl reset-failed {pilot["unit"]} 2>/dev/null || true\n'
                 f'  sudo systemd-run --unit={pilot["unit"]} --uid="$(id -un)" --working-directory="$HOME" --setenv=HOME="$HOME" '
                 '--setenv=LANG=en_US.UTF-8 --setenv=PATH="${P:-$PATH}" "$(command -v multica)" ' + pilot["args"] + ' 9>&-\nfi\n')

    def pilot_unit_on(self):
        """NEX-4411: a unit that survives a reboot. If it cannot start, the bots still get the old form."""
        unit, tool = self.c["pilot"]["unit"], '"$T/cutover/nex4411/pilot_unit.sh"'
        try:
            # A failed transient unit would hide the permanent file of the same name.
            self.log("pilot_unit", out=self.srv(f'sudo systemctl reset-failed {unit} 2>/dev/null || true\n'
                                                f'STARTUP_WAIT_SECONDS=30 bash {tool} apply 9>&- </dev/null\n')[-120:])
        except StepError as exc:
            self.log("pilot_unit_failed", error=f"재부팅하면 다시 켜지지 않는 방식으로 켬. {exc}")
            self.srv(f'bash {tool} rollback 9>&- </dev/null\n', check=False)
            self.pilot_on()

    def running(self, profile: str) -> None:
        for _ in range(60):
            try:
                state = json.loads(self.mac("multica", "--profile", profile, "daemon", "status", "--output", "json"))
                if state.get("status") == "running":
                    return
            except (StepError, ValueError):
                pass
            time.sleep(min(2, self.c["poll_seconds"]))
        raise StepError(f"daemon {profile} did not come back")

    def undo_daemons_off(self):
        self.srv(f'sudo systemctl enable --now {shlex.join(self.c["srv_units"])}\n')
        self.pilot_on()
        pairs = [(self.src["daemon"], self.src["profile"])]
        if self.saved("mac-target-daemon-loaded.json", False):
            pairs.append((self.c["mac_daemon"], self.c["mac_profile"]))
        for label, profile in pairs:
            self.job_on(label)
            self.running(profile)

    def do_source_stop(self):
        backend = self.src["backend"]
        left = self.srcq("select count(*) from agent_task_queue where status = 'queued';")
        self.save("restart.json", self.mac("docker", "inspect", "-f", "{{.HostConfig.RestartPolicy.Name}}", backend))
        self.mac("docker", "update", "--restart=no", backend)
        self.mac("docker", "stop", backend)
        time.sleep(self.c["settle_seconds"])
        if self.mac("docker", "inspect", "-f", "{{.State.Running}}", backend) != "false":
            raise StepError("the source backend came back")
        clients = self.srcq("select count(*) from pg_stat_activity where datname=current_database() "
                            "and pid<>pg_backend_pid() and backend_type='client backend';")
        if clients != "0":
            raise StepError(f"{clients} clients still use the source database")
        # The old service is now quiescent. Screen credentials are provisioned
        # later on the isolated target and must not be counted as old tokens.
        self.save("source-stop-at.json", now(), replace=True)
        self.log("source_stopped", queued_tasks_left=int(left))

    def undo_source_stop(self):
        backend = self.src["backend"]
        self.mac("docker", "update", f"--restart={self.saved('restart.json', 'unless-stopped')}", backend)
        self.mac("docker", "start", backend)
        for _ in range(90):
            if self.mac("curl", "-fsS", "-o", "/dev/null", self.src["health"], check=False).returncode == 0:
                return
            time.sleep(1)
        raise StepError("the source backend is not healthy")

    def do_freeze(self):
        held = 'if docker inspect "$STAGE" >/dev/null 2>&1; then docker rename "$STAGE" "$STAGE-hold-$RUN"; touch "$B/held"; fi\n'
        self.srv(held + 'cp -p "$COMPOSE_ENV_FILE" "$B/env.before"; cp -p "$DIR/docker-compose.selfhost.yml" "$B/compose.before.yml"\n')
        self.log("precheck", out=self.tool("precheck")[-200:])
        self.log("server_frozen", out=self.tool("freeze")[-80:])

    def undo_freeze(self):
        """Last server-side undo: put the two files back byte for byte and make sure the service runs."""
        self.srv('if [ -e "$B/env.before" ] && [ -e "$B/compose.before.yml" ]; then\n'
                 '  cp -p "$B/env.before" "$COMPOSE_ENV_FILE"; cp -p "$B/compose.before.yml" "$DIR/docker-compose.selfhost.yml"\nfi\n'
                 'if [ -s "$WORK/images.yml" ]; then "$T/cutover/cutover.sh" abort </dev/null; fi\n'
                 'if [ -e "$B/held" ] && ! docker inspect "$STAGE" >/dev/null 2>&1; then docker rename "$STAGE-hold-$RUN" "$STAGE"; fi\n'
                 f'for i in $(seq 180); do curl -fs -o /dev/null http://127.0.0.1:{self.c["backend_port"]}/health && exit 0; sleep 1; done; exit 1\n')

    def do_backup(self):
        self.log("server_backup", out=self.tool("backup")[-80:])
        dump, tar = shlex.quote(str(self.b / "source.dump")), shlex.quote(str(self.b / "source-uploads.tar"))
        self.mac("bash", "-c", "set -euo pipefail; umask 077\n"
                 f"docker exec {self.pg} sh -c 'pg_dump -Fc -U \"$POSTGRES_USER\" \"$POSTGRES_DB\"' > {dump}\n"
                 f"docker exec -i {self.pg} pg_restore -l < {dump} > /dev/null\n"
                 f"docker run --rm --network none -v {self.src['uploads']}:/u:ro {self.c['pg_image']} tar -C /u -cf - . > {tar}\n"
                 f"cd {shlex.quote(str(self.b))} && shasum -a 256 source.dump source-uploads.tar > SHA256SUMS", timeout=1500)

    def do_stage(self):
        self.log("staged", out=self.tool("stage")[-120:])

    def undo_stage(self):
        """cutover.sh refuses to start while these exist. precheck proved they did not before this run."""
        self.srv('[ -s "$WORK/images.yml" ] || exit 0\n'
                 'docker rm -fv "$STAGE" "$PROJECT-promote" >/dev/null 2>&1 || true\n'
                 'for v in pgdata_mig uploads_mig stage_pg; do\n'
                 '  if docker volume inspect "${PROJECT}_$v" >/dev/null 2>&1; then docker volume rm "${PROJECT}_$v" >/dev/null; fi\ndone\n')

    def hook(self, name: str, verb: str, probe=False):
        limit = self.c["hook_check_seconds" if verb == "check" else "public_seconds" if name == "public" else "hook_seconds"]
        if HOOKS[name] == "mac":
            base = Path(self.mac("mktemp", "-d")) if probe else self.b / "hooks" / name
            base.mkdir(parents=True, exist_ok=True, mode=0o700)
            try:
                return self.mac("bash", HERE / f"{name}.sh", verb, timeout=limit, extra_env={"RUN": self.run, "BACKUP": str(base)})
            finally:
                if probe:
                    self.mac("rm", "-rf", base)
        if probe:  # nothing has been shipped yet: use a throwaway copy
            files = shlex.join(sorted(p.name for p in HERE.iterdir() if p.is_file() and p.suffix in (".sh", ".py", ".json", ".conf", ".sql")))
            folder = self.mac(*self.ssh("umask 077; mktemp -d"))
            try:
                self.pipe(["bash", "-c", f"tar -cf - -C {shlex.quote(str(HERE))} {files}"], f"tar -xf - -C {folder}", timeout=60)
                return self.srv(f'mkdir -m 700 {folder}/backup; BACKUP={folder}/backup bash {folder}/{name}.sh check </dev/null\n', timeout=limit)
            finally:
                self.srv(f'case {folder} in /tmp/*) rm -rf {folder};; esac\n', check=False)
        return self.srv(f'mkdir -p "$B/hooks/{name}"; BACKUP="$B/hooks/{name}" bash "$T/cutover/{name}.sh" {verb} </dev/null\n', timeout=limit)

    def do_accounts(self):
        self.hook("accounts", "apply")

    def undo_accounts(self):
        self.hook("accounts", "rollback")

    def credentials(self, action: str) -> str:
        return self.srv(f'BACKUP="$B/credentials" python3 "$T/cutover/credentials.py" {action}\n')

    SCREEN_LOGINS = '--screen "$(dirname "$DIR")/multica-migration/stage11/screen-accounts.json"'

    def do_credentials(self):
        """New tokens and signing key, only on the isolated copy. The files in daily use change in `mac_config`."""
        self.log("credentials", out=self.credentials(
            f'apply {self.SCREEN_LOGINS} --profile {self.SRV_LOGIN.format(self.c["srv_profile"])} '
            f'--env "$COMPOSE_ENV_FILE" --hash {self.mac_login()[2]}'))

    def undo_credentials(self):
        self.credentials(f"rollback {self.SCREEN_LOGINS}")

    def do_import(self):
        py, ws = sys.executable, self.src["workspace"]
        self.log("sent", files=self.send_files())
        for name, argv in (("dump.jsonl", [py, TOOLS / "history_batches.py", "dump-sql", "--workspace", ws]),
                           ("source-users.jsonl", [py, HERE / "make_inputs.py", "sql", "source-users", "--workspace", ws])):
            sql = self.b / "src" / (name + ".sql")
            sql.write_text(self.mac(*argv) + "\n", encoding="utf-8")
            self.pipe(["bash", "-c", f"docker exec -i {self.pg} sh -c 'psql -XqAt -v ON_ERROR_STOP=1 -U \"$POSTGRES_USER\" -d \"$POSTGRES_DB\"' "
                       f"< {shlex.quote(str(sql))}"], f"sh -c {shlex.quote('cat > ' + shlex.quote(self.sb + '/src/' + name))}")
        people = json.loads(self.srv(
            'cd "$T"; rm -f "$SRC/mapping.json"\n'
            'python3 cutover/make_inputs.py sql target-users --workspace "$TGT" | psq > "$SRC/target-users.jsonl"\n'
            'python3 cutover/make_inputs.py mapping --source-users "$SRC/source-users.jsonl" --target-users "$SRC/target-users.jsonl" '
            '--agents "$SRC/mapping-agents.json" --target-workspace "$TGT" --dump "$SRC/dump.jsonl" --out "$SRC/mapping.json"\n'))
        self.log("people", **people)
        if people["users"] < self.c["min_users"] or people["unlinked_users"] > self.c["max_unlinked"]:
            raise StepError(f"accounts do not match: {people}")
        state = '--state "$B/previous-import.json"'
        earlier = " ".join(f"--previous {shlex.quote(x)}" for x in self.c["previous_dumps"])
        self.log("previous_import", **json.loads(self.srv(
            f'cd "$T"; python3 cutover/previous_import.py clear --dump "$SRC/dump.jsonl" {earlier} {state}\n', timeout=600)))
        built = json.loads(self.srv(
            'cd "$T"; [ ! -e "$SRC/out" ] || mv "$SRC/out" "$SRC/out.$(date +%s)"\n'
            'python3 history_batches.py target-sql --workspace "$TGT" | psq > "$SRC/target.json"\n'
            'python3 history_batches.py build --dump "$SRC/dump.jsonl" --target "$SRC/target.json" --mapping "$SRC/mapping.json" '
            '--exceptions "$SRC/exceptions.jsonl" --files-root "$SRC/files" --out "$SRC/out" --run "$(cat /proc/sys/kernel/random/uuid)" '
            '| tee "$SRC/build.json"\n', timeout=900))
        self.log("built", **built)
        self.judge_build(built, int(self.srv('grep -c . "$SRC/exceptions.jsonl" || true\n')))
        self.srv('cd "$T"; UP=$(docker volume inspect "${PROJECT}_uploads_mig" -f "{{.Mountpoint}}")\n'
                 'sudo env PYTHONDONTWRITEBYTECODE=1 python3 history_batches.py apply --out "$SRC/out" --upload-root "$UP" --files-root "$SRC/files"\n',
                 timeout=1800)
        self.log("verified", **json.loads(self.srv('cd "$T"; python3 history_batches.py verify --out "$SRC/out"\n', timeout=600)))
        self.log("previous_import_checked", **json.loads(self.srv(f'cd "$T"; python3 cutover/previous_import.py check {state}\n', timeout=600)))
        self.mirror()
        secrets = self.srv(  # ciphertext in, a count out; the key stays in this subshell
            "echo \"SELECT encode(ciphertext, 'hex') FROM chat_secret ORDER BY secret_ref\" | psq > \"$SRC/secrets.hex\"\n"
            'rows=$(grep -c . "$SRC/secrets.hex" || true)\n'
            'got=$( MULTICA_CHAT_SECRET_KEY=$(sed -n "s/^MULTICA_CHAT_SECRET_KEY=//p" "$COMPOSE_ENV_FILE" | tail -1 | sed "s/^[\\"\']//;s/[\\"\']$//"); '
            'export MULTICA_CHAT_SECRET_KEY; "$T/verify_chat_secrets" < "$SRC/secrets.hex" ); rm -f "$SRC/secrets.hex"\n'
            '[ "$got" = "decrypted=$rows" ]; echo "$got"\n')
        if int(secrets.split("=")[1]) < built["planned"].get("chat_secret", 0):
            raise StepError(f"{secrets}, planned {built['planned']['chat_secret']}")

    PICTURE = r"""(select a.url from attachment a where a.id::text = substring({0} from '([0-9a-f-]{{36}})[.][A-Za-z0-9]+$'))"""

    def mirror(self) -> None:
        """What bots, the workspace and both people look like now. The import moves only what was written, and
        the target's own copy is as old as its setup. Secrets are compared in the preflight, not copied."""
        ws, target = self.workspace
        source = self.srcq(f"""select json_build_object(
          'agent', (select json_agg(json_build_object('id',id,'name',name,'instructions',instructions,'description',description,'custom_args',custom_args,
                    'is_validator',is_validator,'visibility',visibility,'avatar_url',avatar_url)) from agent where workspace_id='{ws}'),
          'workspace', (select json_agg(json_build_object('id',id,'description',description,'settings',settings,'context',context,'repos',repos,'avatar_url',avatar_url))
                        from workspace where id='{ws}'),
          'person', (select json_agg(json_build_object('id',u.id,'name',u.name,'language',u.language,'timezone',u.timezone,
                     'profile_description',u.profile_description,'avatar_url',u.avatar_url)) from "user" u join member m on m.user_id=u.id where m.workspace_id='{ws}'),
          'pin', (select json_agg(to_jsonb(p)) from pinned_item p where workspace_id='{ws}'));""")
        users = json.loads(self.srv('python3 -c \'import json,sys; print(json.dumps(json.load(open(sys.argv[1]))["users"]))\' "$SRC/mapping.json"\n'))
        text = json.dumps(json.loads(rewrite(source, {**self.ids(), **users}, self.workspace)), ensure_ascii=False)
        if "$mirror$" in text or "CUTOVER_EOF" in text:
            raise StepError("unexpected text in the bot settings")
        new = list(self.saved("maps.json")["agents"].values())
        picture = lambda old: f"coalesce({self.PICTURE.format('x.avatar_url')}, case when x.avatar_url ~ '^https?://' then x.avatar_url end, {old})"
        sql = f"""BEGIN;
CREATE TEMP TABLE mirror ON COMMIT DROP AS SELECT $mirror${text}$mirror$::jsonb AS j;
CREATE TEMP TABLE bot ON COMMIT DROP AS SELECT x.* FROM mirror, jsonb_to_recordset(j->'agent') AS x(id uuid, name text, instructions text, description text,
  custom_args jsonb, is_validator boolean, visibility text, avatar_url text) WHERE x.id = ANY('{{{",".join(new)}}}'::uuid[]);
UPDATE agent a SET name = x.name, instructions = x.instructions, description = x.description, custom_args = x.custom_args, is_validator = x.is_validator,
  visibility = x.visibility, avatar_url = {picture('a.avatar_url')} FROM bot x WHERE a.id = x.id;
UPDATE workspace a SET description = x.description, settings = x.settings, context = x.context, repos = x.repos, avatar_url = {picture('a.avatar_url')}
  FROM mirror, jsonb_to_recordset(j->'workspace') AS x(id uuid, description text, settings jsonb, context text, repos jsonb, avatar_url text) WHERE a.id = '{target}';
CREATE TEMP TABLE person ON COMMIT DROP AS SELECT x.* FROM mirror, jsonb_to_recordset(j->'person') AS x(id uuid, name text, language text, timezone text,
  profile_description text, avatar_url text) JOIN member m ON m.user_id = x.id AND m.workspace_id = '{target}';
UPDATE "user" a SET name = x.name, language = x.language, timezone = x.timezone, profile_description = x.profile_description, avatar_url = {picture('a.avatar_url')}
  FROM person x WHERE a.id = x.id;
INSERT INTO pinned_item (id, workspace_id, user_id, item_type, item_id, position, created_at)
  SELECT x.id, '{target}', x.user_id, x.item_type, x.item_id, x.position, x.created_at FROM mirror, jsonb_to_recordset(nullif(j->'pin', 'null')) AS
  x(id uuid, user_id uuid, item_type text, item_id uuid, position double precision, created_at timestamptz) JOIN person p ON p.id = x.user_id ON CONFLICT DO NOTHING;
SELECT json_build_object('bots', (SELECT count(*) FROM agent a JOIN bot x USING (id) WHERE (a.instructions, a.custom_args, a.is_validator) IS NOT DISTINCT FROM (x.instructions, x.custom_args, x.is_validator)),
  'people', (SELECT count(*) FROM person), 'repos', (SELECT jsonb_array_length(repos) FROM workspace WHERE id = '{target}'),
  'pictures_not_found', (SELECT count(*) FROM (SELECT avatar_url FROM bot UNION ALL SELECT avatar_url FROM person) x WHERE avatar_url LIKE '%/uploads/%' AND {self.PICTURE.format('avatar_url')} IS NULL));
COMMIT;"""
        done = json.loads(self.srv(f"psq <<'CUTOVER_EOF'\n{sql}\nCUTOVER_EOF\n"))
        self.log("mirrored", **done)
        if done["bots"] != len(new) or done["people"] < self.c["min_users"]:
            raise StepError(f"settings not mirrored: {done}, expected {len(new)} bots")

    def judge_build(self, built: dict, ledger: int) -> None:
        wrong = []
        if built["attachment_404_exceptions"] != ledger:
            wrong.append(f"404 exceptions {built['attachment_404_exceptions']} != {ledger}")
        if built["identity_exceptions"].get("attachment", 0) > self.c["max_attachment_exceptions"]:
            wrong.append(f"attachment identity exceptions {built['identity_exceptions']['attachment']}")
        for table, kept in built["planned"].items():
            lost = built["identity_exceptions"].get(table, 0) + (ledger if table == "attachment" else 0)
            if built["source"][table] != kept + lost:
                wrong.append(f"{table}: {built['source'][table]} != {kept} + {lost}")
        columns = {f"{t}.{c}" for t, row in built["not_migrated_columns"].items() for c in row}
        if columns - set(self.c["not_migrated"]):
            wrong.append(f"columns that would be lost: {sorted(columns - set(self.c['not_migrated']))}")
        if built["attachment_other_workspaces"] > self.c["max_other_attachments"]:
            wrong.append(f"attachments of other workspaces: {built['attachment_other_workspaces']}")
        if wrong:
            raise StepError("; ".join(wrong))

    def do_promote(self):
        self.log("promoted", out=self.tool("promote", 900)[-80:])

    COUNTS = ("select (select count(*) from issue),(select count(*) from comment),(select count(*) from chat_message),"
              "(select count(*) from attachment),(select count(*) from agent_task_queue);")

    def do_swap(self):
        self.log("swapped", out=self.tool("swap")[-100:])
        before = self.srv(f'echo {shlex.quote(self.COUNTS)} | live\n')
        time.sleep(self.c["quiet_seconds"])
        after = self.srv(f'echo {shlex.quote(self.COUNTS)} | live\n')
        self.log("counts", issue_comment_message_attachment_task=after)
        if before != after:
            raise StepError(f"the new server created rows by itself: {before} -> {after}")

    def undo_swap(self):
        """`revert` compares the old database and uploads with the copy taken before; only after a swap."""
        self.srv('if grep -qxF "MULTICA_PGDATA_VOLUME=${PROJECT}_pgdata_mig" "$COMPOSE_ENV_FILE"; then "$T/cutover/cutover.sh" revert </dev/null; fi\n', timeout=900)

    # Bot updates live in the migrated DB. undo_swap restores the untouched original DB.
    def do_bots(self):
        """Mirror the source: same runtime, model, effort and limit. Daemons are off, so nothing runs yet."""
        self.port = self.c["verify_port"]
        target_agents = self.listing(self.target, "agent")
        maps, have = self.saved("maps.json")["agents"], {a["id"]: a for a in target_agents}
        limits = {a["id"]: a["max_concurrent_tasks"] for a in self.saved("target-agents.json")}
        for old in self.saved("source-agents.json"):
            new = have.get(maps.get(old["id"]))
            if not new:
                continue
            limits.pop(new["id"], None)
            args = ["--runtime-id", self.c["runtimes"][old["runtime_id"]], "--model", old.get("model") or "",
                    "--thinking-level", old.get("thinking_level") or "", "--max-concurrent-tasks", str(old["max_concurrent_tasks"])]
            if WAIT_NOTE.match(new.get("instructions") or ""):
                args += ["--instructions", WAIT_NOTE.sub("", new["instructions"])]
            self.target("agent", "update", new["id"], *args, "--output", "json")
        for agent, limit in limits.items():  # exists only on the new server
            if limit and agent in have:
                self.target("agent", "update", agent, "--max-concurrent-tasks", str(limit), "--output", "json")
        wrong = []
        after = {a["id"]: a for a in self.listing(self.target, "agent")}
        for old in self.saved("source-agents.json"):
            new = after.get(maps.get(old["id"]))
            if new and (new["runtime_id"] != self.c["runtimes"][old["runtime_id"]] or WAIT_NOTE.match(new.get("instructions") or "")
                        or new["max_concurrent_tasks"] != old["max_concurrent_tasks"]):
                wrong.append(new["name"])
        if wrong:
            raise StepError(f"agents not moved: {wrong}")

    def do_mac_config(self):
        """Everything on this Mac that names the old server: CLI profiles, IDs in scripts, daemon slots."""
        path, new, old = self.mac_login()
        new["token"] = self.credentials(f"show --hash {old}")  # never logged
        self.put(path, json.dumps(new, indent=2))
        self.srv(f'f={self.SRV_LOGIN.format(self.c["srv_profile"])}; k="$B/files$f"; mkdir -p "$(dirname "$k")"; [ -e "$k" ] || cp -p "$f" "$k"\n'
                 "python3 - \"$f\" \"$B/credentials/successors.json\" <<'E'\nimport hashlib, json, os, sys\npath = sys.argv[1]\n"
                 "config = json.load(open(path, encoding='utf-8'))\n"
                 "config['token'] = json.load(open(sys.argv[2]))[hashlib.sha256(config['token'].encode()).hexdigest()]\n"
                 "temp = path + '.cutover-tmp'\njson.dump(config, open(temp, 'w', encoding='utf-8'), indent=2)\n"
                 "os.chmod(temp, os.stat(path).st_mode & 0o7777)\nos.replace(temp, path)\nE\n"
                 'rm -f "$B/credentials/successors.json"\n')
        for name in self.c["mac_profiles"]:
            path = self.home / ".multica" / name
            config = {**json.loads(path.read_text()), **{k: new[k] for k in ("server_url", "app_url", "workspace_id", "token")}}
            self.put(path, json.dumps(config, indent=2))
        ids = self.ids()
        for name in self.c["rewrite"]:
            path = self.home / name
            self.put(path, rewrite(path.read_text(encoding="utf-8"), ids, self.workspace))
        plist = self.agents_dir / f"{self.c['mac_daemon']}.plist"
        data = plistlib.loads(plist.read_bytes())
        args = data["ProgramArguments"]
        args[args.index("--max-concurrent-tasks") + 1] = str(self.c["mac_slots"])
        self.put(plist, plistlib.dumps(data).decode())
        table = json.dumps(ids)
        for name in self.c["srv_rewrite"]:
            self.srv(f'f={shlex.quote(name)}; k="$B/files$f"; mkdir -p "$(dirname "$k")"; [ -e "$k" ] || cp -p "$f" "$k"\n'
                     f"python3 - \"$f\" <<'E'\nimport json, os, re, sys\nids = json.loads({table!r})\npath = sys.argv[1]\n"
                     f"text = re.sub({UUID!r}, lambda m: ids.get(m.group(0), m.group(0)), open(path, encoding='utf-8').read())\n"
                     "temp = path + '.cutover-tmp'\nopen(temp, 'w', encoding='utf-8').write(text)\n"
                     "os.chmod(temp, os.stat(path).st_mode & 0o7777)\nos.replace(temp, path)\nE\n")

    def undo_mac_config(self):
        keep = self.b / "files"
        for path in sorted(p for p in keep.rglob("*") if p.is_file()) if keep.exists() else []:
            live = self.home / path.relative_to(keep)
            temp = live.with_name(live.name + ".cutover-tmp")
            self.mac("cp", "-p", path, temp)
            os.replace(temp, live)
        self.srv('[ ! -d "$B/files" ] || (cd "$B/files" && find . -type f | while read -r f; do cp -p "$f" "/$f"; done)\n')

    def do_screen(self):
        self.hook("screen", "apply")

    def undo_screen(self):
        self.hook("screen", "rollback")

    SIGNATURE = ("select " + ",".join(f"(select count(*)||' '||coalesce(max({c})::text,'') from {t})" for t, c in
                 (("issue", "updated_at"), ("comment", "updated_at"), ("chat_message", "created_at"), ("attachment", "created_at"))) + ";")

    def do_gate(self):
        """Last look before the point of no return."""
        problems = []
        if self.mac("docker", "inspect", "-f", "{{.State.Running}}", self.src["backend"]) != "false":
            problems.append("the source backend is running")
        problems += [f"{x} is loaded" for x in [self.src["daemon"], self.c["mac_daemon"], *self.saved("jobs.json", [])] if self.loaded(x)]
        self.srv(f'curl -fsS -o /dev/null http://127.0.0.1:{self.c["verify_port"]}/health\n'
                 f'for u in {shlex.join(self.c["srv_units"])}; do if systemctl is-active -q "$u"; then echo "$u is active" >&2; exit 1; fi; done\n')
        if any(a["status"] != "paused" for a in self.listing(self.target, "autopilot")):
            problems.append("a schedule on the new server is already on")
        if problems:
            raise StepError("; ".join(problems))
        self.run_cutover_check(self.c["verify_port"], self.saved("source-stop-at.json"))
        self.save("signature.json", self.srv(f'echo {shlex.quote(self.SIGNATURE)} | live\n'), replace=True)

    # -- open and after ---------------------------------------------------------------------------
    def do_open(self):
        self.save("open-at.json", now(), replace=True)
        self.log("opened")  # before the command: a crash inside it must count as open
        self.log("open", out=self.tool("open")[-120:])
        self.port = None

    def reclose(self) -> bool:
        """`open` itself failed. If nobody wrote anything, the server was never really open."""
        try:
            self.srv('docker stop "$PROJECT-frontend-1" "$PROJECT-backend-1" >/dev/null\n')
            if self.srv(f'echo {shlex.quote(self.SIGNATURE)} | live\n') == self.saved("signature.json"):
                self.log("reclosed")
                return True
        except StepError as exc:
            self.log("reclose_failed", error=str(exc))
        return False

    def do_daemons_on(self):
        self.job_on(self.c["mac_daemon"])
        self.running(self.c["mac_profile"])
        self.pilot_unit_on()
        want, down = set(self.c["runtimes"].values()), []
        for _ in range(60):
            status = {r["id"]: r["status"] for r in self.listing(self.target, "runtime")}
            down = sorted(r for r in want if status.get(r) != "online")
            if not down:
                return
            time.sleep(min(3, self.c["poll_seconds"]))
        raise StepError(f"runtimes not online: {down}")

    def do_public(self):
        self.hook("public", "apply")

    def do_verify(self):
        """One harmless task per machine, on the new server."""
        self.run_cutover_check(self.c["backend_port"], self.saved("source-stop-at.json"))
        issues = self.saved("probes.json") or {}
        for agent in self.c["probe_agents"]:
            if agent not in issues:
                row = json.loads(self.target("issue", "create", "--title", "전환 확인 (자동, 읽기만)", "--description",
                                             "전환 실행기가 만든 확인 작업입니다. 파일과 설정을 바꾸지 말고, 이 이슈에 'OK' 한 단어만 댓글로 남기고 끝내세요.",
                                             "--assignee-id", agent, "--status", "todo", "--output", "json"))
                issues[agent] = row["id"]
                self.save("probes.json", issues, replace=True)
        deadline, left = time.monotonic() + self.c["probe_seconds"], dict(issues)
        while left:
            for agent, issue in list(left.items()):
                data = json.loads(self.target("issue", "comment", "list", issue, "--output", "json"))
                if any(c["author_id"] == agent for c in data):
                    self.target("issue", "status", issue, "done")
                    del left[agent]
            if left and time.monotonic() > deadline:
                raise StepError(f"no answer from {sorted(left)}")
            time.sleep(self.c["poll_seconds"] if left else 0)

    def run_cutover_check(self, port: int, cut: str) -> None:
        old = self.c.get("old_backend", "multica-backend-1")
        result = self.srv(f'sh "$T/cutover/cutover_check.sh" "$PROJECT-postgres-1" '
                          f'"http://127.0.0.1:{int(port)}" {shlex.quote(str(cut))} '
                          f'{shlex.quote(old)} "$PROJECT-backend-1"\n', check=False, timeout=60)
        checks = result.stdout.decode(errors="replace").splitlines()
        self.log("cutover_check", port=port, checks=checks, code=result.returncode)
        if result.returncode:
            raise StepError("cutover credential and signup checks failed")

    def do_jobs_on(self):
        failed = []
        for label in self.saved("jobs.json", []):
            if label in self.c["jobs"]["pause"]:
                try:
                    self.job_on(label)
                except StepError as exc:
                    failed.append(str(exc))
        if failed:
            raise StepError("; ".join(failed))

    def do_watch(self):
        """NEX-4411: the Mac looks at the new server every minute. The old watchdogs stay off."""
        label, source = self.c["watch"], HERE / "nex4411"
        plist = plistlib.loads((source / "healthwatch.plist").read_text().replace("/Users/REPLACE_ME", str(self.home)).encode())
        plist["Label"] = label
        _, script, _, config, _, state = plist["ProgramArguments"]
        settings = json.loads((source / "healthwatch.sample.json").read_text().replace("/Users/REPLACE_ME", str(self.home)))
        settings["ssh_host"] = self.c["host"]
        if self.c["notify_file"]:  # rehearsal only
            settings["notify_file"] = self.c["notify_file"]
        for path, data in ((script, (source / "healthwatch.py").read_bytes()), (config, json.dumps(settings, indent=2).encode()),
                           (self.agents_dir / f"{label}.plist", plistlib.dumps(plist))):
            Path(path).parent.mkdir(parents=True, exist_ok=True)
            Path(path).write_bytes(data)
        Path(plist["StandardOutPath"]).parent.mkdir(parents=True, exist_ok=True)
        first = self.mac(self.c["mac_python"], script, "--config", config, "--state", state, check=False)
        self.job_on(label)
        if first.returncode:
            raise StepError(f"the new watch reports: {(first.stdout + first.stderr).decode(errors='replace').strip()[-200:]}")

    def do_autopilots(self):
        """Copy the current text, schedule and chat of each source autopilot, then switch it on."""
        failed, ids = [], self.ids()
        created = self.saved("created.json") or {}
        for old in self.saved("autopilots.json"):
            plan = self.c["autopilots"][old["id"]]
            if plan == "drop" or old["status"] != "active":
                continue
            try:
                if plan == "create" and old["id"] not in created:
                    row = json.loads(self.target("autopilot", "create", "--title", old["title"], "--mode", old["execution_mode"],
                                                 "--agent", ids[old["assignee_id"]], "--description", old["description"] or "-",
                                                 "--output", "json"))
                    created[old["id"]] = row.get("autopilot", row)["id"]
                    self.save("created.json", created, replace=True)
                self.move_autopilot(old, created.get(old["id"], plan), {**ids, **created})
            except (StepError, KeyError, ValueError) as exc:
                failed.append(f"{old['title'][:30]}: {exc}")
        if failed:
            raise StepError(f"left paused: {failed}")

    def move_autopilot(self, old: dict, new: str, ids: dict) -> None:
        current = self.autopilot(self.target, new)
        have = {(t.get("cron_expression"), t.get("timezone")): t["id"] for t in current["triggers"]}
        for trigger in old["triggers"]:
            if trigger.get("kind") != "schedule" or not trigger.get("enabled"):
                continue
            key = (trigger["cron_expression"], trigger["timezone"])
            if key not in have:
                row = json.loads(self.target("autopilot", "trigger-add", new, "--cron", key[0], "--timezone", key[1], "--output", "json"))
                have[key] = row.get("trigger", row)["id"]
            ids = {**ids, trigger["id"]: have[key]}
        short = {k[:8]: v[:8] for k, v in ids.items()}
        text = rewrite(old["description"] or "", ids, self.workspace)
        text = re.sub(r"(?<![0-9a-f-])[0-9a-f]{8}(?![0-9a-f-])", lambda m: short.get(m.group(0), m.group(0)), text)
        args = ["--agent", ids[old["assignee_id"]], "--description", text]
        if old.get("delivery_chat_session_id"):  # chat IDs survive the import
            args += ["--delivery-chat-session", old["delivery_chat_session_id"]]
        self.target("autopilot", "update", new, *args, "--output", "json")
        self.target("autopilot", "update", new, "--status", "active", "--output", "json")
        if self.autopilot(self.target, new)["status"] != "active":
            raise StepError("not active")

    BEFORE = ("ship", "jobs_off", "pause", "drain", "daemons_off", "source_stop", "freeze", "backup", "stage", "accounts",
              "import", "credentials", "promote", "swap", "mac_config", "bots", "screen", "gate")
    AFTER = ("open", "daemons_on", "public", "verify", "jobs_on", "autopilots", "watch")
    # A step after `open` is skipped only if one it cannot work without has failed.
    NEEDS = {"verify": ("daemons_on",), "autopilots": ("daemons_on", "verify")}
    TIMED_FROM = "source_stop"

    # -- drivers ------------------------------------------------------------------------------------
    def opened(self) -> bool:
        state = [r["event"] for r in self.rows() if r["event"] in ("opened", "reclosed")]
        return bool(state) and state[-1] == "opened"

    def finished(self) -> bool:
        return any(r["event"] == "result" and r["final"] for r in self.rows())

    def lock(self, wait=False) -> bool:
        self.b.mkdir(parents=True, exist_ok=True, mode=0o700)
        self.lock_file = (self.b / "lock").open("w")
        try:
            fcntl.flock(self.lock_file, fcntl.LOCK_EX | (0 if wait else fcntl.LOCK_NB))
        except BlockingIOError:
            return False
        return True

    def step(self, name: str) -> None:
        started = time.monotonic()
        if name == self.TIMED_FROM:
            self.deadline = started + self.c["limit_seconds"]
        self.log("begin", step=name)
        getattr(self, "do_" + name)()
        if self.c["fail_at"] == name + ":kill":  # rehearsal only
            os.kill(os.getpid(), 9)
        if self.c["fail_at"] == name:
            raise StepError("injected failure")
        if self.deadline is not None and time.monotonic() > self.deadline:
            raise StepError("time limit reached before the new server was open")
        self.log("done", step=name, seconds=round(time.monotonic() - started, 1))

    def apply(self) -> int:
        if self.journal.exists() or not self.lock():
            print("this run already exists", file=sys.stderr)
            return 3
        self.log("preflight", pid=os.getpid())
        try:
            problems = self.preflight()["problems"]
        except Exception as exc:
            problems = [f"{type(exc).__name__}: {exc}"]
        if problems:
            self.log("refused", error="; ".join(problems)[:1500])
            return self.finish("시작하지 않음. 바뀐 것 없음", 3)
        self.guard_on()
        self.notify("전환을 시작했습니다. 봇이 하던 일을 끝낼 때까지 기다린 뒤 서버를 멈춥니다.")
        try:
            for name in self.BEFORE:
                self.step(name)
        except Exception as exc:
            self.log("failed", error=f"{type(exc).__name__}: {exc}")
            self.deadline = None
            return self.undo_all()
        self.deadline = None
        try:
            self.step("open")
        except Exception as exc:
            self.log("failed", step="open", error=f"{type(exc).__name__}: {exc}")
            return self.undo_all() if self.reclose() else self.finish("새 서버를 여는 중 실패. 자동으로 되돌리지 않음", 4)
        self.notify("이력 이관과 대조가 끝나 새 서버를 열었습니다. 주소와 봇을 연결하고 있습니다.")
        return self.after_open()

    def after_open(self) -> int:
        rows = self.rows()
        done = {r["step"] for r in rows if r["event"] == "done"}
        failed = set()
        for name in self.AFTER[1:]:
            if name in done:
                continue
            blocked = failed.intersection(self.NEEDS.get(name, ()))
            if blocked:
                failed.add(name)
                self.log("skipped", step=name, error=f"needs {sorted(blocked)}")
                continue
            try:
                self.step(name)
            except Exception as exc:
                failed.add(name)
                self.log("failed", step=name, error=f"{type(exc).__name__}: {exc}")
        if failed:
            return self.finish(f"새 서버는 열렸지만 확인할 단계가 있음: {', '.join(n for n in self.AFTER if n in failed)}", 4)
        return self.finish("전환 완료", 0)

    def rollback(self) -> int:
        if not self.journal.exists():
            print("no such run", file=sys.stderr)
            return 3
        if not self.lock():
            print("the run is still active", file=sys.stderr)
            return 3
        if self.opened():
            print("refused: the new server has been open; see RUNBOOK.md for what would be lost", file=sys.stderr)
            return 4
        return self.undo_all()

    def undo_all(self) -> int:
        """Undo every begun step in reverse. A failed undo stops here; the guard tries again."""
        rows = self.rows()
        undone = {r["step"] for r in rows if r["event"] == "undone"}
        begun = [r["step"] for r in rows if r["event"] == "begin"]
        for name in reversed(begun):
            if name in undone or name == "open":
                continue
            started = time.monotonic()
            self.port = None
            try:
                getattr(self, "undo_" + name, lambda: None)()
            except Exception as exc:
                self.log("undo_failed", step=name, error=f"{type(exc).__name__}: {exc}")
                tries = sum(r["event"] == "undo_failed" for r in self.rows())
                return self.finish("되돌리기 중단. 봇과 서버가 멈춰 있어 확인 필요", 2, final=tries >= self.c["undo_tries"], quiet=tries > 1)
            self.log("undone", step=name, seconds=round(time.monotonic() - started, 1))
        self.log("rolled_back")
        return self.finish("실패해서 전부 되돌림. 원래 서버로 계속 쓸 수 있음", 1)

    def guard(self) -> int:
        if not self.lock():
            return 0  # the run is alive
        if self.finished() or not self.journal.exists():
            self.guard_off()
            return 0
        self.log("guard", opened=self.opened())
        if self.opened():
            if not any(r["event"] == "done" and r["step"] == "open" for r in self.rows()):
                try:
                    self.step("open")
                except Exception as exc:
                    self.log("failed", step="open", error=f"{type(exc).__name__}: {exc}")
                    return self.finish("새 서버를 여는 중 끊김. 자동으로 되돌리지 않음", 4)
            return self.after_open()
        return self.undo_all()

    def guard_label(self) -> str:
        return f"{self.c['label']}-guard-{self.run}"

    def guard_on(self) -> None:
        """In LaunchAgents on purpose: after a reboot it still finishes or undoes the run."""
        plist = self.agents_dir / f"{self.guard_label()}.plist"
        plist.write_bytes(plistlib.dumps(job(self.guard_label(), self.c, [sys.executable, str(HERE / "runner.py"), "guard", "--run", self.run,
                                                                 "--config", str(self.b / "config.json")], self.b / "guard.log", interval=60)))
        self.save("config.json", self.c)
        self.job_on(self.guard_label())

    def guard_off(self) -> None:
        plist = self.agents_dir / f"{self.guard_label()}.plist"
        if plist.exists():
            os.replace(plist, self.b / plist.name)
        self.mac("launchctl", "bootout", f"{self.gui}/{self.guard_label()}", check=False)  # may end this process

    # -- reporting ------------------------------------------------------------------------------------
    def telegram(self) -> tuple:
        values = {}
        for line in (self.home / self.c["telegram_env"]).read_text().splitlines():
            key, _, value = line.strip().partition("=")
            values[key] = value.strip().strip("\"'")
        return values["NEXAI_TELEGRAM_TOKEN"], values["NEXAI_TELEGRAM_CHAT_ID"]

    def notify(self, text: str) -> None:
        """Telegram, because both Multica servers can be down. Silent: this happens at night."""
        text = f"[독립 전환] {text}"
        try:
            if self.c["notify_file"]:
                with open(self.c["notify_file"], "a", encoding="utf-8") as out:
                    out.write(text + "\n")
                return
            token, chat = self.telegram()
            data = urllib.parse.urlencode({"chat_id": chat, "text": text, "disable_notification": "true"}).encode()
            for _ in range(3):
                try:
                    with urllib.request.urlopen(f"https://api.telegram.org/bot{token}/sendMessage", data=data, timeout=20):
                        self.log("notified")
                        return
                except OSError:
                    time.sleep(5)
            self.log("notify_failed")
        except Exception as exc:  # reporting must never change the outcome
            self.log("notify_failed", error=type(exc).__name__)

    def finish(self, result: str, code: int, final=True, quiet=False) -> int:
        rows = self.rows()
        errors = [f"{r.get('step', r['event'])}: {r['error'][:200]}" for r in rows if "error" in r]
        self.log("result", result=result, code=code, final=final)
        if not quiet or final:
            self.notify(result + ("" if not errors else "\n" + "\n".join(errors[-5:])))
            self.comment(result, code, errors)
        if final and code != 3:
            self.guard_off()
        return code

    def comment(self, result: str, code: int, errors: list) -> None:
        """The issue lives on whichever server is up now; its ID is the same on both."""
        if not self.c["notify_issue"]:
            return
        times = [f"| {r['step']} | {r['event']} | {r.get('seconds', '')} |" for r in self.rows() if r["event"] in ("done", "undone", "failed", "skipped") and "step" in r]
        note = self.b / "notice.md"
        note.write_text(f"[전환 실행기 자동 기록] {result} (run `{self.run}`, 종료 코드 {code})\n\n" + "".join(f"- {e}\n" for e in errors) +
                        "\n| 단계 | 결과 | 초 |\n|---|---|---|\n" + "\n".join(times) + f"\n\n기록: 맥 `{self.journal}`\n", encoding="utf-8")
        profile = self.c["mac_profile"] if self.opened() else self.src["profile"]
        for _ in range(3):
            if self.mac("multica", "--profile", profile, "issue", "comment", "add", self.c["notify_issue"],
                        "--content-file", note, check=False).returncode == 0:
                return
            time.sleep(min(5, self.c["poll_seconds"]))
        self.log("comment_failed")


def job(label: str, cfg: dict, argv: list, log: Path, interval=None) -> dict:
    data = {"Label": label, "RunAtLoad": True, "WorkingDirectory": cfg["mac_home"], "ProgramArguments": argv,
            "EnvironmentVariables": {"HOME": cfg["mac_home"], "PATH": cfg["mac_path"], "LANG": "en_US.UTF-8"},
            "StandardOutPath": str(log), "StandardErrorPath": str(log), "ExitTimeOut": 30}
    return {**data, "StartInterval": interval} if interval else data


def launch(args, cfg: dict) -> int:
    run = args.run or datetime.datetime.now().strftime("%m%dt%H%M%S")
    code = Path(cfg["mac_home"]) / "nexai/state/multica-migration" / f"cutover-{run}-code"
    code.mkdir(parents=True, mode=0o700)
    subprocess.run(["cp", "-Rp", str(TOOLS) + "/.", str(code / "history-import")], check=True)
    Runner(cfg, run).build_secret_tool(code / "history-import/verify_chat_secrets")
    (code / "config.json").write_text(json.dumps(cfg, ensure_ascii=False), encoding="utf-8")
    label = f"{cfg['label']}-{args.mode}-{run}"
    plist = code / f"{label}.plist"  # outside LaunchAgents: a reboot must not start it again
    data = job(label, cfg, [cfg["mac_python"], str(code / "history-import/cutover/runner.py"), args.mode, "--run", run,
                            "--config", str(code / "config.json")], code / "out.log")
    if args.at:
        when = datetime.datetime.strptime(args.at, "%Y-%m-%dT%H:%M")
        if when <= datetime.datetime.now():
            sys.exit("--at is in the past")
        data.update(RunAtLoad=False, StartCalendarInterval={"Month": when.month, "Day": when.day, "Hour": when.hour, "Minute": when.minute})
    plist.write_bytes(plistlib.dumps(data))
    subprocess.run(["launchctl", "bootstrap", f"gui/{os.getuid()}", str(plist)], check=True)
    print(json.dumps({"run": run, "label": label, "at": args.at or "now", "log": str(code / "out.log"),
                      "cancel": f"launchctl bootout gui/{os.getuid()}/{label}",
                      "rollback": f"{cfg['mac_python']} {code}/history-import/cutover/runner.py rollback --run {run} --config {code}/config.json"}))
    return 0


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("command", choices=("launch", "apply", "check", "rollback", "guard"))
    parser.add_argument("--mode", choices=("apply", "check"), default="check", help="what `launch` starts")
    parser.add_argument("--at", help="launch: local start time, YYYY-MM-DDTHH:MM")
    parser.add_argument("--run")
    parser.add_argument("--config", type=Path, action="append", required=True, help="later files override earlier ones")
    args = parser.parse_args()
    cfg = {}
    for path in args.config:
        cfg.update(json.loads(path.read_text(encoding="utf-8")))
    missing = [k for k in PRIVATE if k not in cfg]
    if missing:
        parser.error(f"no {missing}: also pass the private file named in RUNBOOK.md with --config")
    if args.run and not re.fullmatch(r"[a-z0-9]{1,40}", args.run):
        parser.error("--run must be lowercase letters and digits")
    if args.command == "launch":
        return launch(args, cfg)
    if not args.run:
        parser.error("--run is required")
    runner = Runner(cfg, args.run)
    if args.command == "check":
        report = runner.preflight()
        print(json.dumps({"check": "FAIL" if report["problems"] else "PASS", **report}, ensure_ascii=False, indent=1))
        return 1 if report["problems"] else 0
    return getattr(runner, args.command)()


if __name__ == "__main__":
    raise SystemExit(main())
