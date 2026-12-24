#!/usr/bin/env python3
"""External Mac-side health monitor for the self-host cutover target."""
import argparse
import json
import os
import pathlib
import shlex
import subprocess
import sys
import urllib.error
import urllib.parse
import urllib.request


def probe_http(url, timeout):
    request = urllib.request.Request(url, headers={"User-Agent": "NEX-4411-healthwatch/1"})
    try:
        with urllib.request.urlopen(request, timeout=timeout) as response:
            return 200 <= response.status < 400
    except (OSError, urllib.error.URLError):
        return False


def probe_ssh(host, command, timeout):
    try:
        result = subprocess.run(
            ["ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=5", host, command],
            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=timeout, check=False,
        )
        return result.returncode == 0
    except (OSError, subprocess.TimeoutExpired):
        return False


def send_alert(config, message):
    if config.get("notify_file"):
        path = pathlib.Path(config["notify_file"])
        path.parent.mkdir(parents=True, exist_ok=True)
        with path.open("a", encoding="utf-8") as output:
            output.write(message + "\n")
        return
    telegram_file = config.get("telegram_env_file", "")
    if telegram_file:
        values = {}
        for line in pathlib.Path(telegram_file).read_text(encoding="utf-8").splitlines():
            key, _, value = line.strip().partition("=")
            if key:
                values[key] = value.strip().strip("\"'")
        token = values.get("NEXAI_TELEGRAM_TOKEN")
        chat = values.get("NEXAI_TELEGRAM_CHAT_ID")
        if not token or not chat:
            raise RuntimeError("notification settings are unavailable")
        data = urllib.parse.urlencode(
            {"chat_id": chat, "text": message, "disable_notification": "false"}
        ).encode("utf-8")
        request = urllib.request.Request(
            "https://api.telegram.org/bot" + token + "/sendMessage", data=data
        )
        with urllib.request.urlopen(request, timeout=10):
            return
    url = config.get("notify_url", "")
    if not url:
        raise RuntimeError("configure telegram_env_file or notify_url for delivery; notify_file is test-only")
    headers = {"Content-Type": "application/json"}
    env_name = config.get("notify_header_env", "")
    header_name = config.get("notify_header_name", "")
    if env_name and header_name:
        value = os.environ.get(env_name)
        if not value:
            raise RuntimeError("notification credential environment variable is unavailable")
        headers[header_name] = value
    data = json.dumps({"text": message}).encode("utf-8")
    request = urllib.request.Request(url, data=data, headers=headers, method="POST")
    with urllib.request.urlopen(request, timeout=10):
        pass


def check(config, state_path):
    timeout = int(config.get("timeout_seconds", 5))
    host = config["ssh_host"]
    checks = {
        "backend": lambda: probe_ssh(
            host, "curl --fail --silent --show-error --max-time 4 "
            + shlex.quote(config["backend_ready_url"]), timeout
        ),
        "database": lambda: probe_ssh(
            host, "docker exec multica-postgres-1 pg_isready -q", timeout
        ),
        "daemon": lambda: probe_ssh(
            host, "systemctl is-active --quiet nex4078-pilot.service", timeout
        ),
        "screen_443": lambda: probe_http(config["screen_url"], timeout),
    }
    failed = sorted(name for name, probe in checks.items() if not probe())
    try:
        previous = json.loads(state_path.read_text(encoding="utf-8"))
    except (OSError, ValueError):
        previous = {"alerted": []}
    current = set(failed)
    new_failures = sorted(current - set(previous.get("alerted", [])))
    if new_failures:
        send_alert(config, "[NEX-4411 자체 서버 장애] 확인 실패: " + ", ".join(new_failures))
    state_path.parent.mkdir(parents=True, exist_ok=True)
    tmp = state_path.with_suffix(state_path.suffix + ".tmp")
    tmp.write_text(json.dumps({"alerted": failed}, ensure_ascii=False), encoding="utf-8")
    os.replace(tmp, state_path)
    print("failed=" + (",".join(failed) if failed else "none"))
    return 1 if failed else 0


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--config", required=True)
    parser.add_argument("--state", required=True)
    args = parser.parse_args()
    try:
        config = json.loads(pathlib.Path(args.config).read_text(encoding="utf-8"))
        return check(config, pathlib.Path(args.state))
    except Exception as exc:
        print("healthwatch error: " + type(exc).__name__, file=sys.stderr)
        return 2


if __name__ == "__main__":
    raise SystemExit(main())
