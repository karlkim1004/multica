"""Rules of the cutover runner that need no server. The steps themselves: runner_rehearsal*.py."""
import json
import subprocess
import tempfile
import unittest
from pathlib import Path

from runner import HERE, PRIVATE, Runner, rewrite

CONFIG = json.loads((HERE / "production.json").read_text(encoding="utf-8"))
OLD, NEW = CONFIG["source"]["workspace"], CONFIG["target_workspace"]
BOT, NEXT = "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"


class RunnerTest(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.runner = Runner({**CONFIG, "mac_home": folder.name, "notify_file": folder.name + "/notices"}, "t1")
        self.runner.guard_off = lambda: None
        self.undone = []
        self.runner.b.mkdir(parents=True)

    def journal(self, *events):
        for event, step in events:
            self.runner.log(event, step=step)

    def test_rewrite_keeps_folder_names(self):
        text = f"WS='{OLD}' BOT='{BOT}' DIR='/work/{OLD}/x'"
        self.assertEqual(rewrite(text, {BOT: NEXT}, (OLD, NEW)), f"WS='{NEW}' BOT='{NEXT}' DIR='/work/{OLD}/x'")

    def test_undo_runs_backwards_and_resumes(self):
        for name in Runner.BEFORE:
            setattr(self.runner, "undo_" + name, lambda name=name: self.undone.append(name))
        self.journal(("begin", "ship"), ("done", "ship"), ("begin", "jobs_off"), ("done", "jobs_off"), ("begin", "pause"), ("undone", "pause"))
        self.assertEqual(self.runner.undo_all(), 1)
        self.assertEqual(self.undone, ["jobs_off", "ship"])

    def test_failed_undo_stops_and_is_not_final(self):
        def broken():
            raise RuntimeError("x")
        self.runner.undo_jobs_off = broken
        self.runner.undo_ship = lambda: self.undone.append("ship")
        self.journal(("begin", "ship"), ("begin", "jobs_off"))
        self.assertEqual(self.runner.undo_all(), 2)
        self.assertEqual(self.undone, [])
        self.assertFalse(self.runner.finished())

    def test_rollback_is_refused_once_open(self):
        self.runner.undo_all = lambda: self.fail("undone after opening")
        self.journal(("begin", "open"))
        self.runner.log("opened")
        self.assertEqual(self.runner.rollback(), 4)

    def test_undo_swap_checks_selected_compose_env_file(self):
        self.runner.c["compose_env_file"] = ".env.sub"
        commands = []
        self.runner.srv = lambda script, **kwargs: commands.append(script)
        self.runner.undo_swap()
        self.assertIn('env_file=${COMPOSE_ENV_FILE:-$DIR/.env}', commands[0])
        self.assertIn('"$DIR/$env_file"', commands[0])
        self.assertIn('grep -q "^MULTICA_PGDATA_VOLUME=" "$env_file"', commands[0])

    def test_undo_bots_restores_changed_target_agent_fields(self):
        old = {"id": BOT, "runtime_id": "old-runtime", "model": "old-model", "thinking_level": "medium",
               "max_concurrent_tasks": 4, "instructions": "old instructions"}
        self.runner.save("target-agents-before.json", [old])
        ports = []
        self.runner.listing = lambda *_: (ports.append(self.runner.port) or
                                         [{**old, "runtime_id": "new-runtime", "model": "new-model", "max_concurrent_tasks": 1}])
        calls = []
        self.runner.target = lambda *args: calls.append(args)
        self.runner.undo_bots()
        self.assertEqual(ports, [self.runner.c["verify_port"]])
        self.assertIsNone(self.runner.port)
        self.assertEqual(len(calls), 1)
        self.assertIn(("--runtime-id", "old-runtime"), list(zip(calls[0], calls[0][1:])))
        self.assertIn(("--model", "old-model"), list(zip(calls[0], calls[0][1:])))
        self.assertIn(("--max-concurrent-tasks", "4"), list(zip(calls[0], calls[0][1:])))

    def test_undo_bots_precedes_mac_config_restore(self):
        self.assertLess(Runner.BEFORE.index("mac_config"), Runner.BEFORE.index("bots"))

    def test_every_lost_row_must_be_explained(self):
        built = {"attachment_404_exceptions": 1, "identity_exceptions": {}, "planned": {"issue": 2, "attachment": 3},
                 "source": {"issue": 2, "attachment": 4}, "not_migrated_columns": {}, "attachment_other_workspaces": 0}
        self.runner.judge_build(built, 1)
        for change in ({"source": {"issue": 3, "attachment": 4}}, {"not_migrated_columns": {"issue": {"new": 1}}}, {"attachment_404_exceptions": 2}):
            with self.assertRaises(RuntimeError):
                self.runner.judge_build({**built, **change}, 1)

    def test_lists_must_be_consistent(self):
        good = {"jobs": {"stop": ["a"], "pause": ["b"], "keep": []}, "autopilots": {BOT: "create", NEXT: BOT}}
        self.runner.c.update(good)
        self.runner.check_config()
        for change in ({"jobs": {"stop": ["a"], "pause": ["a"], "keep": []}}, {"autopilots": {BOT: "later"}}):
            self.runner.c.update({**good, **change})
            with self.assertRaises(RuntimeError):
                self.runner.check_config()

    def test_production_config(self):
        self.assertFalse(set(PRIVATE) & set(CONFIG))  # this repository is public
        self.assertEqual((CONFIG["fail_at"], CONFIG["notify_file"], CONFIG["limit_seconds"]), ("", "", 3600))
        self.assertEqual((CONFIG["project"], CONFIG["compose_env_file"], CONFIG["backend_port"], CONFIG["frontend_port"]),
                         ("multica-sub", ".env.sub", 8100, 3100))
        self.assertEqual(CONFIG["expect_tag"], "nex4591-2b77c933")
        self.assertEqual(CONFIG["expect_frontend_tag"], "nex4732-b49b3cec")
        self.assertEqual(CONFIG["expect_current_frontend_tag"], "nex4474-71be752d")
        self.assertEqual(CONFIG["cutover_frontend_image"], "local/nexai-web:nex4732-b49b3cec")
        self.assertIn("docker-compose.sub-web-nex4732-b49b3cec.yml", CONFIG["compose_files"])
        self.assertEqual(CONFIG["compose_files"][-2], "docker-compose.sub-backend-nex4591-2b77c933.yml")
        self.assertEqual(CONFIG["compose_files"][-1], "docker-compose.sub-web-nex4732-b49b3cec.yml")
        self.assertIn("multica-sub-daemon.service", CONFIG["srv_units"])
        for name in Runner.BEFORE + Runner.AFTER:
            self.assertTrue(callable(getattr(Runner, "do_" + name)))

    def test_server_preflight_checks_aido_api_without_printing_values(self):
        self.runner.c.update(inputs_sha256={}, srv_needs={})
        captured = []

        def check_script(script, **kwargs):
            result = subprocess.run(["bash", "-n"], input=script, text=True, capture_output=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            captured.append(script)
            return "__PILOT_ABSENT__" + self.runner.c["pilot"]["args"]

        self.runner.srv = check_script
        self.runner.check_server()
        self.assertEqual(len(captured), 1)
        self.assertIn('"${aido_api%/}/health"', captured[0])
        self.assertIn("AIDO_API_URL health is unavailable", captured[0])
        self.assertIn("missing $k in $COMPOSE_ENV_FILE", captured[0])


if __name__ == "__main__":
    unittest.main()
