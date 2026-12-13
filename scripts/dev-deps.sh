#!/usr/bin/env bash
# Postgres and Valkey in containers, for `make run` and `make test-integration`
# (D-036). CI runs the same Make target.
#
#   dev-deps.sh run-up            start or reuse the make run containers
#   dev-deps.sh run-down          stop and remove them; the database volume stays
#   dev-deps.sh test [7.2] [8]    integration tests against fresh containers,
#                                 once per Valkey version (default: both);
#                                 TESTFLAGS adds go test flags, such as -run X -v
#
# Rules this script keeps:
# - It creates, stops and removes only containers it names: glas-run-* and
#   glas-test-*. Other containers on the machine are never touched.
# - Ports are published on 127.0.0.1 only, on a port Docker picks.
# - Secrets are generated with openssl into .dev/ (git-ignored, mode 0700) and
#   never printed. Containers read them from mounted files, so no password
#   shows up in `docker inspect` or a process list.
# - Runs on macOS (bash 3.2, BSD tools) and Ubuntu: no GNU-only flags.
set -Eeuo pipefail

# Pinned by the digest of each multi-arch index (D-043). Check one with:
#   docker buildx imagetools inspect postgres:16.15
POSTGRES_IMAGE=postgres:16.15@sha256:5db6dac2ef5dcff512f4f00a009c3c332b9f2f28f24277175bf3e4a3d02ef83a
VALKEY_7_2_IMAGE=valkey/valkey:7.2.15@sha256:828b1cbb1c258e02b9cd9588063fa997e097444e610d3f3c00d43e21400e2b8d
VALKEY_8_IMAGE=valkey/valkey:8.1.11@sha256:8f836008e0986c36adf50da714c7060cf689dbb335f61fe077939d90fa650809

GO=${GO:-go}
cd "$(dirname "$0")/.."
DEV="$(pwd)/.dev"

die() {
	echo "dev-deps: $*" >&2
	exit 1
}

usage() {
	sed -n '2,10p' "$0" | sed 's/^# \{0,1\}//' >&2
	exit 2
}

valkey_image() {
	case "$1" in
	7.2) echo "$VALKEY_7_2_IMAGE" ;;
	8) echo "$VALKEY_8_IMAGE" ;;
	*) die "unknown Valkey version '$1'; use 7.2 or 8" ;;
	esac
}

# secret FILE: a random hex secret in FILE. With "keep", an existing file is
# left alone. Hex needs no escaping in a URL or a config file.
secret() {
	if [ "${2:-}" = keep ] && [ -s "$1" ]; then
		return
	fi
	(umask 077 && openssl rand -hex 24 >"$1")
}

# mountable FILE: readable by the container's own non-root user. The parent
# directory stays 0700, so other users on this machine still can't read it.
mountable() {
	chmod 0644 "$1"
}

# valkey_conf PASSWORD_FILE CONF_FILE [persist]: a config file that sets the
# password. printf is a shell builtin, so the password never appears in a
# process list. With persist, Valkey keeps an append-only file, as spec
# section 5 has it, in the container's own /tmp: it survives a restart of
# the container (sessions and streams stay), and goes with make run-down.
valkey_conf() {
	local pw persist='appendonly no\n'
	pw=$(cat "$1")
	if [ "${3:-}" = persist ]; then
		persist='appendonly yes\nappendfsync everysec\ndir /tmp\n'
	fi
	(umask 077 && printf "requirepass %s\n${persist}save \"\"\n" "$pw" >"$2")
	mountable "$2"
}

# free_port: a loopback port nothing listens on, from the dynamic range. A
# container published on a fixed port keeps it across a restart, where an
# ephemeral one (-p 127.0.0.1::PORT) can move and leave glas with a stale URL.
free_port() {
	local p i=0
	while [ "$i" -lt 100 ]; do
		p=$((49152 + RANDOM % 16000))
		if ! (exec 3<>"/dev/tcp/127.0.0.1/$p") 2>/dev/null; then
			echo "$p"
			return
		fi
		i=$((i + 1))
	done
	die "found no free loopback port"
}

