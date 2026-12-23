import importlib.util
import pathlib
import subprocess
import unittest

ROOT = pathlib.Path(__file__).resolve().parents[1]
SCAN_PATH = ROOT / "scripts" / "scan.py"


class SmokeTest(unittest.TestCase):
    def test_scan_script_loads(self):
        self.assertTrue(SCAN_PATH.is_file(), "scripts/scan.py missing")
        spec = importlib.util.spec_from_file_location("scan", SCAN_PATH)
        mod = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(mod)
        for attr in ("categories", "scan_tree", "scan_history"):
            self.assertTrue(callable(getattr(mod, attr, None)), f"missing {attr}")
        self.assertEqual(mod.OWN_REPO, "hanzhad/self-hosted-ci-runners")

    def test_legacy_v1_tests_removed(self):
        for rel in (
            "tests/lib-parallel.sh",
            "tests/test-ci-runner-cli-status.sh",
            "tests/test-ci-runner-gate-scheduler.sh",
        ):
            self.assertFalse(
                (ROOT / rel).exists(),
                f"legacy v1 test still exists: {rel}",
            )

    def test_legacy_v1_runtime_removed(self):
        for rel in (
            "ci-runner.sh",
            "gate",
            "Dockerfile",
            "entrypoint.sh",
            "status.v2.schema.json",
            "seed.sh",
            "seed.list",
            "autolink-node.sh",
            "cache-cap.sh",
            "ci-runner-cgroup.js",
            "job-completed.sh",
            "scrub-git.sh",
            "workflow-blockers.awk",
            "workflow-switch.awk",
        ):
            self.assertFalse(
                (ROOT / rel).exists(),
                f"legacy v1 runtime path still exists: {rel}",
            )

    def test_verify_go_sh(self):
        proc = subprocess.run(
            ["bash", "tests/test-verify-go-sh.sh"],
            cwd=ROOT,
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)


if __name__ == "__main__":
    unittest.main()
