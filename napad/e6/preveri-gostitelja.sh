#!/usr/bin/env bash
# napad/e6/preveri-gostitelja.sh glas-b|glas      (as root, on the production VM)
#
# E6, part 2: the host's own view. The ufw rules, what Docker publishes,
# and whether postgres answers from inside the nginx container's network
# (an attacker who took over the proxy).
set -Eeuo pipefail
project=${1:?usage: preveri-gostitelja.sh glas-b|glas}

echo "--- ufw"
ufw status verbose | sed -n '1,30p'
echo "--- published ports ($project)"
docker ps --filter "label=com.docker.compose.project=$project" --format '{{.Names}}\t{{.Ports}}'
echo "--- networks of the nginx container"
nginx=$(docker ps -q --filter "label=com.docker.compose.project=$project" --filter "label=com.docker.compose.service=nginx")
docker inspect -f '{{range $k, $v := .NetworkSettings.Networks}}{{$k}} {{end}}' "$nginx"
echo "--- pg_isready -h postgres from the nginx container's network"
pg=$(docker ps --filter "label=com.docker.compose.project=$project" --filter "label=com.docker.compose.service=postgres" --format '{{.Image}}')
set +e
docker run --rm --network "container:$nginx" "$pg" pg_isready -h postgres -p 5432 -t 3
echo "pg_isready exit code: $? (0 = reachable, 2 = no response)"
