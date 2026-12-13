#!/usr/bin/env bash
# napad/e4/izvleci.sh RUN_ID      (on the Mac, with gh and age)
#
# E4 (hardened): takes the age-encrypted OIDC token out of a deploy run's
# log, decrypts it with the Mac's key to ~/syssec-lab/e4_token (0600) and
# prints the claims the job printed. The token is never printed.
set -Eeuo pipefail
run=${1:?usage: izvleci.sh RUN_ID}
lab=$HOME/syssec-lab
umask 077
log=$(gh run view "$run" -R bjaksic84/SysSec --log)
printf '%s\n' "$log" | grep -E '(sub|aud|environment|job_workflow_ref|iat|exp|exp - iat): ' | sed -E 's/^.*[0-9]Z //'
printf '%s\n' "$log" | sed -n '/BEGIN AGE ENCRYPTED FILE/,/END AGE ENCRYPTED FILE/p' |
	sed -E 's/^.*[0-9]Z //' >"$lab/e4_token.age"
age -d -i "$lab/age.key" -o "$lab/e4_token" "$lab/e4_token.age"
echo "decrypted to $lab/e4_token ($(wc -c <"$lab/e4_token") bytes) at $(date -u +%Y-%m-%dT%H:%M:%SZ)"
