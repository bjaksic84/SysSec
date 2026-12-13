#!/usr/bin/env bash
# gen-secrets.sh DIR [TLS_NAME]
#
# Makes the stack's secrets and a self-signed TLS certificate in DIR/secrets
# and DIR/tls, where they stay: the host (or the CI runner) generates them,
# nothing copies them anywhere, and nothing prints them. Files that already
# exist are kept, so running it again changes nothing.
#
# The directories are 0700 and root's (or the runner's); the files inside
# are 0644 because Compose bind-mounts each one into a container whose own
# non-root user (postgres, valkey, glas) must read it. Through the 0700
# directory, no other user on the host can.
set -Eeuo pipefail

dir=${1:?usage: gen-secrets.sh DIR [TLS_NAME]}
tls_name=${2:-localhost}

umask 077
mkdir -p "$dir/secrets" "$dir/tls"
chmod 0700 "$dir/secrets" "$dir/tls"
s="$dir/secrets"

rand() { openssl rand -hex 24; }

if [ ! -s "$s/postgres_password" ]; then
	rand >"$s/postgres_password"
fi
if [ ! -s "$s/valkey_password" ]; then
	rand >"$s/valkey_password"
fi
pg=$(cat "$s/postgres_password")
vk=$(cat "$s/valkey_password")

# Hex passwords need no escaping in a URL or in valkey.conf.
printf 'postgres://glas:%s@postgres:5432/glas?sslmode=disable\n' "$pg" >"$s/database_url"
printf 'redis://:%s@valkey:6379/0\n' "$vk" >"$s/redis_url"
printf 'requirepass %s\nappendonly yes\ndir /data\n' "$vk" >"$s/valkey.conf"
if [ ! -s "$s/secret_keys" ]; then
	openssl rand -base64 32 >"$s/secret_keys"
fi
chmod 0644 "$s/postgres_password" "$s/database_url" "$s/redis_url" "$s/valkey.conf" "$s/secret_keys"
chmod 0600 "$s/valkey_password"

if [ ! -s "$dir/tls/cert.pem" ]; then
	san="DNS:localhost,IP:127.0.0.1"
	case "$tls_name" in
	localhost) ;;
	*[!0-9.]*) san="DNS:$tls_name,$san" ;;
	*) san="IP:$tls_name,$san" ;;
	esac
	openssl req -x509 -newkey rsa:2048 -nodes -days 90 \
		-subj "/CN=$tls_name" -addext "subjectAltName=$san" \
		-keyout "$dir/tls/key.pem" -out "$dir/tls/cert.pem" 2>/dev/null
	chmod 0644 "$dir/tls/cert.pem"
	chmod 0600 "$dir/tls/key.pem"
fi

echo "gen-secrets: secrets and certificate are in $dir (not printed)"
