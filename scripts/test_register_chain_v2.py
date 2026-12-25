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
        self.pr_body = self.steps.pop("pr_body_instructions")
        self.convergence = self.steps.pop("convergence_instructions")
        self.settings = {name: {"agent": "codex"} for name in self.steps if name != "publish"}

    def render(self, *args, expected_code=0, location=("--workdir", "/work")):
        with TemporaryDirectory() as directory:
            path = Path(directory) / "steps.json"
            path.write_text(json.dumps(self.settings), encoding="utf-8")
            result = subprocess.run([
                sys.executable, str(SCRIPT), ISSUE, "--host", "worker",
                *location, "--repo-path", "/repo", "--base-ref", "main",
                "--branch", "trial", "--trial", "1", "--step-settings", str(path),
                "--render-only", *args,
            ], capture_output=True, encoding="utf-8")
        self.assertEqual(result.returncode, expected_code, result.stderr)
        return result

    def test_legacy_output(self):
        for name, text in self.pr_body.items():
            self.steps[name]["instructions"] += " " + text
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
            "stop_on_unchanged_fix": True,
            "start": "design",
            "max_rounds": 3,
            "workspace": {
                "host": "worker", "workdir": "/work",
                "worktree_spec": {"repo_path": "/repo", "base_ref": "main", "branch": "trial"},
            },
            "steps": self.steps,
        }
        self.assertEqual(self.render().stdout, json.dumps(expected, ensure_ascii=False, indent=2) + "\n")

    def test_approval_options(self):
        plain = json.loads(self.render().stdout)["steps"]
        self.assertNotIn("publish_approval", plain)
        self.assertNotIn("design_approval", plain)
        steps = json.loads(self.render("--approve-design", "--approve-publish").stdout)["steps"]
        for gate in ("design_approval", "publish_approval"):
            self.assertEqual(steps[gate], {"action": "approval"})
        for name in ("design_fix", "design_review", "fix", "review"):
            self.assertIn("{{approval.comment}}", steps[name]["instructions"])

    def test_convergence_guard(self):
        plain = self.render().stdout
        self.assertEqual(self.render("--convergence-guard", "off").stdout, plain)
        self.assertNotIn("finding_ids", plain)
        for mode in ("record", "stop"):
            for args in ((), ("--state-checks", "--base-sha", "a" * 40)):
                with self.subTest(mode=mode, args=args):
                    definition = json.loads(self.render("--convergence-guard", mode, *args).stdout)
                    self.assertEqual(definition["convergence_guard"], {"mode": mode})
                    self.assertNotIn("convergence_instructions", definition["steps"])
                    review = definition["steps"]["review"]["instructions"]
                    for text in (self.convergence["review"], "{{prev_review.finding_ids}}", "## Finding IDs"):
                        self.assertIn(text, review)

    def test_predicted_paths(self):
        self.assertNotIn("predicted_paths", json.loads(self.render().stdout))
        with TemporaryDirectory() as directory:
            path = Path(directory) / "paths.json"
            path.write_text('["a.go", "docs/**"]', encoding="utf-8")
            definition = json.loads(self.render("--predicted-paths", str(path)).stdout)
            self.assertEqual(definition["predicted_paths"], ["a.go", "docs/**"])
            for name in ("design", "design_fix"):
                self.assertIn("predicted-paths.json", definition["steps"][name]["instructions"])
            path.write_text('{"a.go": 1}', encoding="utf-8")
            self.render("--predicted-paths", str(path), expected_code=2)

    def test_managed_worktree(self):
        workspace = json.loads(self.render(location=("--managed-worktree",)).stdout)["workspace"]
        self.assertNotIn("workdir", workspace)
        self.assertTrue(workspace["worktree_spec"]["managed"])
        guarded = self.render("--convergence-guard", "stop", location=("--managed-worktree",))
        self.assertEqual(json.loads(guarded.stdout)["convergence_guard"], {"mode": "stop"})
        self.render("--managed-worktree", expected_code=2)
        self.render(expected_code=2, location=())

    def test_pr_body_instructions(self):
        wanted = {
            "implement": ["## 未達・要判断", "<!-- qf-pr-body-head: pending -->", "replace its marker with pending"],
            "fix": ["'## PR body impact'", "<!-- qf-pr-body-impact run={{run.id}} seq={{step.seq}} -->",
                    "Read the PR comments again", "Do not edit the PR body"],
            "review": ["before writing the verdict file", "<!-- qf-pr-body-head: SHA -->", "## PR body sync",
                       "every *-review.md and *-fix.md",
                       "(owner rulings and qf-pr-body-impact comments alike) only when their authorAssociation "
                       "is OWNER, MEMBER or COLLABORATOR",
                       "still write ok_to_merge", "Do not leave the reviewed SHA in the marker"],
        }
        for args in ((), ("--state-checks", "--base-sha", "a" * 40)):
            with self.subTest(args=args):
                definition = json.loads(self.render(*args).stdout)
                steps = definition["steps"]
                self.assertNotIn("pr_body_instructions", steps)
                self.assertEqual(steps["publish"], {"action": "gh_pr_ready", "require_body_head": True})
                for name, texts in wanted.items():
                    for text in texts:
                        self.assertIn(text, steps[name]["instructions"])
                self.assertNotRegex(steps["review"]["instructions"], r"(?i)fail[^.]*write changes_needed")
                if args:
                    self.assertIn("qf.publish-target/2", steps["implement"]["instructions"])

    def test_change_guard(self):
        guard = {"forbidden_paths": ["a/{{x}}", "go.sum"], "max_diff_lines": 10}
        with TemporaryDirectory() as directory:
            path = Path(directory) / "guard.json"
            path.write_text(json.dumps(guard), encoding="utf-8")
            definition = json.loads(self.render("--change-guard", str(path)).stdout)
            self.assertEqual(definition["change_guard"], guard)
            both = json.loads(self.render("--change-guard", str(path), "--convergence-guard", "stop").stdout)
            self.assertEqual(both["change_guard"], guard)
            self.assertEqual(both["convergence_guard"], {"mode": "stop"})
            for name, step in definition["steps"].items():
                if name == "publish":
                    continue
                guarded = name in ("design", "design_fix", "implement", "fix")
                self.assertEqual("change_guard:" in step["instructions"], guarded, name)
                if guarded:
                    text = step["instructions"].rsplit("Stay within them: ", 1)[1]
                    self.assertNotIn("{{", text)
                    self.assertEqual(json.loads(text), guard)

            # The largest guard the server takes still fits.
            guard = {key: [f"{key}{i:02}".ljust(32, "x") for i in range(64)]
                     for key in ("allowed_paths", "forbidden_paths")}
            path.write_text(json.dumps(guard), encoding="utf-8")
            self.render("--change-guard", str(path))

            for bad in ({}, {"forbidden_paths": ["x" * 40000]}):
                path.write_text(json.dumps(bad), encoding="utf-8")
                self.render("--change-guard", str(path), expected_code=2)

    def test_per_step_effort(self):
        expected = {"design": "high", "implement": "xhigh", "fix": "high"}
        for name, effort in expected.items():
            self.settings[name]["effort"] = effort
        self.settings["review"]["effort"] = ""
        steps = json.loads(self.render().stdout)["steps"]
        self.assertEqual({k: v["effort"] for k, v in steps.items() if "effort" in v}, expected)

    def test_fresh_session(self):
        self.settings["review"]["fresh_session"] = True
        self.settings["design_review"]["fresh_session"] = False
        steps = json.loads(self.render().stdout)["steps"]
        self.assertEqual({k for k, v in steps.items() if "fresh_session" in v}, {"review"})
        self.assertIs(steps["review"]["fresh_session"], True)
        for value in ("true", None, 1):
            with self.subTest(value=value):
                self.settings["review"]["fresh_session"] = value
                self.assertIn("fresh_session", self.render(expected_code=2).stderr)

    def test_fresh_session_other_step(self):
        self.settings["fix"]["fresh_session"] = False
        self.assertIn("fix", self.render(expected_code=2).stderr)

    def test_state_checks(self):
        names = ("implement", "review", "fix")
        for name in names:
            self.settings[name]["effort"] = "high"
        steps = json.loads(self.render("--state-checks", "--base-sha", "a" * 40).stdout)["steps"]
        for name in names:
            self.assertEqual(steps[name]["effort"], "high")
            self.assertTrue(steps[name]["state_checks"])

    def test_preconditions(self):
        self.render("--preconditions", expected_code=2)
        steps = json.loads(self.render("--state-checks", "--preconditions", "--base-sha", "0" * 40).stdout)["steps"]
        self.assertEqual(steps["implement"]["preconditions"], [{"kind": "workdir_repo", "repo": "example/repo"}])
        self.assertEqual(steps["review"]["preconditions"][1]["head_sha"], {"from": "head.latest"})
        self.assertEqual(steps["fix"]["preconditions"][1]["head_sha"], {"from": "verdict.reviewed_commit"})
        self.assertEqual(steps["fix"]["preconditions"][1]["head_sha_scope"], "first_launch")
        self.assertNotIn("preconditions", steps["design"])

    def test_unchanged_fix_instructions(self):
        for args in ((), ("--state-checks", "--base-sha", "a" * 40)):
            with self.subTest(args=args):
                definition = json.loads(self.render(*args).stdout)
                self.assertIs(definition["stop_on_unchanged_fix"], True)
                fix = definition["steps"]["fix"]
                self.assertIn("qf-fix-outcome: no_change", fix["instructions"])
                self.assertIn("leave the workdir clean at {{verdict.reviewed_commit}}", fix["instructions"])
                if args:
                    self.assertIn("do not write the publish target", fix["instructions"])
                    self.assertFalse(any("not_head_sha" in c for c in fix["state_checks"]))

    def test_omitted_agent_leaves_the_choice_to_the_server(self):
        self.settings["implement"] = {"weight": "heavy"}
        steps = json.loads(self.render().stdout)["steps"]
        self.assertNotIn("agent", steps["implement"])
        self.assertEqual(steps["implement"]["weight"], "heavy")
        self.assertEqual(steps["review"]["agent"], "codex")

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
