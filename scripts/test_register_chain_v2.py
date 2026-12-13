import json
from pathlib import Path
import subprocess
import sys
from tempfile import TemporaryDirectory
import unittest


SCRIPT = Path(__file__).with_name("register_chain_v2.py")
ISSUE = "https://github.com/example/repo/issues/192"


class RegisterChainTest(unittest.TestCase):
    def setUp(self):
        self.steps = json.loads(SCRIPT.with_name("chain_v2_template.json").read_text(encoding="utf-8"))
        self.settings = {name: {"agent": "codex"} for name in self.steps if name != "publish"}

    def render(self, *args, expected_code=0):
        with TemporaryDirectory() as directory:
            path = Path(directory) / "steps.json"
            path.write_text(json.dumps(self.settings), encoding="utf-8")
            result = subprocess.run([
                sys.executable, str(SCRIPT), ISSUE, "--host", "worker",
                "--workdir", "/work", "--repo-path", "/repo", "--base-ref", "main",
                "--branch", "trial", "--trial", "1", "--step-settings", str(path),
                "--render-only", *args,
            ], capture_output=True, encoding="utf-8")
        self.assertEqual(result.returncode, expected_code, result.stderr)
        return result

    def test_legacy_output(self):
        for name in self.settings:
            step = self.steps[name]
            step["title"] = "example/repo#192 " + step["title"]
            step["instructions"] = f"Issue: {ISSUE}\n" + step["instructions"].replace("$repo", "example/repo")
            step["acceptance_criteria"] = step["acceptance_criteria"].replace("$issue", ISSUE)
            step["agent"] = "codex"
        expected = {
            "definition_version": 2,
            "request_id": "v2:example/repo#192:example/repo:1",
            "title": "example/repo#192",
            "scope": "example/repo",
            "publish_repo": "example/repo",
            "reuse_verdict_on_same_head": True,
            "start": "design",
            "max_rounds": 3,
            "workspace": {
                "host": "worker", "workdir": "/work",
                "worktree_spec": {"repo_path": "/repo", "base_ref": "main", "branch": "trial"},
            },
            "steps": self.steps,
        }
        self.assertEqual(self.render().stdout, json.dumps(expected, ensure_ascii=False, indent=2) + "\n")

    def test_per_step_effort(self):
        expected = {"design": "high", "implement": "xhigh", "fix": "high"}
        for name, effort in expected.items():
            self.settings[name]["effort"] = effort
        self.settings["review"]["effort"] = ""
        steps = json.loads(self.render().stdout)["steps"]
        self.assertEqual({k: v["effort"] for k, v in steps.items() if "effort" in v}, expected)

    def test_state_checks(self):
        names = ("implement", "review", "fix")
        for name in names:
            self.settings[name]["effort"] = "high"
        steps = json.loads(self.render("--state-checks", "--base-sha", "a" * 40).stdout)["steps"]
        for name in names:
            self.assertEqual(steps[name]["effort"], "high")
            self.assertTrue(steps[name]["state_checks"])

    def test_non_string_effort(self):
        for value in (123, None, True, [], {}):
            with self.subTest(value=value):
                self.settings["design"]["effort"] = value
                self.assertIn("effort", self.render(expected_code=2).stderr)

    def test_server_validates_effort(self):
        self.settings["design"]["effort"] = "bogus"
        self.settings["review"] = {"agent": "agy", "effort": "high"}
        steps = json.loads(self.render().stdout)["steps"]
        self.assertEqual(steps["design"]["effort"], "bogus")
        self.assertEqual(steps["review"]["effort"], "high")