running() {
	[ "$(docker inspect --type container --format '{{.State.Running}}' "$1" 2>/dev/null || true)" = true ]
}

exists() {
	docker inspect --type container "$1" >/dev/null 2>&1
}

# same_image CONTAINER IMAGE: an existing container must run the pinned image.
# After a pin changes, the old one is stopped with a clear message instead of
# being reused.
same_image() {
	local have
	have=$(docker inspect --type container --format '{{.Config.Image}}' "$1" 2>/dev/null || true)
	if [ -n "$have" ] && [ "$have" != "$2" ]; then
		die "$1 runs $have, but this script pins $2.
Run make run-down, then make run again; the data stays in the volume $RUN_VOLUME"
	fi
}

# recreate_if_ephemeral CONTAINER PORT: removes a make run container whose
# port was published without a fixed host port, so run_up makes it again
# with one. Only glas-run-* containers come here, and their data is in a
# volume (Postgres) or rebuildable (Valkey).
recreate_if_ephemeral() {
	local hp
	exists "$1" || return 0
	hp=$(docker inspect --type container --format "{{(index (index .HostConfig.PortBindings \"$2/tcp\") 0).HostPort}}" "$1" 2>/dev/null || true)
	if [ -z "$hp" ] || [ "$hp" = 0 ]; then
		echo "dev-deps: $1 publishes a port that can move on restart; making it again (data stays)"
		docker rm -f "$1" >/dev/null
	fi
}

# host_port CONTAINER PORT: the loopback port Docker published.
host_port() {
	local hp
	hp=$(docker port "$1" "$2/tcp" | head -n 1)
	[ -n "$hp" ] || die "$1 publishes no port for $2"
	echo "${hp##*:}"
}

# wait_postgres CONTAINER USER: TCP inside the container, so the image's
# temporary init server, which listens on no TCP port, doesn't count as ready.
wait_postgres() {
	local i=0
	while [ "$i" -lt 60 ]; do
		if docker exec "$1" pg_isready -q -h 127.0.0.1 -U "$2" >/dev/null 2>&1; then
			return
		fi
		sleep 1
		i=$((i + 1))
	done
	die "$1 did not become ready within 60 s; see: docker logs $1"
}

# wait_valkey CONTAINER: an unauthenticated PING answers NOAUTH once the
# server is up, which is all this needs to know.
wait_valkey() {
	local i=0 out
	while [ "$i" -lt 30 ]; do
		out=$(docker exec "$1" valkey-cli ping 2>&1 || true)
		case "$out" in
		*PONG* | *NOAUTH*) return ;;
		esac
		sleep 1
		i=$((i + 1))
	done
	die "$1 did not become ready within 30 s; see: docker logs $1"
}

# --- make run ----------------------------------------------------------------

RUN_DIR="$DEV/run"
RUN_PG=glas-run-postgres
RUN_VALKEY=glas-run-valkey
RUN_VOLUME=glas-run-pgdata

