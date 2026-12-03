#!/usr/bin/env python3
"""Render or register quota-fleet's standard v2 GitHub issue chain."""

import argparse
import json
from pathlib import Path, PurePosixPath, PureWindowsPath
import re
import subprocess
import sys
from tempfile import TemporaryDirectory


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("issue", help="GitHub.com issue URL")
    parser.add_argument("--publish-repo", help="defaults to the issue's owner/repo")
    parser.add_argument("--host", required=True)
    parser.add_argument("--workdir", required=True, help="absolute path unique to this trial")
    parser.add_argument("--repo-path", required=True, help="path of the existing repository on the worker")
    parser.add_argument("--base-ref", required=True)
    parser.add_argument("--branch", required=True, help="worktree branch unique to this trial")
    parser.add_argument("--trial", required=True, type=int)
    parser.add_argument("--max-rounds", type=int, default=3)
    parser.add_argument("--step-settings", required=True, type=Path,
                        help="JSON object keyed by job step, with agent and optional model or acceptance_criteria")
    parser.add_argument("--url", help="quota-fleet API URL")
    parser.add_argument("--render-only", action="store_true")
    args = parser.parse_args()

    issue = re.fullmatch(r"https://github\.com/([\w.-]+/[\w.-]+)/issues/([1-9][0-9]*)", args.issue, re.ASCII)
    repo = (args.publish_repo or (issue[1] if issue else "")).lower()
    if not issue or not re.fullmatch(r"[a-z0-9](?:[a-z0-9-]{0,37}[a-z0-9])?/[a-z0-9_.-]{1,100}", repo) or repo.endswith(("/.", "/..")):
        parser.error("expected a GitHub.com issue URL and a valid publish repository")
    if args.trial < 1 or args.max_rounds < 1:
        parser.error("trial and max-rounds must be positive")
    if not (PurePosixPath(args.workdir).is_absolute() or PureWindowsPath(args.workdir).is_absolute()):
        parser.error("workdir must be absolute on the worker")

    steps = json.loads(Path(__file__).with_name("chain_v2_template.json").read_text(encoding="utf-8"))
    try:
        settings = json.loads(args.step_settings.read_text(encoding="utf-8"))
    except (OSError, ValueError) as exc:
        parser.error(str(exc))
    job_steps = set(steps) - {"publish"}
    if not isinstance(settings, dict) or settings.keys() != job_steps:
        parser.error("step-settings must contain design, design_review, implement, review and fix")
    for name in sorted(job_steps):
        step = steps[name]
        config = settings[name]
        if (not isinstance(config, dict)
                or config.keys() - {"agent", "model", "acceptance_criteria"}
                or any(not isinstance(value, str) for value in config.values())
                or not config.get("agent", "").strip()):
            parser.error(f"{name} needs an agent and optional model or acceptance_criteria strings")
        step["instructions"] = f"Issue: {args.issue}\n" + step["instructions"].replace("$repo", repo)
        step["acceptance_criteria"] = step["acceptance_criteria"].replace("$issue", args.issue)
        step["agent"] = config["agent"]
        if config.get("model"):
            step["model"] = config["model"]
        if config.get("acceptance_criteria"):
            step["acceptance_criteria"] += "\n" + config["acceptance_criteria"]

    issue_ref = f"{issue[1].lower()}#{issue[2]}"
    definition = {
        "definition_version": 2,
        "request_id": f"v2:{issue_ref}:{repo}:{args.trial}",
        "title": issue_ref,
        "scope": issue[1].lower(),
        "publish_repo": repo,
        "reuse_verdict_on_same_head": True,
        "start": "design",
        "max_rounds": args.max_rounds,
        "workspace": {
            "host": args.host,
            "workdir": args.workdir,
            "worktree_spec": {"repo_path": args.repo_path, "base_ref": args.base_ref, "branch": args.branch},
        },
        "steps": steps,
    }
    rendered = json.dumps(definition, ensure_ascii=False, indent=2) + "\n"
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
