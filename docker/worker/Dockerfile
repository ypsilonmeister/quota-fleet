# syntax=docker/dockerfile:1

# Worker image for single-PC quota-fleet Docker Compose setups.
# Runs OpenSSH server (sshd) so quota-fleet serve can dispatch jobs over SSH,
# while executing all agent processes as the non-root "fleet" user (UID/GID 1000).
#
# SECURITY: Do NOT bake agent login credentials, OAuth tokens, API keys,
# or SSH keys into this image. Mount agent config/credential directories and
# authorized_keys from host volumes at runtime (see docker-compose.yml).

FROM node:22-bookworm-slim

ARG INSTALL_CLAUDE_CODE=true
ARG CLAUDE_CODE_VERSION=latest
ARG INSTALL_CODEX=true
ARG CODEX_VERSION=latest

# Install runtime dependencies required by quota-fleet's Linux launcher
# (openssh-server, git, bash, base64/coreutils, setsid/util-linux, procps)
# and common coding-agent tools (gh, jq, curl, python3).
RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        bash \
        ca-certificates \
        coreutils \
        curl \
        gh \
        git \
        jq \
        openssh-server \
        procps \
        python3 \
        util-linux \
    && rm -rf /var/lib/apt/lists/* \
    && rm -f /etc/ssh/ssh_host_*_key /etc/ssh/ssh_host_*_key.pub

# Optionally install coding-agent CLIs globally into /usr/local/bin.
# Single-agent setups can disable unused CLIs via build args.
RUN if [ "${INSTALL_CLAUDE_CODE}" = "true" ]; then \
        npm install -g "@anthropic-ai/claude-code@${CLAUDE_CODE_VERSION}"; \
    fi \
    && if [ "${INSTALL_CODEX}" = "true" ]; then \
        npm install -g "@openai/codex@${CODEX_VERSION}"; \
    fi \
    && npm cache clean --force

# Rename the base image's UID/GID 1000 "node" user to "fleet" so host bind mounts
# align with standard UID 1000 without UID collisions.
# Unlock the account password field with '*' to permit SSH pubkey login while
# keeping password authentication disabled in sshd_config.
RUN groupmod -n fleet node \
    && usermod -l fleet -d /home/fleet -m -s /bin/bash -p '*' node \
    && mkdir -p /run/sshd /etc/ssh/host_keys /workspace /home/fleet/.ssh /home/fleet/.claude /home/fleet/.codex /home/fleet/.config/gh \
    && chmod 700 /etc/ssh/host_keys /home/fleet/.ssh \
    && chown -R fleet:fleet /workspace /home/fleet

# Harden sshd: pubkey-only auth, no root login, restricted to the "fleet" user,
# and load host keys from /etc/ssh/host_keys so they persist across container recreations.
RUN printf '%s\n' \
    'HostKey /etc/ssh/host_keys/ssh_host_rsa_key' \
    'HostKey /etc/ssh/host_keys/ssh_host_ecdsa_key' \
    'HostKey /etc/ssh/host_keys/ssh_host_ed25519_key' \
    'PermitRootLogin no' \
    'PasswordAuthentication no' \
    'KbdInteractiveAuthentication no' \
    'ChallengeResponseAuthentication no' \
    'PubkeyAuthentication yes' \
    'AllowUsers fleet' \
    'AcceptEnv LANG LC_*' \
    > /etc/ssh/sshd_config.d/quota-fleet-worker.conf

COPY entrypoint.sh /usr/local/bin/worker-entrypoint.sh
RUN chmod 755 /usr/local/bin/worker-entrypoint.sh

EXPOSE 22

# Mount workspace, persistent SSH host keys, and host agent config/credentials at runtime.
VOLUME ["/workspace", "/etc/ssh/host_keys", "/home/fleet/.claude", "/home/fleet/.codex", "/home/fleet/.config/gh"]

HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
    CMD pgrep -x sshd >/dev/null || exit 1

# sshd starts as root to bind port 22 and drops privileges to "fleet" for every SSH session.
ENTRYPOINT ["/usr/local/bin/worker-entrypoint.sh"]
