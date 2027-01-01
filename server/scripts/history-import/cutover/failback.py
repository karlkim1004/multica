#!/usr/bin/env python3
"""NEX-4732: after the cutover, go back to the old server on this Mac without losing what was written since.

`runner.py rollback` stops being possible once the new server is open. This takes the new server's
current database and uploads, never an older copy, and hands them to the old backend:

check     read-only: is the cutover run finished, is there room, can the old build use that database
precopy   uploads only, while everyone keeps working. Repeat it as often as wanted; it shortens `apply`
apply     stop the new server, copy, compare, start the old backend, point CLIs, bots and address back
launch    run one of them as a one-shot launchd job; `apply` stops the daemon a bot would run under

Only one server accepts writes at any time. Before the old backend starts, a failure restarts the new
server and nothing is lost. The old database is kept under another name, and uploads are only added.

  failback.py launch --mode apply --run <cutover run> --config <config.json of that run>
"""
from __future__ import annotations

import argparse
import concurrent.futures
import json
import plistlib
import shlex
import subprocess
import sys
import time
from pathlib import Path

from runner import HERE, Runner, StepError, job, now

HASHES = "cd /u && find . -type f ! -name .history-import-v2-isolation -print0 | xargs -0 -P 4 -n 200 sha256sum | LC_ALL=C sort -k2"
# One line per table: name|rows|md5 of all rows, as in cutover.sh.
TABLES = ("select format('select %L, count(*), md5(coalesce(string_agg(md5(t::text), '''' order by md5(t::text)),'''')) from %I.%I t;', "
          "schemaname||'.'||tablename, schemaname, tablename) from pg_tables where schemaname not in ('pg_catalog','information_schema') "
          "order by schemaname, tablename;")
CLIENTS = "select count(*) from pg_stat_activity where datname='{}' and pid<>pg_backend_pid() and backend_type='client backend';"


