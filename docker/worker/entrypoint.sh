#!/bin/sh
set -eu

# Generate SSH host keys if not already present (e.g., on first start).
ssh-keygen -A

# Install mounted public key(s) into /home/fleet/.ssh/authorized_keys with strict
# ownership and permissions so OpenSSH StrictModes works across Linux/macOS/WSL2 hosts.
if [ -f /run/quota-fleet-ssh/authorized_keys ]; then
    install -d -m 700 -o fleet -g fleet /home/fleet/.ssh
    install -m 600 -o fleet -g fleet /run/quota-fleet-ssh/authorized_keys /home/fleet/.ssh/authorized_keys
fi

exec /usr/sbin/sshd -D -e
