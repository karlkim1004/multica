"""Run the v5 watchdog in the disposable Linux daemon container."""

import argparse
import os
from pathlib import Path
import sys


def match_fixture(task, rows):
    task_id, pid_text = Path("/fixture/provider-state/first-input-two").read_text().split()
    pid = int(pid_text)
    command = Path(f"/proc/{pid}/cmdline").read_bytes().split(b"\0")
    if (task_id != task["id"] or rows[pid]["parent"] != 1
            or b"/fixture/bin/claude" not in command
            or b"MULTICA_TASK_ID=" + task_id.encode() not in
               Path(f"/proc/{pid}/environ").read_bytes().split(b"\0")):
        raise RuntimeError("fixture process identity mismatch")
    return pid


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("agent_id")
    parser.add_argument("session_id")
    args = parser.parse_args()
    if os.environ.get("MULTICA_SERVER_URL") != "http://server:8080":
        parser.error("requires the isolated server container")
    if not Path("/proc/1/comm").read_text().strip() == "multica":
        parser.error("run this entry point inside the isolated daemon container")

    import watchdog

    watchdog.BASE = Path("/fixture/watchdog")
    (watchdog.BASE / "state").mkdir(parents=True, exist_ok=True)
    watchdog.AGENT = args.agent_id
    watchdog.SESSION = args.session_id
    watchdog.CLI = "/fixture/bin/multica"
    watchdog.CLI_PREFIX = watchdog.SNAPSHOT_PREFIX = [watchdog.CLI]
    watchdog.DAEMON_LOG = watchdog.BASE / "fixture-daemon.log"
    watchdog.host_resources = lambda: {}
    watchdog.watchdog_endpoint = lambda: "http://server:8080"
    watchdog.match = match_fixture
    watchdog.notify = lambda message: watchdog.log("notification_fixture", message=message)
    sys.argv = [sys.argv[0], "--apply"]
    watchdog.main()
