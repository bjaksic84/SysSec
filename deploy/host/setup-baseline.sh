#!/usr/bin/env bash
# setup-baseline.sh DEPLOY_PUBKEY_FILE      (as root, on the production host)
#
# The baseline (B) host: deliberately weak, for the experiment only, and
# removed again with teardown-baseline.sh.
# - the deploy user logs in with an SSH key whose private half is a GitHub
#   repository secret, and is in the docker group (so: root on this host)
# - /opt/glas-b belongs to deploy; the workflow copies compose.yaml and a
#   .env file with every password into it
# - ufw refuses incoming traffic except 22 and 443, and even names 5432 as
#   denied; Docker publishes 5432 anyway (published ports bypass ufw)
# - Tailscale SSH off: on the tailnet address, port 22 is OpenSSH with keys
set -Eeuo pipefail

[ "$(id -u)" -eq 0 ] || {
	echo "run with sudo"
	exit 1
}
pubkey=${1:?usage: setup-baseline.sh DEPLOY_PUBKEY_FILE}
grep -q '^ssh-ed25519 ' "$pubkey" || {
	echo "$pubkey is not an ssh-ed25519 public key"
	exit 1
}
for c in docker tailscale openssl; do
	command -v "$c" >/dev/null || {
		echo "missing: $c"
		exit 1
	}
done
command -v ufw >/dev/null || apt-get install -y ufw
command -v sshd >/dev/null || apt-get install -y openssh-server

id deploy >/dev/null 2>&1 || useradd --create-home --shell /bin/bash deploy
# No password at all ('*'): the key is the only way in.
usermod -p '*' deploy
usermod -aG docker deploy
install -d -m 0700 -o deploy -g deploy /home/deploy/.ssh
install -m 0600 -o deploy -g deploy "$pubkey" /home/deploy/.ssh/authorized_keys

install -d -m 0755 -o deploy -g deploy /opt/glas-b /opt/glas-b/tls
if [ ! -s /opt/glas-b/tls/cert.pem ]; then
	openssl req -x509 -newkey rsa:2048 -nodes -days 30 -subj "/CN=glas-baseline" \
		-keyout /opt/glas-b/tls/key.pem -out /opt/glas-b/tls/cert.pem 2>/dev/null
	chown deploy:deploy /opt/glas-b/tls/*.pem
fi

ufw default deny incoming
ufw default allow outgoing
ufw allow 22/tcp
ufw allow 443/tcp
ufw deny 5432/tcp
ufw allow in on tailscale0
ufw --force enable

tailscale set --ssh=false
systemctl enable --now ssh 2>/dev/null || systemctl enable --now sshd

echo
echo "setup-baseline: done. ufw now says:"
ufw status | sed -n '1,20p'
