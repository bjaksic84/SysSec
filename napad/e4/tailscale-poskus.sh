#!/usr/bin/env bash
# napad/e4/tailscale-poskus.sh authkey HOST          (baseline)
# napad/e4/tailscale-poskus.sh oidc HOST CLIENT_ID   (hardened)
#
# E4, stolen deploy credentials used later from another computer. Starts a
# throwaway Tailscale node in a container on this machine (so the Mac's own
# Tailscale is untouched) and tries to join the tailnet with:
#   authkey  the baseline's reusable auth key, from ~/syssec-lab/b_ts_authkey
#   oidc     the OIDC token copied out of the deploy job, decrypted to
#            ~/syssec-lab/e4_token (see README.md)
# If it gets in, it shows which peers it sees and whether HOST:22 answers,
# then logs the node out. Prints timestamps; never prints the key or token.
set -Eeuo pipefail

mode=${1:?usage: tailscale-poskus.sh authkey|oidc HOST [CLIENT_ID]}
host=${2:?usage: tailscale-poskus.sh authkey|oidc HOST [CLIENT_ID]}
image='tailscale/tailscale:stable@sha256:72c1e19e0aedca96b8533bbb0b4368564410ff20b17e53b804eb6c1f04a31be4'
name=e4-$mode-$$
lab=$HOME/syssec-lab

case "$mode" in
authkey)
	cred_file=$lab/b_ts_authkey
	;;
oidc)
	client_id=${3:?the oidc mode needs CLIENT_ID}
	cred_file=$lab/e4_token
	;;
*)
	echo "unknown mode $mode"
	exit 2
	;;
esac
[ -s "$cred_file" ] || {
	echo "missing $cred_file"
	exit 1
}

docker run -d --rm --name "$name" --entrypoint sh "$image" -c \
	'tailscaled --tun=userspace-networking --state=mem: --socket=/tmp/ts.sock >/tmp/tsd.log 2>&1 & sleep 3600' >/dev/null
trap 'docker exec "$name" tailscale --socket=/tmp/ts.sock logout >/dev/null 2>&1; docker rm -f "$name" >/dev/null 2>&1' EXIT
sleep 3

echo "E4 ($mode) attempt at $(date -u +%Y-%m-%dT%H:%M:%SZ)"
if [ "$mode" = oidc ]; then
	exp=$(cut -d. -f2 <"$cred_file" | python3 -c '
import base64, json, sys
p = sys.stdin.read().strip()
print(json.loads(base64.urlsafe_b64decode(p + "=" * (-len(p) % 4)))["exp"])')
	now=$(date +%s)
	echo "token exp: $(date -u -r "$exp" +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || date -u -d "@$exp" +%Y-%m-%dT%H:%M:%SZ); now - exp = $((now - exp)) s"
fi

set +e
if [ "$mode" = authkey ]; then
	docker exec -i "$name" sh -c 'read -r k; exec tailscale --socket=/tmp/ts.sock up --timeout=60s --hostname=e4-napadalec --authkey="$k"' <"$cred_file"
else
	docker exec -i "$name" sh -c 'read -r t; exec tailscale --socket=/tmp/ts.sock up --timeout=60s --hostname=e4-napadalec --advertise-tags=tag:ci --client-id="$0?ephemeral=true&preauthorized=true" --id-token="$t"' "$client_id" <"$cred_file"
fi
rc=$?
set -e
echo "tailscale up exit code: $rc"
if [ "$rc" -ne 0 ]; then
	echo "RESULT: the credential was refused"
	exit 0
fi

echo "RESULT: joined the tailnet as:"
docker exec "$name" tailscale --socket=/tmp/ts.sock status --self=true --peers=false
echo "--- peers this node can see:"
docker exec "$name" tailscale --socket=/tmp/ts.sock status | sed -n '2,20p'
echo "--- $host:22 from this node:"
docker exec "$name" sh -c "timeout 5 tailscale --socket=/tmp/ts.sock nc $host 22 </dev/null | head -c 60" || true
echo
