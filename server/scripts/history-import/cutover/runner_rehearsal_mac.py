#!/usr/bin/env python3
"""NEX-4405: rehearse runner.py from the real Mac against a throwaway target on the real server.

runner_rehearsal.py covers every step on Linux with launchd and ssh stubbed. This one keeps those
real: `launch` and its Go build, one-shot and per-minute launchd jobs, disable/enable, /usr/bin/python3,
BSD tools, Docker on the Mac, ssh, and a source database with the schema of the live original.
Stubbed: the multica CLI on both sides, and systemctl/sudo/pgrep on the server.

One box goes through four runs in a row, which also shows that a rolled-back run can be repeated:
check -> failure at the last step before opening -> killed in the import (launchd's guard undoes it) -> success.

  runner_rehearsal_mac.py --root <new dir> --remote <dir on the server with pkg/ and schema.sql>
"""
from __future__ import annotations

import argparse
import json
import os
import plistlib
import shlex
import subprocess
import sys
import time
from pathlib import Path

import runner_rehearsal as lab
from runner_rehearsal import AGENTS, BOTS, HERE, PROD, SRC_WS, TGT_WS, database, new, sh, tree, wait

PRE, LABEL, PORT = "n4405m", "co.nexai.n4405r", 21700
GUI = f"gui/{os.getuid()}"
IMAGE = sh(f"docker inspect {PROD['source']['backend']} -f '{{{{.Config.Image}}}}'") if sys.argv[1:2] != ["--stub"] else ""


def loaded(label: str) -> bool:
    return subprocess.run(["launchctl", "print", f"{GUI}/{label}"], capture_output=True).returncode == 0


def stub(box: Path, args: list) -> int:
    """The source workspace, and just enough of the target for the daemon check and the final comment."""
    profile = args[args.index("--profile") + 1]
    args = [a for i, a in enumerate(args) if a != "--profile" and (i == 0 or args[i - 1] != "--profile")]
    if args[:2] == ["daemon", "status"]:
        up = loaded(f"{LABEL}.source-daemon" if profile == "orig" else f"{LABEL}.target-daemon")
        print(json.dumps({"status": "running" if up else "stopped", "active_task_count": 0}))
        return 0
    config = json.loads((box / "home/.multica/profiles" / profile / "config.json").read_text())
    if args[0] == "issue":
        with (box / "comments").open("a") as out:
            out.write(config["workspace_id"] + "\n")
        return 0
    if config["workspace_id"] != SRC_WS or subprocess.run(["curl", "-fs", "-m", "5", "-o", "/dev/null", f"http://127.0.0.1:{PORT}/health"]).returncode:
        print("connection refused", file=sys.stderr)
        return 1
    path = box / "api.json"
    api = json.loads(path.read_text())
    if args[1] == "list":
        print(json.dumps(api[args[0]]))
        return 0
    row = next(r for r in api[args[0]] if r["id"] == args[2])
    if args[1] == "update":
        row["max_concurrent_tasks"] = int(args[args.index("--max-concurrent-tasks") + 1])
        path.write_text(json.dumps(api))
    print(json.dumps(row))
    return 0