run_up() {
	mkdir -p "$RUN_DIR"
	chmod 0700 "$DEV" "$RUN_DIR"

	# The database keeps the password it was created with.
	if [ ! -s "$RUN_DIR/postgres_password" ] && docker volume inspect "$RUN_VOLUME" >/dev/null 2>&1; then
		die "the volume $RUN_VOLUME exists, but .dev/run/postgres_password is gone, so the password is unknown.
Restore the file, or remove the volume and its data yourself: docker volume rm $RUN_VOLUME"
	fi
	secret "$RUN_DIR/postgres_password" keep
	mountable "$RUN_DIR/postgres_password"
	secret "$RUN_DIR/valkey_password" keep
	valkey_conf "$RUN_DIR/valkey_password" "$RUN_DIR/valkey.conf" persist
	if [ ! -s "$RUN_DIR/secret_keys" ]; then
		(umask 077 && openssl rand -base64 32 >"$RUN_DIR/secret_keys")
	fi

	same_image "$RUN_PG" "$POSTGRES_IMAGE"
	same_image "$RUN_VALKEY" "$VALKEY_8_IMAGE"
	# A container from before fixed ports is made again; the database stays
	# in its volume, as after make run-down.
	recreate_if_ephemeral "$RUN_PG" 5432
	recreate_if_ephemeral "$RUN_VALKEY" 6379
	if running "$RUN_PG"; then
		:
	elif exists "$RUN_PG"; then
		docker start "$RUN_PG" >/dev/null
	else
		docker run -d --name "$RUN_PG" \
			-p "127.0.0.1:$(free_port):5432" \
			-v "$RUN_VOLUME:/var/lib/postgresql/data" \
			-v "$RUN_DIR/postgres_password:/run/secrets/postgres_password:ro" \
			-e POSTGRES_USER=glas -e POSTGRES_DB=glas \
			-e POSTGRES_PASSWORD_FILE=/run/secrets/postgres_password \
			"$POSTGRES_IMAGE" >/dev/null
	fi

	if running "$RUN_VALKEY"; then
		:
	elif exists "$RUN_VALKEY"; then
		docker start "$RUN_VALKEY" >/dev/null
	else
		docker run -d --name "$RUN_VALKEY" \
			-p "127.0.0.1:$(free_port):6379" \
			-v "$RUN_DIR/valkey.conf:/etc/valkey/valkey.conf:ro" \
			"$VALKEY_8_IMAGE" valkey-server /etc/valkey/valkey.conf >/dev/null
	fi

	wait_postgres "$RUN_PG" glas
	wait_valkey "$RUN_VALKEY"

	# Ports can change when a container restarts, so the URLs are rewritten.
	# Each lookup is its own assignment: set -e stops the script when one
	# fails, which it wouldn't inside another command's arguments.
	local pg_pw valkey_pw pg_port valkey_port
	pg_pw=$(cat "$RUN_DIR/postgres_password")
	valkey_pw=$(cat "$RUN_DIR/valkey_password")
	pg_port=$(host_port "$RUN_PG" 5432)
	valkey_port=$(host_port "$RUN_VALKEY" 6379)
	(umask 077 &&
		printf 'postgres://glas:%s@127.0.0.1:%s/glas?sslmode=disable\n' "$pg_pw" "$pg_port" >"$RUN_DIR/database_url" &&
		printf 'redis://:%s@127.0.0.1:%s/0\n' "$valkey_pw" "$valkey_port" >"$RUN_DIR/redis_url")
	echo "dev-deps: $RUN_PG and $RUN_VALKEY are up on 127.0.0.1; URLs in .dev/run/"
}

run_down() {
	docker rm -f "$RUN_PG" "$RUN_VALKEY" >/dev/null 2>&1 || true
	echo "dev-deps: removed $RUN_PG and $RUN_VALKEY; the volume $RUN_VOLUME keeps the data"
}

# --- make test-integration ---------------------------------------------------

TEST_DIR="$DEV/test"
TEST_PG=glas-test-postgres
# The test containers carry the PID of the run that started them, so a run
# removes only its own, and refuses to start while another run still lives.
OWNER_LABEL=org.glas.dev-deps.pid

test_containers() {
	echo "$TEST_PG glas-test-valkey-7.2 glas-test-valkey-8"
}

# other_run: the PID of another live run that owns a test container, if any.
other_run() {
	local name pid
	for name in $(test_containers); do
		pid=$(docker inspect --type container --format "{{index .Config.Labels \"$OWNER_LABEL\"}}" "$name" 2>/dev/null || true)
		if [ -n "$pid" ] && [ "$pid" != "$$" ] && kill -0 "$pid" 2>/dev/null; then
			echo "$pid"
			return
		fi
	done
}

# remove_leftovers: test containers whose run is gone, killed with kill -9.
remove_leftovers() {
	# shellcheck disable=SC2046 # one word per container name
	docker rm -f $(test_containers) >/dev/null 2>&1 || true
}

