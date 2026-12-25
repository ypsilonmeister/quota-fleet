#!/usr/bin/env python3
"""Render or register quota-fleet's standard v2 GitHub issue chain."""

import argparse
import json
from pathlib import Path, PurePosixPath, PureWindowsPath
import re
import subprocess
import sys
from tempfile import TemporaryDirectory


# The server's limits (internal/chain/definition.go).
MAX_INSTRUCTIONS_BYTES = 32 << 10
MAX_DEFINITION_BYTES = 64 << 10


def guard_appendix(guard):
    # Braces inside strings are escaped so a pattern is never read as a {{placeholder}}.
    def encode(value):
        if isinstance(value, dict):
            return "{" + ",".join(f"{encode(k)}:{encode(v)}" for k, v in value.items()) + "}"
        if isinstance(value, list):
            return "[" + ",".join(map(encode, value)) + "]"
        text = json.dumps(value, ensure_ascii=False)
        return text.replace("{", "\\u007b").replace("}", "\\u007d")

    return ("\nchange_guard: the job fails when its changes since the start of the chain break these constraints. "
            "Stay within them: " + encode(guard))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("issue", help="GitHub.com issue URL")
    parser.add_argument("--publish-repo", help="defaults to the issue's owner/repo")
    parser.add_argument("--host", required=True)
    location = parser.add_mutually_exclusive_group(required=True)
    location.add_argument("--workdir", help="absolute path unique to this trial")
    location.add_argument("--managed-worktree", action="store_true",
                          help="let the fleet allocate the worktree (Linux workers, docs/28)")
    parser.add_argument("--repo-path", required=True, help="path of the existing repository on the worker")
    parser.add_argument("--base-ref", required=True)
    parser.add_argument("--branch", required=True, help="worktree branch unique to this trial")
    parser.add_argument("--trial", required=True, type=int)
    parser.add_argument("--max-rounds", type=int, default=3)
    parser.add_argument("--step-settings", required=True, type=Path,
                        help="JSON object keyed by job step, with optional agent, model, effort, weight, or acceptance_criteria; "
                             "review and design_review also take a boolean fresh_session")
    parser.add_argument("--url", help="quota-fleet API URL")
    parser.add_argument("--state-checks", action="store_true", help="verify the GitHub PR and branch at job completion")
    parser.add_argument("--preconditions", action="store_true",
                        help="stop before launching implement, review or fix on a stale PR or a wrong workdir (needs --state-checks)")
    parser.add_argument("--base-sha", help="verified base commit for --state-checks when the worker repository is remote")
    parser.add_argument("--convergence-guard", choices=("off", "record", "stop"), default="off",
                        help="stop (or only record) a review/fix loop that does not converge")
    parser.add_argument("--change-guard", type=Path, metavar="FILE",
                        help="JSON object bounding what the chain may change (docs/28-change-guard.md)")
    parser.add_argument("--predicted-paths", type=Path, metavar="FILE",
                        help="JSON array of the files (or dir/**) this chain is expected to change (docs/30)")
    parser.add_argument("--project", help="project for quota attribution and caps (docs/29)")
    parser.add_argument("--approve-design", action="store_true", help="a person approves the design before implement (docs/29)")
    parser.add_argument("--approve-publish", action="store_true", help="a person approves the reviewed head before publish (docs/29)")
    parser.add_argument("--render-only", action="store_true")
    args = parser.parse_args()

    issue = re.fullmatch(r"https://github\.com/([\w.-]+/[\w.-]+)/issues/([1-9][0-9]*)", args.issue, re.ASCII)
    repo = (args.publish_repo or (issue[1] if issue else "")).lower()
    if not issue or not re.fullmatch(r"[a-z0-9](?:[a-z0-9-]{0,37}[a-z0-9])?/[a-z0-9_.-]{1,100}", repo) or repo.endswith(("/.", "/..")):
        parser.error("expected a GitHub.com issue URL and a valid publish repository")
    if args.trial < 1 or args.max_rounds < 1:
        parser.error("trial and max-rounds must be positive")
    if args.workdir is not None and not (
            PurePosixPath(args.workdir).is_absolute() or PureWindowsPath(args.workdir).is_absolute()):
        parser.error("workdir must be absolute on the worker")

    steps = json.loads(Path(__file__).with_name("chain_v2_template.json").read_text(encoding="utf-8"))
    # Not steps: appended below, after a state profile may have replaced instructions.
    pr_body = steps.pop("pr_body_instructions")
    convergence = steps.pop("convergence_instructions")
    if args.base_sha and not args.state_checks:
        parser.error("--base-sha requires --state-checks")
    if args.preconditions and not args.state_checks:
        parser.error("--preconditions requires --state-checks")
    if args.state_checks:
        base_sha = args.base_sha
        if base_sha is None:
            try:
                base_sha = subprocess.run(
                    ["git", "-C", args.repo_path, "rev-parse", "--verify", "--end-of-options", args.base_ref + "^{commit}"],
                    check=True, capture_output=True, text=True,
                ).stdout.strip()
            except (OSError, subprocess.CalledProcessError):
                parser.error("could not resolve --base-ref in --repo-path; provide the verified worker base with --base-sha")
        if not re.fullmatch(r"[0-9a-f]{40}", base_sha):
            parser.error("base SHA must have 40 lowercase hexadecimal digits")
        profile = json.loads(Path(__file__).with_name("chain_v2_state_template.json").read_text(encoding="utf-8"))
        values = {"$repo": repo, "$branch": args.branch, "$base_sha": base_sha}
        for name, overrides in profile.items():
            appendix = overrides.pop("append_instructions", "")
            for condition in overrides["state_checks"]:
                for key, value in condition.items():
                    if isinstance(value, str) and value in values:
                        condition[key] = values[value]
            steps[name].update(overrides)
            if appendix:
                steps[name]["instructions"] += " " + appendix
    if args.preconditions:
        workdir = {"kind": "workdir_repo", "repo": repo}

        def pr(head, **extra):
            return {"kind": "github_pr", "repo": repo, "pr": {"from": "implement.pr"}, "state": "OPEN",
                    "head_branch": args.branch, "head_sha": {"from": head}, **extra}

        steps["implement"]["preconditions"] = [workdir]
        steps["review"]["preconditions"] = [workdir, pr("head.latest")]
        # fix pushes itself, so a relaunch cannot compare the reviewed commit again.
        steps["fix"]["preconditions"] = [workdir, pr("verdict.reviewed_commit", head_sha_scope="first_launch")]
    for name, text in pr_body.items():
        steps[name]["instructions"] += " " + text
    if args.convergence_guard != "off":
        for name, text in convergence.items():
            steps[name]["instructions"] += " " + text
    try:
        settings = json.loads(args.step_settings.read_text(encoding="utf-8"))
    except (OSError, ValueError) as exc:
        parser.error(str(exc))
    job_steps = set(steps) - {"publish"}
    if not isinstance(settings, dict) or settings.keys() != job_steps:
        parser.error(f"step-settings must contain exactly: {', '.join(sorted(job_steps))}")
    issue_ref = f"{issue[1].lower()}#{issue[2]}"
    for name in sorted(job_steps):
        step = steps[name]
        step["title"] = f"{issue_ref} {step['title']}"
        config = settings[name]
        fresh_session = None
        if name in ("review", "design_review") and isinstance(config, dict) and "fresh_session" in config:
            config = dict(config)
            fresh_session = config.pop("fresh_session")
            if not isinstance(fresh_session, bool):
                parser.error(f"{name} fresh_session must be true or false")
        if (not isinstance(config, dict)
                or config.keys() - {"agent", "model", "effort", "weight", "acceptance_criteria"}
                or any(not isinstance(value, str) for value in config.values())):
            parser.error(f"{name} takes optional agent, model, effort, weight, or acceptance_criteria strings")
        step["instructions"] = f"Issue: {args.issue}\n" + step["instructions"].replace("$repo", repo)
        step["acceptance_criteria"] = step["acceptance_criteria"].replace("$issue", args.issue)
        # Without an agent the server chooses the model (chains.model_selection, docs/28).
        step.pop("agent", None)
        if config.get("agent", "").strip():
            step["agent"] = config["agent"]
        if config.get("weight"):
            step["weight"] = config["weight"]
        if fresh_session:
            step["fresh_session"] = True
        if config.get("model"):
            step["model"] = config["model"]
        if config.get("effort"):
            step["effort"] = config["effort"]
        if config.get("acceptance_criteria"):
            step["acceptance_criteria"] = "\n".join(filter(None, (step["acceptance_criteria"], config["acceptance_criteria"])))

    definition = {
        "definition_version": 2,
        "request_id": f"v2:{issue_ref}:{repo}:{args.trial}",
        "title": issue_ref,
        "scope": issue[1].lower(),
        "publish_repo": repo,
        "reuse_verdict_on_same_head": True,
        "stop_on_unchanged_fix": True,
        "start": "design",
        "max_rounds": args.max_rounds,
        "workspace": {
            "host": args.host,
            "workdir": args.workdir,
            "worktree_spec": {"repo_path": args.repo_path, "base_ref": base_sha if args.state_checks else args.base_ref,
                              "branch": args.branch},
        },
        "steps": steps,
    }
    if args.convergence_guard != "off":
        definition["convergence_guard"] = {"mode": args.convergence_guard}
    if args.managed_worktree:
        del definition["workspace"]["workdir"]
        definition["workspace"]["worktree_spec"]["managed"] = True
    if args.state_checks:
        definition["state_target"] = {"repo": repo, "branch": args.branch}
    if args.project:
        definition["project"] = args.project
    if args.predicted_paths:
        try:
            paths = json.loads(args.predicted_paths.read_text(encoding="utf-8"))
        except (OSError, ValueError) as exc:
            parser.error(str(exc))
        if not isinstance(paths, list) or not paths or not all(isinstance(path, str) for path in paths):
            parser.error("predicted-paths must be a nonempty JSON array of strings")
        definition["predicted_paths"] = paths
    if args.change_guard:
        try:
            guard = json.loads(args.change_guard.read_text(encoding="utf-8"))
        except (OSError, ValueError) as exc:
            parser.error(str(exc))
        if not isinstance(guard, dict) or not guard:
            parser.error("change-guard must be a JSON object with at least one constraint")
        definition["change_guard"] = guard
        for name in ("design", "design_fix", "implement", "fix"):
            steps[name]["instructions"] += guard_appendix(guard)
            if len(steps[name]["instructions"].encode("utf-8")) > MAX_INSTRUCTIONS_BYTES:
                parser.error(f"{name} instructions with the change_guard exceed {MAX_INSTRUCTIONS_BYTES} bytes")
    for enabled, gate, names in ((args.approve_design, "design_approval", ("design_fix", "design_review")),
                                 (args.approve_publish, "publish_approval", ("fix", "review"))):
        if enabled:
            steps[gate] = {"action": "approval"}
            for name in names:
                steps[name]["instructions"] += " 人の差し戻しコメント(空なら差し戻しなし): {{approval.comment}}"
    rendered = json.dumps(definition, ensure_ascii=False, indent=2) + "\n"
    if args.change_guard and len(rendered.encode("utf-8")) > MAX_DEFINITION_BYTES:
        parser.error(f"the definition with the change_guard exceeds {MAX_DEFINITION_BYTES} bytes")
    if args.render_only:
        sys.stdout.write(rendered)
        return 0
    with TemporaryDirectory() as directory:
        path = Path(directory) / "chain.json"
        path.write_text(rendered, encoding="utf-8")
        command = ["quota-fleet", "chain", "create", "-f", str(path)]
        if args.url:
            command.extend(["--url", args.url])
        try:
            return subprocess.run(command, check=False).returncode
        except OSError as exc:
            parser.exit(1, f"Cannot run quota-fleet: {exc}\n")


if __name__ == "__main__":
    sys.exit(main())