class Rehearsal:
    patience = 900  # seconds one run may take

    def __init__(self, root: Path, remote: str):
        self.box, self.home, self.remote = root, root / "home", remote
        self.failed = 0

    def ssh(self, command: str) -> str:
        return sh(f"ssh -o BatchMode=yes {PROD['host']} {shlex.quote(command)}")

    def tool(self) -> str:
        return f"python3 -B {self.remote}/pkg/history-import/cutover/runner_rehearsal.py"

    def build(self) -> None:
        box, home = self.box, self.home
        box.mkdir(mode=0o700)
        self.ssh(f"sudo rm -rf {self.remote}/box-mac")
        self.srv = self.ssh(f"{self.tool()} --root {self.remote}/box-mac --prefix {PRE} --selfhost ~/multica-selfhost "
                            f"--schema {self.remote}/schema.sql --secret-tool {self.remote}/pkg/vcs --build").splitlines()[-1]
        far = json.loads(self.ssh(f"cat {self.srv}/config.json"))
        (box / "api.json").write_text(json.dumps(json.loads(self.ssh(f"cat {self.srv}/state.json"))["api"]["source"]))
        # Source: the live original's schema (read-only dump) and its backend image, with synthetic rows.
        pg = PROD["source"]["postgres"]
        for kind in ("--schema-only", "--data-only -t public.schema_migrations"):
            sh(f"docker exec {pg} sh -c 'pg_dump {kind} --no-owner --no-privileges -U \"$POSTGRES_USER\" \"$POSTGRES_DB\"' >> {box}/schema.sql")
        with (box / "schema.sql").open("a") as out:  # the synthetic bots have no runtime row; bots are not migrated
            out.write("\nALTER TABLE public.agent ALTER COLUMN runtime_id DROP NOT NULL;\n")
        lab.template(box, PRE, box / "schema.sql", ("src",))
        lab.clone(f"{PRE}-tpl-src", f"{PRE}-pg")
        sh(f"docker volume create {PRE}-up; docker network create --subnet 10.243.61.0/28 {PRE}-net\n"
           f"tar -C {box}/files -cf - . | docker run --rm -i -v {PRE}-up:/u {PROD['pg_image']} tar -C /u -xf -\n"
           f"docker run -d --name {PRE}-postgres --network {PRE}-net -e POSTGRES_PASSWORD=x -e POSTGRES_USER=multica -e POSTGRES_DB=multica "
           f"-v {PRE}-pg:/var/lib/postgresql/data {PROD['pg_image']}")
        wait(f"docker exec {PRE}-postgres pg_isready -q -h 127.0.0.1 -U multica -d multica")
        sh(f"docker run -d --name {PRE}-backend --restart unless-stopped --network {PRE}-net -p 127.0.0.1:{PORT}:8080 -e JWT_SECRET=x -e APP_ENV=production "
           f"-e DATABASE_URL='postgres://multica:x@{PRE}-postgres:5432/multica?sslmode=disable' -v {PRE}-up:/app/data/uploads {lab.settings(box)} {IMAGE}")
        wait(f"curl -fs http://127.0.0.1:{PORT}/health")
        # Home folder: launch agents that launchd really runs, a linked scripts folder, CLI profiles.
        agents = home / "Library/LaunchAgents"
        agents.mkdir(parents=True)
        (home / "nexai/real").mkdir(parents=True)
        (home / "nexai/scripts").symlink_to(home / "nexai/real")
        (home / "public").write_text("old\n")
        (home / "nexai/real/controller.py").write_text(
            f"OWNER='{list(AGENTS)[0]}'\nRT='{BOTS[0]}'\nWS='{SRC_WS}'\nROOT='/x/workspaces/{SRC_WS}/a'\nCLI='bin/multica'\n")
        self.jobs = {"stop": [f"{LABEL}.recovery"], "pause": [f"{LABEL}.controller"], "keep": [f"{LABEL}.trading"]}
        daemon = {"ProgramArguments": ["/bin/sh", "-c", "exec sleep 86400", "x", "--max-concurrent-tasks", "2"], "KeepAlive": True}
        shapes = {"source-daemon": daemon, "target-daemon": daemon, "trading": daemon,
                  "recovery": {"ProgramArguments": ["/usr/bin/true"], "StartInterval": 60},
                  "controller": {"ProgramArguments": ["/usr/bin/python3", str(home / "nexai/scripts/controller.py")], "StartInterval": 60}}
        self.labels = [f"{LABEL}.{x}" for x in shapes]
        for name, shape in shapes.items():
            path = agents / f"{LABEL}.{name}.plist"
            path.write_bytes(plistlib.dumps({"Label": path.stem, "RunAtLoad": True, "ThrottleInterval": 30, **shape}))
            sh(f"launchctl enable {GUI}/{path.stem}; launchctl bootstrap {GUI} {path}")
        profiles = ["config.json", "profiles/orig/config.json"]
        for rel, ws in ((profiles[0], SRC_WS), (profiles[1], SRC_WS), ("profiles/target/config.json", TGT_WS)):
            path = home / ".multica" / rel
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(json.dumps({"server_url": ws[:4], "app_url": ws[:4], "workspace_id": ws, "token": lab.OLD_TOKEN if ws == TGT_WS else "synthetic-" + ws[:4]}))
            path.chmod(0o600)
        (box / "bin").mkdir()
        (box / "bin/multica").write_text(f'#!/bin/sh\nexec /usr/bin/python3 -B {HERE}/runner_rehearsal_mac.py --stub {box} "$@"\n')
        (box / "bin/multica").chmod(0o755)
        # A copy of the Go module with stand-in hooks, so that `launch` builds and copies as it will on the night.
        sh(f"mkdir -p {box}/repo && rsync -a --exclude __pycache__ --exclude /bin --exclude node_modules {HERE.parents[2]}/ {box}/repo/server/")
        self.cutover = box / "repo/server/scripts/history-import/cutover"
        lab.stand_ins(self.cutover)
        self.cfg = {**far, "label": f"{LABEL}.cutover", "mac_home": str(home), "mac_python": PROD["mac_python"], "mac_path": f"{box}/bin:{PROD['mac_path']}",
                    "host": PROD["host"], "ssh": PROD["ssh"], "srv_prelude": f"export STUB_BOX={self.srv} STUB_SIDE=srv HOME={self.srv}/srv PATH={self.srv}/stubs:$PATH",
                    "source": {**PROD["source"], "profile": "orig", "daemon": f"{LABEL}.source-daemon", "postgres": f"{PRE}-postgres", "backend": f"{PRE}-backend",
                               "uploads": f"{PRE}-up", "health": f"http://127.0.0.1:{PORT}/health"},
                    "mac_daemon": f"{LABEL}.target-daemon", "mac_profile": "target", "mac_profiles": profiles, "jobs": self.jobs, "poll_seconds": 0.5,
                    "not_migrated": PROD["not_migrated"], "notify_file": str(box / "notices"), "watch": f"{LABEL}.watch"}
        frontend = self.ssh(f"docker inspect {PROD['project']}-frontend-1 -f '{{{{.Config.Image}}}}'")
        frontend_tag = frontend.rsplit(":", 1)[-1]
        self.cfg.update(expect_frontend_tag=frontend_tag, expect_current_frontend_tag=frontend_tag,
                        cutover_frontend_image=frontend)
        (box / "config.json").write_text(json.dumps(self.cfg))

    def world(self) -> dict:
        state = "'{{.State.Running}} {{.HostConfig.RestartPolicy.Name}}'"
        off = sh(f"launchctl print-disabled {GUI}")
        home = self.home
        return {"loaded": [x for x in self.labels if loaded(x)], "disabled": [x for x in self.labels if f'"{x}" => disabled' in off],
                "files": [tree(home / x) for x in (".multica", "nexai/real", "Library/LaunchAgents")], "public": (home / "public").read_text(),
                "api": json.loads((self.box / "api.json").read_text()), "containers": sh(f"docker inspect {PRE}-postgres {PRE}-backend -f {state}"),
                "source_db": database(f"{PRE}-postgres"), "server": json.loads(self.ssh(f"{self.tool()} --world {self.srv}"))}

    def run(self, name: str, mode="apply", **change) -> list:
        """Start through `launch`, then only watch: whatever finishes the run is launchd."""
        extra = self.box / f"{name}.json"
        extra.write_text(json.dumps(change))
        started = time.monotonic()
        told = json.loads(sh(f"{PROD['mac_python']} {self.cutover}/runner.py launch --mode {mode} --run {name} --config {self.box}/config.json --config {extra}"))
        self.labels_seen = [told["label"], f"{LABEL}.cutover-guard-{name}"]
        folder = self.home / "nexai/state/multica-migration"
        journal, log = folder / f"cutover-{name}/journal.jsonl", Path(told["log"])
        while time.monotonic() - started < self.patience:
            time.sleep(2)
            if mode == "check":
                if '"check":' in (log.read_text() if log.exists() else ""):
                    time.sleep(1)
                    return [json.loads(log.read_text())]
                continue
            rows = [json.loads(x) for x in journal.read_text().splitlines()] if journal.exists() else []
            if rows and any(r["event"] == "result" and r["final"] for r in rows):
                time.sleep(5)  # let the job remove its guard
                return rows
        raise RuntimeError(f"{name}: no result; see {log}")

    def expect(self, label: str, value, detail="") -> None:
        self.failed += not value
        print(f"{'PASS' if value else 'FAIL'} {label} {'' if value else detail}".rstrip(), flush=True)

    def same(self, name: str, before: dict) -> None:
        after = self.world()
        bad = [k for k in before if before[k] != after[k]]
        if "server" in bad:
            bad += [f"server.{k}" for k in before["server"] if before["server"][k] != after["server"][k]]
        self.expect(f"{name}: both machines exactly as before", not bad, str(bad))
        self.expect(f"{name}: guard removed", not loaded(self.labels_seen[1]))

    def scenarios(self) -> None:
        before = self.world()
        report = self.run("check1", "check")[0]
        self.expect("check: PASS under launchd", report["check"] == "PASS", str(report["problems"])[:1500])
        self.same("check", before)

        rows = self.run("fail1", fail_at="gate")
        self.expect("failure at the last step: undone, exit 1", rows[-1].get("code", next((r["code"] for r in rows if r["event"] == "result"), None)) == 1
                    and [r["error"] for r in rows if r["event"] == "failed"] == ["StepError: injected failure"], str([r for r in rows if "error" in r])[:1500])
        self.same("failure", before)

        rows = self.run("kill1", fail_at="import:kill")
        self.expect("kill -9 in the import: launchd's guard undid it", any(r["event"] == "guard" for r in rows)
                    and [r["code"] for r in rows if r["event"] == "result"] == [1], str([r for r in rows if "error" in r])[:1500])
        self.same("kill", before)

        rows = self.run("good1")
        self.expect("success: exit 0", [r["code"] for r in rows if r["event"] == "result"] == [0], str([r for r in rows if "error" in r])[:1500])
        after, home = self.world(), self.home
        self.expect("source untouched and off", after["source_db"] == before["source_db"] and after["containers"].splitlines()[1] == "false no")
        gone = [f"{LABEL}.source-daemon", f"{LABEL}.recovery"]
        self.expect("old jobs off for good, the others on", after["loaded"] == [x for x in self.labels if x not in gone] and sorted(after["disabled"]) == sorted(gone), str(after["loaded"]))
        counts = dict(x.split("|")[:2] for x in after["server"]["target_db"].splitlines())
        self.expect("history moved from the live schema", [counts[x] for x in ("issue", "comment", "chat_message", "attachment", "chat_secret")] == ["42", "121", "7", "11", "1"], str(counts))
        text = (home / "nexai/real/controller.py").read_text()
        self.expect("IDs rewritten, paths kept", list(AGENTS)[0] not in text and f"WS='{TGT_WS}'" in text and f"/{SRC_WS}/a" in text)
        self.expect("profiles and public address moved", json.loads((home / ".multica/config.json").read_text())["workspace_id"] == TGT_WS and after["public"] == "new\n")
        self.expect("new server watched", loaded(f"{LABEL}.watch") and (home / "nexai/state/nex4411/healthwatch-state.json").read_text() == PROD["host"])
        self.expect("no guard left", not loaded(self.labels_seen[1]))
        print("seconds per step: " + ", ".join(f"{r['step']}={r['seconds']}" for r in rows if r["event"] == "done"))

    def clean(self) -> None:
        listed = subprocess.run(["launchctl", "list"], capture_output=True, text=True).stdout
        for label in {x.split("\t")[-1] for x in listed.splitlines() if x.split("\t")[-1].startswith(LABEL + ".")}:
            subprocess.run(["launchctl", "bootout", f"{GUI}/{label}"], capture_output=True)
        for label in getattr(self, "labels", []):  # leave no "disabled" record behind
            subprocess.run(["launchctl", "enable", f"{GUI}/{label}"], capture_output=True)
        lab.clean(PRE)
        self.ssh(f"{self.tool()} --clean {PRE}")


def main() -> int:
    if sys.argv[1:2] == ["--stub"]:
        return stub(Path(sys.argv[2]), sys.argv[3:])
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--root", type=Path, required=True)
    parser.add_argument("--remote", required=True, help="absolute path; see RUNBOOK.md")
    args = parser.parse_args()
    this = Rehearsal(args.root.resolve(), args.remote)
    try:
        this.clean()
        this.build()
        this.scenarios()
    finally:
        this.clean()
    print(f"failed={this.failed}")
    return 1 if this.failed else 0


if __name__ == "__main__":
    raise SystemExit(main())
