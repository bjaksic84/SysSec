#!/usr/bin/env bash
# teardown-baseline.sh      (as root, on the production host)
#
# Removes the baseline: its containers, network AND VOLUMES (the baseline's
# test database is deleted), /opt/glas-b, the deploy user's SSH key and
# docker group, and the ufw rules that only the baseline needed.
# Afterwards, revoke the baseline's Tailscale auth key in the admin console
# and delete the baseline's repository secrets (see README.md).
set -Eeuo pipefail

[ "$(id -u)" -eq 0 ] || {
	echo "run with sudo"
	exit 1
}
read -r -p "Delete the baseline stack, its volumes and /opt/glas-b? Type yes: " ok
[ "$ok" = yes ] || exit 1

if [ -f /opt/glas-b/compose.yaml ]; then
	(cd /opt/glas-b && docker compose -p glas-b down -v --remove-orphans)
fi
rm -rf /opt/glas-b

if id deploy >/dev/null 2>&1; then
	rm -f /home/deploy/.ssh/authorized_keys
	gpasswd -d deploy docker >/dev/null 2>&1 || true
fi

ufw delete deny 5432/tcp >/dev/null 2>&1 || true

echo "teardown-baseline: done. Containers left with glas-b in the name:"
docker ps -a --format '{{.Names}}' | grep glas-b || echo "(none)"
