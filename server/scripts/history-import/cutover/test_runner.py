"""Rules of the cutover runner that need no server. The steps themselves: runner_rehearsal*.py."""
import json
import os
import shutil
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
        self.assertIn('grep -qxF "MULTICA_PGDATA_VOLUME=${PROJECT}_pgdata_mig" "$COMPOSE_ENV_FILE"', commands[0])

    def test_rollback_discards_bot_changes_without_calling_stopped_backend(self):
        self.runner.save("target-agents-before.json", [{"id": BOT}])
        self.runner.listing = lambda *_: self.fail("rollback contacted stopped backend")
        self.runner.undo_swap = lambda: self.undone.append("swap")
        self.runner.undo_source_stop = lambda: self.undone.append("source_stop")
        self.journal(("begin", "source_stop"), ("begin", "swap"), ("begin", "bots"),
                     ("begin", "open"))
        self.runner.log("opened")
        self.runner.log("reclosed")
        self.assertEqual(self.runner.rollback(), 1)
        self.assertEqual(self.undone, ["swap", "source_stop"])
        self.assertTrue(any(row["event"] == "rolled_back" for row in self.runner.rows()))

    def test_freeze_restores_selected_env_byte_for_byte(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            selected = root / ".env.sub"
            selected.write_bytes(b"BACKEND_PORT=18100\n# no final newline")
            (root / ".env").write_bytes(b"unused baseline")
            compose = root / "docker-compose.selfhost.yml"
            compose.touch()
            tools = root / "bin"
            tools.mkdir()
            for command, code in (("docker", 1), ("curl", 0)):
                stub = tools / command
                stub.write_text(f"#!/bin/bash\nexit {code}\n")
                stub.chmod(0o700)
            self.runner.tool = lambda _: ""
            self.runner.srv = lambda script, **kwargs: subprocess.run(
                ["bash", "-euo", "pipefail", "-c", script],
                env={"DIR": tmp, "B": tmp, "WORK": tmp, "STAGE": "synthetic-db",
                     "COMPOSE_ENV_FILE": str(selected), "PATH": f"{tools}:/usr/bin:/bin"},
                check=True,
            )
            original = selected.read_bytes()
            self.runner.do_freeze()
            selected.write_bytes(b"temporary changes\n")
            self.runner.undo_freeze()
            self.assertEqual(selected.read_bytes(), original)
            self.assertEqual((root / ".env").read_bytes(), b"unused baseline")

    def test_abort_reads_the_selected_env_file(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / ".env").touch()
            (root / ".env.sub").write_text("MULTICA_PGDATA_VOLUME=isolated-test_pgdata_mig\n")
            (root / "images.yml").write_text("services: {}\n")
            (root / "mkdir").symlink_to("/bin/mkdir")
            for name in ("grep", "sed", "tail"):
                (root / name).symlink_to(shutil.which(name))
            result = subprocess.run(
                ["bash", str(HERE / "cutover.sh"), "abort"],
                env={"DIR": tmp, "WORK": tmp, "PROJECT": "isolated-test",
                     "COMPOSE_ENV_FILE": ".env.sub", "PATH": tmp},
                executable="/bin/bash", capture_output=True, text=True,
            )
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("already swapped; use revert", result.stderr)

    def test_service_already_on_named_volumes_is_not_taken_for_swapped(self):
        """Production names its volumes in the environment file before any cutover."""
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            env = root / ".env.sub"
            env.write_text("A=1\nMULTICA_PGDATA_VOLUME=live_pg\nMULTICA_UPLOADS_VOLUME=live_up\n")
            (root / "images.yml").write_text("services: {}\n")
            docker = root / "docker"
            docker.write_text(
                "#!/bin/bash\n"
                'case "$*" in\n'
                '  "inspect named-test-postgres-1 "*".Mounts"*) sed -n "s/^MULTICA_PGDATA_VOLUME=//p" "$DIR/.env.sub";;\n'
                '  "inspect named-test-backend-1 "*".Mounts"*) sed -n "s/^MULTICA_UPLOADS_VOLUME=//p" "$DIR/.env.sub";;\n'
                '  *".Config.Env"*) printf "POSTGRES_USER=u\\nPOSTGRES_DB=d\\n";;\n'
                '  *" port backend 8080") echo 127.0.0.1:1;;\n'
                'esac\n')
            (root / "curl").write_text("#!/bin/sh\n")
            for name in ("docker", "curl"):
                (root / name).chmod(0o700)
            for name in ("before.txt", "before-files.txt"):
                (root / name).touch()

            def step(verb):
                return subprocess.run(
                    ["bash", str(HERE / "cutover.sh"), verb], capture_output=True, text=True,
                    env={"DIR": tmp, "WORK": tmp, "PROJECT": "named-test",
                         "COMPOSE_ENV_FILE": ".env.sub", "PATH": f"{tmp}:{os.environ['PATH']}"})

            before = env.read_text()
            result = step("abort")
            self.assertEqual(result.returncode, 0, result.stderr)
            (root / "env.orig").write_text(before)
            env.write_text("A=1\nMULTICA_PGDATA_VOLUME=named-test_pgdata_mig\n"
                           "MULTICA_UPLOADS_VOLUME=named-test_uploads_mig\n")
            result = step("revert")
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(env.read_text(), before)

    def test_precheck_pins_frontend_to_loopback_for_open_and_revert(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            docker = root / "docker"
            docker.write_text(
                "#!/bin/bash\n"
                'case "$1 $2 $*" in\n'
                '  "inspect port-test-postgres-1 "*".Mounts"*) echo port-test_pgdata;;\n'
                '  "inspect port-test-backend-1 "*".Mounts"*) echo port-test_backend_uploads;;\n'
                '  "inspect nex4149-postgres "*) exit 1;;\n'
                '  "volume inspect "*) exit 1;;\n'
                '  *".Config.Image"*) echo local/synthetic:current;;\n'
                '  *) echo synthetic-image-id;;\n'
                'esac\n'
            )
            docker.chmod(0o700)
            result = subprocess.run(
                ["bash", str(HERE / "cutover.sh"), "precheck"],
                env={"DIR": tmp, "WORK": tmp, "PROJECT": "port-test",
                     "PATH": f"{tmp}:/usr/bin:/bin", "MIN_FREE_GB": "0",
                     "TARGET_FRONTEND_IMAGE": "local/synthetic:next",
                     "EXPECT_TAG": "current", "SCREEN_FRONTEND_PORT": "23100"},
                capture_output=True, text=True,
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn('ports: !override\n      - "127.0.0.1:23100:3000"',
                          (root / "images.yml").read_text())
            self.assertNotIn("ports:", (root / "images-next.yml").read_text())

    def test_gate_rejects_a_missing_old_signing_configuration(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            docker = root / "docker"
            docker.write_text(
                '#!/bin/bash\n'
                'case "$1 $2" in\n'
                '  "inspect old") exit 1;;\n'
                '  "inspect new") echo JWT_SECRET=synthetic;;\n'
                '  "exec database") echo 0;;\n'
                'esac\n'
            )
            curl = root / "curl"
            curl.write_text("#!/bin/bash\necho '{\"allow_signup\":false}'\n")
            for stub in (docker, curl):
                stub.chmod(0o700)
            result = subprocess.run(
                ["sh", str(HERE / "cutover_check.sh"), "database", "http://unused",
                 "2000-01-01T00:00:00Z", "old", "new"],
                env={"PATH": f"{tmp}:/usr/bin:/bin"}, capture_output=True, text=True,
            )
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("FAIL backend configuration", result.stdout)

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
        self.runner.c.update(inputs_sha256={}, srv_needs={}, previous_dumps=[])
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
        self.assertIn('then echo "already swapped; use revert" >&2; exit 1; fi', captured[0])
        self.assertIn("missing $k in $COMPOSE_ENV_FILE", captured[0])


if __name__ == "__main__":
    unittest.main()
