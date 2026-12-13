#!/usr/bin/env bash
# ci-smoke.sh IMAGE
#
# The temporary test environment: the whole stack from compose.yaml, started
# on the CI runner with fresh secrets, checked, and removed. It checks that
# the app answers through nginx over TLS, that 8081 is not reachable from
# the host, and that the database is unreachable from the proxy.
set -Eeuo pipefail

image=${1:?usage: ci-smoke.sh IMAGE}
here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)

"$here/gen-secrets.sh" "$work" localhost
cp "$here/compose.yaml" "$here/nginx.conf" "$work/"
printf 'GLAS_IMAGE=%s\nGLAS_PUBLIC_URL=https://localhost\n' "$image" >"$work/glas.env"
cd "$work"
dc() { docker compose --env-file glas.env "$@"; }
cleanup() {
	dc --profile migrate down -v --remove-orphans >/dev/null 2>&1 || true
}
trap cleanup EXIT

dc run --rm migrate
dc up -d --wait --wait-timeout 180

echo "--- GET https://localhost/ through nginx"
headers=$(curl -fsSk --max-time 10 -D - -o /dev/null https://localhost/)
echo "$headers" | grep -i -E '^(HTTP/|x-glas-version|strict|content-security)' || true
echo "$headers" | grep -qi '^x-glas-version:' || {
	echo "FAIL: no X-Glas-Version header"
	exit 1
}

echo "--- 8081 must not be reachable from the host"
if curl -fsS --max-time 3 http://127.0.0.1:8081/livez >/dev/null 2>&1; then
	echo "FAIL: 8081 answers on the host"
	exit 1
fi
echo "OK: 8081 is not published"

echo "--- postgres must be unreachable from nginx"
pg_image=$(dc config --images | grep '^postgres:')
nginx_id=$(dc ps -q nginx)
set +e
docker run --rm --network "container:$nginx_id" "$pg_image" pg_isready -h postgres -p 5432 -t 3
rc=$?
set -e
if [ "$rc" -eq 0 ]; then
	echo "FAIL: postgres answers from the nginx container"
	exit 1
fi
echo "OK: pg_isready from nginx's network exited $rc (no connection)"
echo "smoke test passed"
