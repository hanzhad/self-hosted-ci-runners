import pathlib
import re
import unittest

ROOT = pathlib.Path(__file__).resolve().parents[1]
COMPOSE_PATH = ROOT / "docker-compose.yml"


def extract_service_block(text: str, service_name: str) -> str:
    """Return the indented YAML block for a service under services:."""
    lines = text.splitlines()
    in_services = False
    start = None
    for idx, line in enumerate(lines):
        if re.match(r"^services:\s*$", line):
            in_services = True
            continue
        if in_services and re.match(r"^\S", line):
            if start is not None:
                return "\n".join(lines[start:idx])
            break
        if in_services and re.match(rf"^  {re.escape(service_name)}:\s*$", line):
            start = idx + 1
            continue
        if start is not None and re.match(r"^  [A-Za-z0-9_-]+:\s*$", line):
            return "\n".join(lines[start:idx])
    if start is not None:
        return "\n".join(lines[start:])
    raise AssertionError(f"service {service_name!r} not found in docker-compose.yml")


def extract_section(service_block: str, key: str) -> str:
    """Return the indented YAML block for a key inside a 4-space-indented service."""
    lines = service_block.splitlines()
    start = None
    for idx, line in enumerate(lines):
        if re.match(rf"^    {re.escape(key)}:\s*$", line):
            start = idx + 1
            continue
        if start is not None and re.match(r"^    [A-Za-z0-9_-]+:", line):
            return "\n".join(lines[start:idx])
    if start is not None:
        return "\n".join(lines[start:])
    return ""


class ComposeRuntimeBindTest(unittest.TestCase):
    def setUp(self):
        self.assertTrue(COMPOSE_PATH.is_file(), f"missing {COMPOSE_PATH}")
        self.compose_text = COMPOSE_PATH.read_text(encoding="utf-8")
        self.orchestrator = extract_service_block(self.compose_text, "orchestrator")
        self.egress = extract_service_block(self.compose_text, "egress")
        self.registry = extract_service_block(self.compose_text, "registry")

    def test_orchestrator_has_no_tmpfs_mount_for_run_ci_runners(self):
        tmpfs_block = extract_section(self.orchestrator, "tmpfs")
        self.assertNotIn(
            "/run/ci-runners",
            tmpfs_block,
            "orchestrator must not mount /run/ci-runners as an anonymous tmpfs",
        )

    def test_orchestrator_uses_long_syntax_bind_mount_for_run_ci_runners(self):
        volumes_block = extract_section(self.orchestrator, "volumes")
        self.assertTrue(volumes_block, "orchestrator must define volumes:")

        entry_pattern = re.compile(
            r"^\s*-\s+type:\s*bind\s*$"
            r"(?P<body>(?:\n(?!\s*-\s).*)*)",
            re.MULTILINE,
        )
        matching_entries = [
            m.group("body")
            for m in entry_pattern.finditer(volumes_block)
            if re.search(r"^\s+target:\s*/run/ci-runners\s*$", m.group("body"), re.MULTILINE)
        ]
        self.assertEqual(
            len(matching_entries),
            1,
            f"expected exactly one long-syntax bind mount targeting /run/ci-runners, got {len(matching_entries)}",
        )
        body = matching_entries[0]
        self.assertRegex(
            body,
            r"(?m)^\s+source:\s*\$\{CI_RUNNERS_RUN_DIR:-/run/ci-runners\}\s*$",
            "bind mount source must default to /run/ci-runners via CI_RUNNERS_RUN_DIR",
        )
        self.assertRegex(
            body,
            r"(?m)^\s+bind:\s*\n\s+create_host_path:\s*false\s*$",
            "bind mount must set bind.create_host_path: false",
        )

    def test_run_ci_runners_not_mounted_in_egress_or_registry(self):
        self.assertNotIn("/run/ci-runners", self.egress)
        self.assertNotIn("/run/ci-runners", self.registry)


if __name__ == "__main__":
    unittest.main()