# remove_own_test_containers: only this run's, by its label.
remove_own_test_containers() {
	local ids
	ids=$(docker ps -aq --filter "label=$OWNER_LABEL=$$" --filter name=glas-test- 2>/dev/null || true)
	if [ -n "$ids" ]; then
		# shellcheck disable=SC2086 # one word per container ID
		docker rm -f $ids >/dev/null 2>&1 || true
	fi
}

run_tests() {
	local versions v image status pg_pw valkey_pw pg_port valkey_port pg_url
	versions=${*:-7.2 8}
	for v in $versions; do
		valkey_image "$v" >/dev/null
	done

	local other
	other=$(other_run)
	if [ -n "$other" ]; then
		die "another make test-integration (pid $other) is using the glas-test-* containers; wait for it to finish"
	fi
	remove_leftovers
	trap remove_own_test_containers EXIT
	trap 'exit 130' INT TERM

	mkdir -p "$TEST_DIR"
	chmod 0700 "$DEV" "$TEST_DIR"
	secret "$TEST_DIR/postgres_password"
	mountable "$TEST_DIR/postgres_password"
	secret "$TEST_DIR/valkey_password"
	valkey_conf "$TEST_DIR/valkey_password" "$TEST_DIR/valkey.conf"

	# Throwaway data: tmpfs, and no fsync.
	docker run -d --rm --name "$TEST_PG" --label "$OWNER_LABEL=$$" \
		-p 127.0.0.1::5432 \
		--tmpfs /var/lib/postgresql/data \
		-v "$TEST_DIR/postgres_password:/run/secrets/postgres_password:ro" \
		-e POSTGRES_PASSWORD_FILE=/run/secrets/postgres_password \
		"$POSTGRES_IMAGE" \
		postgres -c fsync=off -c synchronous_commit=off -c full_page_writes=off -c max_connections=300 >/dev/null
	for v in $versions; do
		image=$(valkey_image "$v")
		docker run -d --rm --name "glas-test-valkey-$v" --label "$OWNER_LABEL=$$" \
			-p 127.0.0.1::6379 \
			-v "$TEST_DIR/valkey.conf:/etc/valkey/valkey.conf:ro" \
			"$image" valkey-server /etc/valkey/valkey.conf >/dev/null
	done

	wait_postgres "$TEST_PG" postgres
	for v in $versions; do
		wait_valkey "glas-test-valkey-$v"
	done

	pg_pw=$(cat "$TEST_DIR/postgres_password")
	valkey_pw=$(cat "$TEST_DIR/valkey_password")
	pg_port=$(host_port "$TEST_PG" 5432)
	pg_url="postgres://postgres:$pg_pw@127.0.0.1:$pg_port/postgres?sslmode=disable"

	status=0
	# TESTFLAGS is split into go test flags on purpose, but never globbed:
	# -run 'Test.*' must reach go test as written.
	set -f
	# shellcheck disable=SC2086
	for v in $versions; do
		valkey_port=$(host_port "glas-test-valkey-$v" 6379)
		echo "== integration tests: Postgres 16, Valkey $v"
		GLAS_TEST_DATABASE_URL=$pg_url \
			GLAS_TEST_REDIS_URL="redis://:$valkey_pw@127.0.0.1:$valkey_port/0" \
			GLAS_TEST_POSTGRES_VERSION=16 \
			GLAS_TEST_VALKEY_VERSION=$v \
			CGO_ENABLED=1 "$GO" test -race -shuffle=on -count=1 -tags integration ${TESTFLAGS:-} ./... || status=1
	done
	set +f
	return $status
}

command -v docker >/dev/null 2>&1 || die "docker not found; install Docker (see README.md)"
command -v openssl >/dev/null 2>&1 || die "openssl not found"

case "${1:-}" in
run-up) run_up ;;
run-down) run_down ;;
test)
	shift
	run_tests "$@"
	;;
*) usage ;;
esac
