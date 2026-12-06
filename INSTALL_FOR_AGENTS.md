# Install quota-fleet on one PC

This guide is for AI agents setting up quota-fleet for the first time and people
following their instructions. Docker Compose runs the scheduler (`serve`) and an
SSH worker (`worker`) on the same PC.

Use Linux, including WSL2, with Docker, Docker Compose v2, Git, and
`ssh-keygen` available. On WSL2, clone into the Linux filesystem so the bind
mounts preserve Linux ownership and permissions. You also need an account for
one supported worker CLI, Codex or Claude Code.

The Docker example uses typed acceptance criteria only, so it works without a
Gemini API key. One agent CLI is sufficient. The Quota Gate uses Reactive
Cooldown by default in this setup. It backs off after quota or rate-limit
failures and requires no external usage collector or `usage.json`.

## 1. Prepare the checkout

Run these commands in Bash on the host, starting from a directory where you can
create a fresh checkout. Ask the operator which CLI to use and keep the same
shell for the remaining commands. Run each block in order and stop if it fails.

```bash
test "$(uname -s)" = Linux
command -v git ssh-keygen
docker compose version
git clone https://github.com/ypsilonmeister/quota-fleet.git
cd quota-fleet
git rev-parse HEAD
```

Choose one CLI. Change `agent=codex` to `agent=claude` for Claude Code.

```bash
agent=codex
case "$agent" in
  codex)  export INSTALL_CODEX=true  INSTALL_CLAUDE_CODE=false ;;
  claude) export INSTALL_CODEX=false INSTALL_CLAUDE_CODE=true ;;
  *) echo "Choose codex or claude" >&2; false ;;
esac
```

Create the bind-mount directories, the serve-to-worker keypair, and the
configuration. The example uses named API tokens. The commands generate fresh
values and keep them in the private config file. Keep shell tracing off and
keep the config and private key out of chat, logs, and version control. Run this
block once per checkout to preserve the keypair and tokens.

```bash
(
  set +x
  set -euo pipefail
  umask 077
  mkdir -p docker/config docker/state docker/usage docker/ssh docker/workspace
  mkdir -p "${HOME}/.claude" "${HOME}/.codex" "${HOME}/.config/gh"
  test ! -e docker/config/fleet.yaml
  test ! -e docker/ssh/id_ed25519
  ssh-keygen -q -t ed25519 -N "" -f docker/ssh/id_ed25519

  random_hex() {
    od -An -N "$1" -tx1 /dev/urandom | tr -d '[:space:]'
  }
  instance_id="$(random_hex 16)"
  coordinator_token="$(random_hex 32)"
  watch_token="$(random_hex 32)"
  awk -v agent="$agent" '
    /^(agents|pools):$/ { selecting = 1; skip = 0 }
    /^[^[:space:]#]/ && !/^(agents|pools):$/ { selecting = 0; skip = 0 }
    selecting && /^  (claude|codex):$/ { skip = ($1 != agent ":") }
    !skip
  ' docker/fleet.example.yaml |
    sed -e "s/fleet-docker-example/fleet-$instance_id/" \
        -e "s/REPLACE_WITH_64_HEX_COORDINATOR_TOKEN/$coordinator_token/" \
        -e "s/REPLACE_WITH_64_HEX_WATCH_TOKEN/$watch_token/" \
    > docker/config/fleet.yaml
  chmod 600 docker/config/fleet.yaml
)
```

Both images use UID/GID 1000 for `fleet`. Check the host IDs and Docker mode.

```bash
id -u
id -g
docker info --format '{{.SecurityOptions}}'
```

Run the ownership block below if either ID differs from 1000 and the Docker
security options do not contain `rootless`. First check `sudo -n true`.
If it fails, ask the operator to run the block from the checkout in their
terminal with `sudo chown` in place of `sudo -n chown`, then wait for
confirmation. The block gives `fleet` ownership of the runtime directories and
uses dedicated CLI directories to keep existing host CLI settings intact.
Use `sudo` for later edits to the config, and
export the same mount overrides in the shell used for subsequent Compose
commands, including after the operator runs the block in a separate shell.

```bash
export FLEET_CLAUDE_DIR="$HOME/.local/share/quota-fleet-docker/claude"
export FLEET_CODEX_DIR="$HOME/.local/share/quota-fleet-docker/codex"
export FLEET_GH_CONFIG_DIR="$HOME/.local/share/quota-fleet-docker/gh"
mkdir -p -m 700 "$FLEET_CLAUDE_DIR" "$FLEET_CODEX_DIR" "$FLEET_GH_CONFIG_DIR"
sudo -n chown -R 1000:1000 docker/config docker/state docker/usage docker/ssh docker/workspace \
  "$FLEET_CLAUDE_DIR" "$FLEET_CODEX_DIR" "$FLEET_GH_CONFIG_DIR"
```

Validate the Compose configuration, then build and start both services.

```bash
docker compose config --quiet
docker compose up -d --build
docker compose ps
```

Proceed when `worker` is `healthy` and `serve` shows `Up`. If startup stays
incomplete or either service shows `Restarting` or `Exited`, inspect the
service logs before continuing.

## 2. Sign in to the worker CLI

In their own terminal, the operator changes into the cloned `quota-fleet`
directory, exports the same mount overrides if used in Step 1, and runs the
sign-in commands as the container's `fleet` user. An installation agent should
pause here until the operator confirms that sign-in succeeded.

