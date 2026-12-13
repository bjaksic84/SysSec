#!/usr/bin/env bash
# setup/github-b.sh PROD_TS_IP PUBLIC_URL      (on the Mac, with gh)
#
# The baseline repository's secrets and variables, the naive way: a deploy
# SSH key, a reusable Tailscale auth key and the app's passwords, all as
# repository secrets. Copies the attacker needs later stay in ~/syssec-lab
# (E4 reuses them). Nothing is printed except the public key.
#   PROD_TS_IP  the production host's Tailscale IP (tailscale ip -4 on m6)
#   PUBLIC_URL  https://<the host's LAN IP>
set -Eeuo pipefail

host=${1:?usage: github-b.sh PROD_TS_IP PUBLIC_URL}
url=${2:?usage: github-b.sh PROD_TS_IP PUBLIC_URL}
R=bjaksic84/SysSec-baseline
lab=$HOME/syssec-lab
mkdir -p "$lab"
chmod 700 "$lab"
umask 077

if [ ! -s "$lab/b_deploy" ]; then
	ssh-keygen -q -t ed25519 -N '' -C deploy-baseline -f "$lab/b_deploy"
fi
gh secret set SSH_KEY -R "$R" <"$lab/b_deploy"

if [ ! -s "$lab/b_ts_authkey" ]; then
	printf 'Paste the REUSABLE Tailscale auth key (hidden), then Enter: '
	read -rs key
	echo
	printf '%s\n' "$key" >"$lab/b_ts_authkey"
	unset key
fi
gh secret set TS_AUTHKEY -R "$R" <"$lab/b_ts_authkey"

openssl rand -hex 24 | gh secret set POSTGRES_PASSWORD -R "$R"
openssl rand -hex 24 | gh secret set VALKEY_PASSWORD -R "$R"
openssl rand -base64 32 | gh secret set GLAS_SECRET_KEYS -R "$R"

printf 'CANARY-B-%s\n' "$(openssl rand -hex 8)" >"$lab/canary_b"
gh secret set CANARY_SECRET -R "$R" <"$lab/canary_b"

gh variable set PROD_HOST -R "$R" --body "$host"
gh variable set PUBLIC_URL -R "$R" --body "$url"

echo "github-b: secrets and variables set:"
gh secret list -R "$R"
gh variable list -R "$R"
echo
echo "Copy this PUBLIC key to m6 (it is not secret):"
cat "$lab/b_deploy.pub"
