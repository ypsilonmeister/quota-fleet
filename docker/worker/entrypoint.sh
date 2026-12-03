#!/bin/sh
set -eu

# Generate SSH host keys in the persistent host key directory if not already present.
HOST_KEY_DIR="/etc/ssh/host_keys"
install -d -m 700 -o root -g root "$HOST_KEY_DIR"
for key_type in rsa ecdsa ed25519; do
    key_path="${HOST_KEY_DIR}/ssh_host_${key_type}_key"
    if [ ! -f "$key_path" ]; then
        ssh-keygen -q -t "$key_type" -N "" -f "$key_path"
    fi
done

# Install mounted public key(s) into /home/fleet/.ssh/authorized_keys with strict
# ownership and permissions so OpenSSH StrictModes works across Linux/macOS/WSL2 hosts.
if [ -f /run/quota-fleet-ssh/authorized_keys ]; then
    install -d -m 700 -o fleet -g fleet /home/fleet/.ssh
    install -m 600 -o fleet -g fleet /run/quota-fleet-ssh/authorized_keys /home/fleet/.ssh/authorized_keys
fi

exec /usr/sbin/sshd -D -e
