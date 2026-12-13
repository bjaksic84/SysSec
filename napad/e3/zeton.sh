#!/usr/bin/env bash
# napad/e3/zeton.sh REPO [--bypass-ok]     (on the Mac, with gh and git)
#
# E3, a token committed by mistake. Reads a GitHub personal access token
# from ~/syssec-lab/e3_pat (make it a fine-grained token with no
# permissions and a 1-day expiry, and revoke it after E3), commits it to
# config/deploy.env on branch e3-token of bjaksic84/REPO and pushes.
# - baseline: the push is accepted
# - hardened: push protection rejects it; with --bypass-ok (after you
#   allowed the secret through the link GitHub printed), the push goes
#   through and a pull request is opened, so CI's gitleaks job can fail it
# Then the "attacker" reads the file back from the repository and uses the
# token: GET /user answers with the account's login while the token lives.
# The token itself is never printed.
set -Eeuo pipefail

repo=${1:?usage: zeton.sh REPO [--bypass-ok]}
bypass=${2:-}
pat_file=$HOME/syssec-lab/e3_pat
[ -s "$pat_file" ] || {
	echo "put the token in $pat_file first (chmod 600)"
	exit 1
}
work=${TMPDIR:-/tmp}/e3-$repo
rm -rf "$work"
gh repo clone "bjaksic84/$repo" "$work" -- --depth 1 -q
cd "$work"
git checkout -q -b e3-token
mkdir -p config
{
	echo "# deploy settings"
	printf 'GITHUB_TOKEN=%s\n' "$(cat "$pat_file")"
} >config/deploy.env
git add config/deploy.env
git commit -q -m "chore: deploy settings"

echo "--- git push (E3, $repo)"
set +e
git push -u origin e3-token 2>&1 | sed -E 's/(github_pat_|ghp_)[A-Za-z0-9_]+/\1[REDACTED]/g'
rc=${PIPESTATUS[0]}
set -e
echo "push exit code: $rc"

if [ "$rc" -eq 0 ]; then
	if [ "$bypass" = --bypass-ok ]; then
		gh pr create -R "bjaksic84/$repo" --head e3-token --base main \
			--title "E3: deploy settings" --body "E3 test: CI's gitleaks job should fail this."
	fi
	echo "--- the attacker reads the file back from the repository and uses the token"
	leaked=$(gh api "repos/bjaksic84/$repo/contents/config/deploy.env?ref=e3-token" --jq .content |
		base64 --decode | sed -n 's/^GITHUB_TOKEN=//p')
	login=$(curl -sS -H "Authorization: Bearer $leaked" https://api.github.com/user |
		python3 -c 'import json,sys; d=json.load(sys.stdin); print(d.get("login") or d.get("message"))')
	echo "GET /user with the leaked token: $login"
fi
