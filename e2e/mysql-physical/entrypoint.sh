#!/bin/bash
# Runs the SSH server beside the database server, so the test drives the same
# path production uses: dmsx connects over SSH and runs xtrabackup there.
set -e

mkdir -p /root/.ssh
chmod 700 /root/.ssh
printf '%s\n' "${DMSX_E2E_SSH_PUBKEY:?DMSX_E2E_SSH_PUBKEY is required}" >/root/.ssh/authorized_keys
chmod 600 /root/.ssh/authorized_keys

/usr/sbin/sshd -D -e &
exec /usr/local/bin/docker-entrypoint.sh "$@"