class Failback(Runner):
    STEPS = ("precopy", "bots_off", "new_stop", "copy", "restore", "exchange", "old_start", "profiles", "public", "bots_on", "jobs_on")
    OPEN = "old_start"  # from here on the old server has new writes

    def __init__(self, cfg: dict, run: str):
        super().__init__(cfg, run)
        self.journal = self.b / "failback.jsonl"
        self.db = self.mac("docker", "exec", self.pg, "printenv", "POSTGRES_DB")
        self.user = self.mac("docker", "exec", self.pg, "printenv", "POSTGRES_USER")
        self.incoming, self.kept = f"failback_{run}", f"before_cutover_{run}"

    # -- plumbing ---------------------------------------------------------------------------
    def psql(self, sql: str, db: str, timeout=600) -> str:
        return self.mac("docker", "exec", "-i", "-e", "PGOPTIONS=-c timezone=UTC", self.pg, "psql", "-XqAt", "-v", "ON_ERROR_STOP=1",
                        "-U", self.user, "-d", db, data=sql, timeout=timeout)

    def far(self, sql: str, timeout=600) -> str:
        return self.srv('docker exec -i -e PGOPTIONS="-c timezone=UTC" "$PROJECT-postgres-1" sh -c '
                        '\'psql -XqAt -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"\' ' + f"<<'CUTOVER_EOF'\n{sql}\nCUTOVER_EOF\n", timeout=timeout)

    @staticmethod
    def table(text: str) -> dict:
        return {path: digest for digest, path in (line.split("  ", 1) for line in text.splitlines())}

    def uploads_here(self) -> dict:
        return self.table(self.mac("docker", "run", "--rm", "--network", "none", "-v", f"{self.src['uploads']}:/u:ro", self.c["pg_image"],
                                   "sh", "-c", HASHES, timeout=900))

    def uploads_there(self) -> dict:
        return self.table(self.srv(f'docker run --rm --network none -v "${{PROJECT}}_uploads_mig":/u:ro {self.c["pg_image"]} sh -c {shlex.quote(HASHES)}\n', timeout=900))

    def volume(self, script: str, **kw):
        return self.mac("docker", "run", "--rm", "-i", "--network", "none", "-v", f"{self.src['uploads']}:/u", self.c["pg_image"], "sh", "-ec", script, **kw)

    # -- steps ------------------------------------------------------------------------------------
    def do_precopy(self):
        """Uploads have unique names and never change, so adding them to the old volume is safe."""
        with concurrent.futures.ThreadPoolExecutor() as pool:
            there, here = (x.result() for x in [pool.submit(self.uploads_there), pool.submit(self.uploads_here)])
        clash = [p for p, digest in there.items() if here.get(p, digest) != digest]
        if clash:
            raise StepError(f"{len(clash)} uploads have the same name and other content")
        missing = sorted(set(there) - set(here))
        known = {digest: path for path, digest in here.items()}
        link = [(known[there[p]], p) for p in missing if there[p] in known]
        fetch = [p for p in missing if there[p] not in known]
        if any("\t" in p or "\n" in p for p in there):
            raise StepError("unexpected upload name")
        if link:  # the cutover stored the same bytes under a second name
            self.volume("cd /u; while IFS=\"$(printf '\\t')\" read -r a b; do mkdir -p \"$(dirname \"$b\")\"; ln \"$a\" \"$b\"; done",
                        data="".join(f"{a}\t{b}\n" for a, b in link), timeout=900)
        if fetch:
            self.srv(f"cat > \"$B/failback.list\" <<'CUTOVER_EOF'\n" + "\n".join(fetch) + "\nCUTOVER_EOF\n")
            sender = subprocess.Popen(self.ssh(f"docker run --rm -i --network none -v {self.c['project']}_uploads_mig:/u:ro {self.c['pg_image']} "
                                               f"tar -C /u -cf - -T - < {shlex.quote(self.sb + '/failback.list')}"),
                                      stdout=subprocess.PIPE, stdin=subprocess.DEVNULL, env=self.env)
            try:
                done = subprocess.run(["docker", "run", "--rm", "-i", "--network", "none", "-v", f"{self.src['uploads']}:/u", self.c["pg_image"],
                                       "tar", "-C", "/u", "--keep-old-files", "-xf", "-"], stdin=sender.stdout, capture_output=True, timeout=3000, env=self.env)
                if sender.wait(timeout=30) or done.returncode:
                    raise StepError(f"upload transfer failed: {done.stderr.decode(errors='replace')[-300:]}")
            finally:
                if sender.poll() is None:
                    sender.kill()
        self.log("uploads", total=len(there), linked=len(link), fetched=len(fetch))
        return there

    def do_bots_off(self):
        # The watch of the new server goes too: it would report the planned stop as an outage.
        self.save("failback-watch.json", [x for x in [self.c["watch"]] if self.loaded(x)])
        jobs = [x for x in self.c["jobs"]["pause"] if self.loaded(x)]
        self.save("failback-jobs.json", jobs)
        for label in [*self.saved("failback-watch.json"), *jobs, self.c["mac_daemon"]]:
            self.job_off(label)
        self.srv(f'sudo systemctl stop {self.c["pilot"]["unit"]} 2>/dev/null || true\n')
        self.pilot_off()

    def undo_bots_off(self):
        self.pilot_unit_on()
        for label in [self.c["mac_daemon"], *self.saved("failback-jobs.json", []), *self.saved("failback-watch.json", [])]:
            self.job_on(label)

    def do_new_stop(self):
        """`unless-stopped` containers that were stopped stay down after a reboot too."""
        self.srv('docker stop "$PROJECT-frontend-1" "$PROJECT-backend-1" >/dev/null\n')
        left = self.far("select count(*) from pg_stat_activity where datname=current_database() and pid<>pg_backend_pid() and backend_type='client backend';")
        if left != "0":
            raise StepError(f"{left} clients still use the new server's database")
        self.save("failback-stopped.json", now(), replace=True)

    def undo_new_stop(self):
        self.srv('docker start "$PROJECT-backend-1" "$PROJECT-frontend-1" >/dev/null\n'
                 f'for i in $(seq 180); do curl -fs -o /dev/null http://127.0.0.1:{self.c["backend_port"]}/health && exit 0; sleep 1; done; exit 1\n')

    def do_copy(self):
        dump = self.b / "failback.dump"
        with dump.open("wb") as out:
            done = subprocess.run(self.ssh(f"docker exec {self.c['project']}-postgres-1 sh -c 'pg_dump -Fc -Z1 -U \"$POSTGRES_USER\" \"$POSTGRES_DB\"'"),
                                  stdout=out, stderr=subprocess.PIPE, stdin=subprocess.DEVNULL, timeout=1800, env=self.env)
        if done.returncode:
            raise StepError(f"dump failed: {done.stderr.decode(errors='replace')[-300:]}")
        self.save("failback-uploads.json", self.do_precopy(), replace=True)

    def do_restore(self):
        self.psql(f'drop database if exists "{self.incoming}"; ', "postgres")
        self.psql(f'create database "{self.incoming}";', "postgres")
        self.mac("bash", "-c", f"docker exec -i {self.pg} pg_restore --no-owner --exit-on-error -U {shlex.quote(self.user)} -d {self.incoming} < {shlex.quote(str(self.b / 'failback.dump'))}", timeout=1800)
        there = self.far(self.far(TABLES)).splitlines()
        here = self.psql(self.psql(TABLES, self.incoming), self.incoming).splitlines()
        if not there or there != here:
            raise StepError(f"{len(set(there) ^ set(here))} table lines differ")
        want, have = self.saved("failback-uploads.json"), self.uploads_here()
        bad = [p for p, digest in want.items() if have.get(p) != digest]
        if bad:
            raise StepError(f"{len(bad)} uploads are missing or differ")
        self.psql("analyze;", self.incoming)
        self.log("compared", tables=len(there), uploads=len(want), different=0)

    def undo_restore(self):
        self.psql(f'drop database if exists "{self.incoming}";', "postgres")

    def do_exchange(self):
        """By name, so the old backend, its settings and everything else that reads this database stay as they are."""
        if self.mac("docker", "inspect", "-f", "{{.State.Running}}", self.src["backend"]) != "false":
            raise StepError("the old backend is running")
        for _ in range(30):
            if self.psql(CLIENTS.format(self.db), "postgres") == "0":
                break
            time.sleep(1)
        self.psql(f'begin; alter database "{self.db}" rename to "{self.kept}"; alter database "{self.incoming}" rename to "{self.db}"; commit;', "postgres")

    def undo_exchange(self):
        names = self.psql("select datname from pg_database;", "postgres").splitlines()
        if self.kept in names:
            self.psql(f'begin; alter database "{self.db}" rename to "{self.incoming}"; alter database "{self.kept}" rename to "{self.db}"; commit;', "postgres")

    def do_old_start(self):
        self.undo_source_stop()  # the restart policy from before, start, wait for health

    def do_profiles(self):
        """Addresses only: the new workspace, IDs and tokens came along in the database."""
        old = json.loads((self.b / "files/.multica" / self.c["mac_profiles"][0]).read_text())
        for name in [*self.c["mac_profiles"], f"profiles/{self.c['mac_profile']}/config.json"]:
            path = self.home / ".multica" / name
            config = json.loads(path.read_text())
            config.update({k: old[k] for k in ("server_url", "app_url") if k in old})
            self.put(path, json.dumps(config, indent=2))
        far = self.c["failback_url"]
        self.srv(f'f={self.SRV_LOGIN.format(self.c["srv_profile"])}\n'
                 f"python3 - \"$f\" {shlex.quote(far)} <<'E'\nimport json, os, sys\npath, url = sys.argv[1:]\nconfig = json.load(open(path, encoding='utf-8'))\n"
                 "config['server_url'] = url\ntemp = path + '.cutover-tmp'\njson.dump(config, open(temp, 'w', encoding='utf-8'), indent=2)\n"
                 "os.chmod(temp, os.stat(path).st_mode & 0o7777)\nos.replace(temp, path)\nE\n")

    def do_bots_on(self):
        self.job_on(self.c["mac_daemon"])
        self.running(self.c["mac_profile"])
        self.pilot_unit_on()

    def do_public(self):
        self.hook("public", "rollback")

    def do_jobs_on(self):
        for label in self.saved("failback-jobs.json", []):
            self.job_on(label)

    # -- drivers ------------------------------------------------------------------------------------
    def check(self) -> int:
        problems = [] if self.c.get("failback_url") else ["no failback_url: the old server's address as the new server reaches it"]
        cutover = Runner(self.c, self.run)
        if not cutover.opened():
            problems.append("that run did not open the new server; use `runner.py rollback`")
        if any(r["event"] == "done" and r["step"] == self.OPEN for r in self.rows()):
            problems.append("already back on the old server")
        if self.mac("docker", "inspect", "-f", "{{.State.Running}}", self.src["backend"]) != "false":
            problems.append("the old backend is running: two servers would accept writes")
        size = int(self.far("select pg_database_size(current_database());")) / 1e9
        free = float(self.mac("df", "-k", self.home).splitlines()[-1].split()[3]) * 1024 / 1e9
        if free < 5 + 2 * size:
            problems.append(f"{free:.0f}GB free, need {5 + 2 * size:.0f}")
        # The old build migrates on start. It must find everything it knows already applied to the new server's database.
        image = self.mac("docker", "inspect", "-f", "{{.Config.Image}}", self.src["backend"])
        names = self.mac("docker", "run", "--rm", "--network", "none", "--entrypoint", "ls", image, "migrations").splitlines()
        known = {x[:-len(".up.sql")] for x in names if x.endswith(".up.sql")}
        absent = known - set(self.far("select version from schema_migrations;").splitlines())
        if not known or absent:
            problems.append(f"the old build has {len(absent)} of {len(known)} migrations that the new server's database lacks")
        print(json.dumps({"check": "FAIL" if problems else "PASS", "problems": problems, "database_gb": round(size, 2), "free_gb": round(free)}, ensure_ascii=False))
        return 1 if problems else 0

    def precopy(self) -> int:
        self.do_precopy()
        return 0

    def apply(self) -> int:
        if not self.lock():
            print("another run is active", file=sys.stderr)
            return 3
        if self.check():
            return 3
        began, failed, opened = [], [], False
        for name in self.STEPS:
            started = time.monotonic()
            began.append(name)
            self.log("begin", step=name)
            try:
                getattr(self, "do_" + name)()
                if self.c["fail_at"] == "failback-" + name:
                    raise StepError("injected failure")
            except Exception as exc:
                self.log("failed", step=name, error=f"{type(exc).__name__}: {exc}")
                failed.append(name)
                if opened:
                    continue  # the old server is in use: do the rest, report at the end
                return self.back(began)
            opened = opened or name == self.OPEN
            self.log("done", step=name, seconds=round(time.monotonic() - started, 1))
        self.log("result", result="이전 서버로 되돌림" + (f". 확인할 단계: {failed}" if failed else ""), code=4 if failed else 0, final=True)
        self.notify("이전 서버로 되돌렸습니다. 그 사이 쓴 글은 모두 옮겼습니다." + (f" 확인할 단계: {failed}" if failed else ""))
        return 4 if failed else 0

    def back(self, began: list) -> int:
        """The old server never accepted a write: stop it and let the new one go on."""
        code = 1
        for name in reversed(began):
            try:
                if name == self.OPEN:
                    self.mac("docker", "update", "--restart=no", self.src["backend"])
                    self.mac("docker", "stop", self.src["backend"])
                elif name not in ("precopy", "copy"):
                    getattr(self, "undo_" + name)()
                self.log("undone", step=name)
            except Exception as exc:
                code = 2
                self.log("undo_failed", step=name, error=f"{type(exc).__name__}: {exc}")
                if name in (self.OPEN, "exchange"):
                    break  # never start a second writer
        self.log("result", result="되돌리기 실패, 새 서버를 계속 씀" if code == 1 else "되돌리기 중단. 확인 필요", code=code, final=True)
        self.notify("이전 서버로 되돌리지 못했습니다. " + ("새 서버를 그대로 씁니다." if code == 1 else "서버가 멈춰 있을 수 있어 확인이 필요합니다."))
        return code


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("command", choices=("check", "precopy", "apply", "launch"))
    parser.add_argument("--mode", choices=("precopy", "apply"), default="precopy")
    parser.add_argument("--run", required=True)
    parser.add_argument("--config", type=Path, action="append", required=True)
    args = parser.parse_args()
    cfg = {}
    for path in args.config:
        cfg.update(json.loads(path.read_text(encoding="utf-8")))
    this = Failback(cfg, args.run)
    if args.command != "launch":
        return getattr(this, args.command)()
    label, log = f"{cfg['label']}-failback-{args.mode}-{args.run}", this.b / f"failback-{args.mode}.log"
    config, plist = this.b / "failback-config.json", this.b / f"{label}.plist"
    config.write_text(json.dumps(cfg, ensure_ascii=False), encoding="utf-8")
    plist.write_bytes(plistlib.dumps(job(label, cfg, [cfg["mac_python"], str(HERE / "failback.py"), args.mode, "--run", args.run, "--config", str(config)], log)))
    subprocess.run(["launchctl", "bootout", f"{this.gui}/{label}"], capture_output=True)
    subprocess.run(["launchctl", "bootstrap", this.gui, str(plist)], check=True)
    print(json.dumps({"label": label, "log": str(log), "journal": str(this.journal)}))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
