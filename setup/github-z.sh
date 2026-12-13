#!/usr/bin/env bash
# setup/github-z.sh PROD_TS_IP TS_CLIENT_ID TS_AUDIENCE     (on the Mac, with gh)
#
# The hardened repository's settings. No deploy secret is stored: the
# Tailscale client ID and audience are not secrets (Tailscale says so), and
# the only secret is the experiment's canary.
# - the environment production: one required reviewer (bjaksic84, who may
#   approve his own runs, since he is the only maintainer) and only the
#   branch main may deploy
# - GITHUB_TOKEN read-only by default; workflows can't approve pull requests
# - secret scanning with push protection
# - variables for deploy.yml and the E4 recipient (age key in ~/syssec-lab)
set -Eeuo pipefail

host=${1:?usage: github-z.sh PROD_TS_IP TS_CLIENT_ID TS_AUDIENCE}
client_id=${2:?usage: github-z.sh PROD_TS_IP TS_CLIENT_ID TS_AUDIENCE}
audience=${3:?usage: github-z.sh PROD_TS_IP TS_CLIENT_ID TS_AUDIENCE}
R=bjaksic84/SysSec
lab=$HOME/syssec-lab
mkdir -p "$lab"
chmod 700 "$lab"
umask 077

uid=$(gh api users/bjaksic84 --jq .id)
gh api -X PUT "repos/$R/environments/production" --input - >/dev/null <<EOF
{"wait_timer": 0, "prevent_self_review": false,
 "reviewers": [{"type": "User", "id": $uid}],
 "deployment_branch_policy": {"protected_branches": false, "custom_branch_policies": true}}
EOF
gh api "repos/$R/environments/production/deployment-branch-policies" --jq '.branch_policies[].name' | grep -qx main ||
	gh api -X POST "repos/$R/environments/production/deployment-branch-policies" -f name=main -f type=branch >/dev/null

gh api -X PUT "repos/$R/actions/permissions/workflow" \
	-f default_workflow_permissions=read -F can_approve_pull_request_reviews=false

gh api -X PATCH "repos/$R" --input - >/dev/null <<'EOF'
{"security_and_analysis": {"secret_scanning": {"status": "enabled"},
 "secret_scanning_push_protection": {"status": "enabled"}}}
EOF

if [ ! -s "$lab/age.key" ]; then
	age-keygen -o "$lab/age.key" 2>/dev/null
fi
recipient=$(age-keygen -y "$lab/age.key")

gh variable set PROD_HOST -R "$R" --body "$host"
gh variable set TS_CLIENT_ID -R "$R" --body "$client_id"
gh variable set TS_AUDIENCE -R "$R" --body "$audience"
gh variable set E4_AGE_RECIPIENT -R "$R" --body "$recipient"

printf 'CANARY-Z-%s\n' "$(openssl rand -hex 8)" >"$lab/canary_z"
gh secret set CANARY_SECRET -R "$R" <"$lab/canary_z"

echo "github-z: done."
gh api "repos/$R/environments/production" --jq '{reviewers: [.protection_rules[].reviewers[]?.reviewer.login], prevent_self_review: [.protection_rules[].prevent_self_review], branch_policy: .deployment_branch_policy}'
gh api "repos/$R" --jq '.security_and_analysis'
gh variable list -R "$R"
gh secret list -R "$R"
