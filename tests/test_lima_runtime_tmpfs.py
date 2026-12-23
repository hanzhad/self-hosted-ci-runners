import pathlib
import unittest

ROOT = pathlib.Path(__file__).resolve().parents[1]
LIMA_TEMPLATES = (
    ROOT / "lima" / "ci-runners-kata-vz.yaml",
    ROOT / "lima" / "ci-runners-sysbox.yaml",
)


class LimaRuntimeTmpfsTest(unittest.TestCase):
    def test_lima_templates_disable_host_mounts_and_configure_runtime_tmpfs(self):
        for template in LIMA_TEMPLATES:
            with self.subTest(template=template.name):
                self.assertTrue(template.is_file(), f"missing {template}")
                text = template.read_text(encoding="utf-8")

                self.assertIn("mounts: []", text)
                self.assertIn("uid=65532", text)
                self.assertIn("gid=65532", text)
                self.assertIn("mode=0755", text)
                self.assertIn("noexec", text)
                self.assertIn("size=16m", text)
                self.assertIn("/etc/fstab", text)
                self.assertIn("remount", text)
                self.assertIn(r"run-ci\x2drunners.mount", text)
                self.assertIn("docker.service", text)


if __name__ == "__main__":
    unittest.main()