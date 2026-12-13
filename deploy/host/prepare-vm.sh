#!/usr/bin/env bash
# prepare-vm.sh      (as root, once, on the new glas-prod VM)
#
# Installs what both configurations need, from the vendors' apt
# repositories as their documentation describes: Docker Engine with the
# Compose plugin (docs.docker.com/engine/install/debian) and Tailscale
# (pkgs.tailscale.com, Debian trixie), plus ufw and git. Then joins the
# tailnet: open the login URL it prints and sign in.
set -Eeuo pipefail
[ "$(id -u)" -eq 0 ] || {
	echo "run with sudo"
	exit 1
}
. /etc/os-release
[ "$VERSION_CODENAME" = trixie ] || echo "warning: written for Debian trixie, this is $VERSION_CODENAME"

apt-get update
apt-get install -y ca-certificates curl ufw git

# Docker
install -m 0755 -d /etc/apt/keyrings
curl -fsSL https://download.docker.com/linux/debian/gpg -o /etc/apt/keyrings/docker.asc
chmod a+r /etc/apt/keyrings/docker.asc
cat >/etc/apt/sources.list.d/docker.sources <<EOF
Types: deb
URIs: https://download.docker.com/linux/debian
Suites: $VERSION_CODENAME
Components: stable
Architectures: $(dpkg --print-architecture)
Signed-By: /etc/apt/keyrings/docker.asc
EOF

# Tailscale
install -d -m 0755 /usr/share/keyrings
curl -fsSL "https://pkgs.tailscale.com/stable/debian/$VERSION_CODENAME.noarmor.gpg" \
	-o /usr/share/keyrings/tailscale-archive-keyring.gpg
curl -fsSL "https://pkgs.tailscale.com/stable/debian/$VERSION_CODENAME.tailscale-keyring.list" \
	-o /etc/apt/sources.list.d/tailscale.list

apt-get update
apt-get install -y docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin tailscale
systemctl enable --now docker tailscaled

docker version --format 'docker {{.Server.Version}}'
docker compose version
tailscale version | head -1

tailscale up --hostname=glas-prod
echo "Tailscale IP: $(tailscale ip -4)"
