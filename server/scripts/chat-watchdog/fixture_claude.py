#!/usr/bin/env python3
import json
import os
import pathlib
import signal
import sys
if "--version" in sys.argv:
    print("2.1.0 (Claude Code)")
    sys.exit(0)
if "--help" in sys.argv:
    sys.exit(0)
prompt = json.loads(sys.stdin.readline())["message"]["content"][0]["text"]
task = os.environ["MULTICA_TASK_ID"]
state = pathlib.Path("/fixture/provider-state")
state.mkdir(exist_ok=True)
if "NEX4205_INPUT_TWO" in prompt and not (state / "first-input-two").exists():
    (state / "first-input-two").write_text(f"{task} {os.getpid()}\n")
    signal.pause()
    sys.exit(143)
if "NEX4205_INPUT_TWO" in prompt and (state / "first-input-two").read_text().split()[0] == task:
    sys.exit(143)
if "NEX4215_FOLLOWUP" in prompt:
    _, header, message = prompt.partition("User message:\n")
    inputs = [line.strip() for line in message.splitlines() if line.strip()]
    both = bool(header) and inputs[:2] == ["NEX4205_INPUT_TWO", "NEX4215_FOLLOWUP"]
    (state / "followup.json").write_text(json.dumps(dict(task=task, both_pending_inputs=both)))
    answer = "NEX4215_ANSWER_BOTH" if both else "NEX4215_ANSWER_FOLLOWUP_ONLY"
else:
    answer = "NEX4205_ANSWER_TWO" if "NEX4205_INPUT_TWO" in prompt else "NEX4205_ANSWER_ONE"
print(json.dumps({"type": "result", "subtype": "success", "is_error": False,
                  "session_id": "fixture-" + task, "result": answer}), flush=True)