For Codex, run the device sign-in command, follow its on-screen instructions,
and check the login status. Enable device-code sign-in in your account if
prompted. [Codex authentication](https://developers.openai.com/codex/auth)

```bash
docker compose exec -u fleet worker codex login --device-auth
docker compose exec -u fleet worker codex login status
```

For Claude Code, run the interactive sign-in command, complete the browser
flow, and check the login status. [Claude Code setup](https://code.claude.com/docs/en/setup)

```bash
docker compose exec -u fleet worker claude auth login
docker compose exec -u fleet worker claude auth status
```

Compose bind-mounts the CLI credential directories from the host. This keeps
credentials out of image layers and preserves them across worker rebuilds.

## 3. Confirm that a job completes

Run the read-only diagnostics inside the `serve` container before submitting a
smoke job. The default command observes local config, permissions, disk space,
SQLite header, and clock/timezone without network calls or side effects. Pass
`--probe-api` to also inspect live `host_gate`, `agents`, and active cooldowns
through read-only HTTP endpoints.

```bash
docker compose exec -T serve quota-fleet doctor --config /etc/quota-fleet/fleet.yaml --json
docker compose exec -T serve quota-fleet doctor --config /etc/quota-fleet/fleet.yaml --probe-api --json
```

To inspect host and agent probe boundaries alongside live API state, you can
combine the explicit probe flags:

```bash
docker compose exec -T serve quota-fleet doctor --config /etc/quota-fleet/fleet.yaml --probe-hosts --probe-agents --probe-api --json
```

Exit codes for `doctor` vs `usage validate`:

| Exit code | `quota-fleet usage validate` | `quota-fleet doctor` (default) | `quota-fleet doctor --strict` |
|---|---|---|---|
| `0` | Healthy (`--check-deploy` also returns `0` for degraded-only) | `FAIL == 0` (may include `WARN` / `SKIP`) | `FAIL == 0` and `WARN == 0` |
| `1` | Hard error (`SeverityError`) | `FAIL >= 1` or invalid CLI flags | `FAIL >= 1` or invalid CLI flags |
| `2` | **Degraded** (`SeverityDegraded`, e.g. stale snapshot) | *(unused)* | **`WARN >= 1` and `FAIL == 0`** |

Check that serve returns the UI through its published loopback port. Open
<http://127.0.0.1:8737/ui/> in a browser on the same PC or run the following if
`curl` is available on the host.

```bash
curl --fail --silent --show-error --output /dev/null http://127.0.0.1:8737/ui/
```

Submit one smoke job using the selected agent. The coordinator token is read
inside the serve container and passed through the CLI's environment.

```bash
docker compose exec -T serve sh -eu -c '
  QUOTA_FLEET_TOKEN=$(awk -F\" '\''/name: coordinator/ { getline; print $2; exit }'\'' /etc/quota-fleet/fleet.yaml)
  test -n "$QUOTA_FLEET_TOKEN"
  export QUOTA_FLEET_TOKEN
  quota-fleet job create --url http://127.0.0.1:8737 \
    --title "Docker install smoke test" --agent "$1" --host worker \
    --instructions "Reply with quota-fleet smoke test OK and exit. No file changes are needed." \
    --acceptance "command: test -w ."
' sh "$agent"
```

If creation fails or reports `job held by Quota Gate` or
`job already held by Quota Gate`, stop and inspect the error or hold reason
and the service logs before submitting again.

Replace `123` below with the numeric ID after `job #` in the create output.
Run `job get` about every 10 seconds for up to 5 minutes after submission.
A status of `done` confirms that the worker ran the agent and the typed check
passed. Stop immediately if the status is `failed` or `cancelled`, or if
`job get` errors. If the job is still `queued`, `claimed`, or otherwise
unfinished after 5 minutes, stop polling. Inspect the job details and service
logs before submitting again.

```bash
job_id=123
docker compose exec -T serve quota-fleet job get "$job_id"
```

## Troubleshooting

- **SSH host key changed.** The worker entrypoint stores its SSH host keys in
  the named volume `worker_ssh_host_keys`, mounted at `/etc/ssh/host_keys`.
  Preserve that volume across recreations and rebuilds. Removing the volume
  (for example with `docker compose down -v`) gives the worker a new identity.
  If you intentionally replaced the keys, verify the new worker identity
  before clearing its old entry with
  `ssh-keygen -R worker -f docker/ssh/known_hosts`. Serve uses
  `strict_host_key_checking: accept-new` and records the worker key in that
  file.
- **Config missing or stale.** Edit `docker/config/fleet.yaml` on the host.
  Compose mounts the directory read-only at `/etc/quota-fleet`. After an edit,
  run `docker compose exec -T serve quota-fleet config check` if serve is
  running, then run `docker compose restart serve`. If you change the
  `FLEET_CONFIG_DIR` mount itself, apply it with `docker compose up -d serve`.
- **Service or job failed.** Run `docker compose ps` and
  `docker compose logs --tail=100 serve worker` from the checkout. For a
  registered job, `job get` shows the status and last error. For the smoke
  job, the agent log is under
  `docker/workspace/job-<id>/.fleet/runs/<id>/agent.log`. Check that the
  selected CLI is signed in as `fleet` and that `fleet` can write to the
  workspace and credential mounts.

## Advanced deployments

- [Runtime and systemd deployment design (Japanese)](docs/06-implementation-design.md#2-実装言語ランタイム)
- [HTTPS termination with Tailscale Serve (Japanese)](docs/07-ui-and-mcp.md)
- [SSH worker configuration for multiple hosts (Japanese)](docs/06-implementation-design.md#5-hostagent-adapter-の抽象化)
