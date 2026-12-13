#!/usr/bin/env bash
# setup-host.sh PUBLIC_URL      (as root, on the production host)
#
# The hardened (Z) host, run once from a clone of this repo:
#   sudo deploy/host/setup-host.sh https://192.168.1.50
#
# - the deploy user: no password, no SSH key, not in the docker group; sudo
#   allows it exactly /usr/local/sbin/glas-deploy
# - /opt/glas: compose.yaml, nginx.conf, the secrets and the certificate,
#   all made here and kept here
# - ufw: incoming traffic is refused except 443 and the tailscale0
#   interface; SSH from the LAN is closed (SSH goes through Tailscale)
# - Tailscale SSH on: tailscaled answers port 22 on the tailnet address,
#   and the tailnet policy decides who may log in as whom
#
# The baseline must be removed first (teardown-baseline.sh).
set -Eeuo pipefail

[ "$(id -u)" -eq 0 ] || {
	echo "run with sudo"
	exit 1
}
url=${1:?usage: setup-host.sh PUBLIC_URL (for example https://192.168.1.50)}
repo=$(cd "$(dirname "$0")/../.." && pwd)

for c in docker tailscale openssl logger; do
	command -v "$c" >/dev/null || {
		echo "missing: $c"
		exit 1
	}
done
command -v ufw >/dev/null || apt-get install -y ufw

if docker ps -a --format '{{.Names}}' | grep -q '^glas-b-'; then
	echo "the baseline still runs: run teardown-baseline.sh first"
	exit 1
fi

# The deploy user.
id deploy >/dev/null 2>&1 || useradd --create-home --shell /bin/bash deploy
passwd -l deploy >/dev/null
gpasswd -d deploy docker >/dev/null 2>&1 || true
rm -f /home/deploy/.ssh/authorized_keys

install -m 0755 -o root -g root "$repo/deploy/host/glas-deploy" /usr/local/sbin/glas-deploy
printf 'deploy ALL=(root) NOPASSWD: /usr/local/sbin/glas-deploy\n' >/etc/sudoers.d/glas-deploy
chmod 0440 /etc/sudoers.d/glas-deploy
visudo -cf /etc/sudoers.d/glas-deploy

# The stack.
install -d -m 0755 /opt/glas
install -m 0644 "$repo/deploy/compose.yaml" "$repo/deploy/nginx.conf" /opt/glas/
host=${url#https://}
host=${host%%/*}
"$repo/deploy/gen-secrets.sh" /opt/glas "$host"
if [ ! -s /opt/glas/glas.env ]; then
	printf 'GLAS_IMAGE=\nGLAS_PUBLIC_URL=%s\n' "$url" >/opt/glas/glas.env
fi

# The firewall.
ufw default deny incoming
ufw default allow outgoing
ufw delete allow 22/tcp >/dev/null 2>&1 || true
ufw delete deny 5432/tcp >/dev/null 2>&1 || true
ufw allow in on tailscale0
ufw allow 443/tcp
ufw --force enable

tailscale set --ssh

echo
echo "setup-host: done. Next: tag this machine tag:prod in the Tailscale admin"
echo "console, then deploy through GitHub. Deploys are logged: journalctl -t glas-deploy"
