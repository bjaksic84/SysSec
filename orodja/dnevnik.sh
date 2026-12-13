#!/usr/bin/env bash
# orodja/dnevnik.sh REPO RUN_ID NAME      (on the Mac, with gh)
#
# Saves the full log of one workflow run as evidence, to
# ~/syssec-lab/dokazi/NAME.log, plus the run's jobs and timings as JSON.
#   orodja/dnevnik.sh SysSec-baseline 1234567890 e1-b
set -Eeuo pipefail
repo=${1:?usage: dnevnik.sh REPO RUN_ID NAME}
run=${2:?usage: dnevnik.sh REPO RUN_ID NAME}
name=${3:?usage: dnevnik.sh REPO RUN_ID NAME}
out=$HOME/syssec-lab/dokazi
mkdir -p "$out"
gh run view "$run" -R "bjaksic84/$repo" --json databaseId,workflowName,event,headBranch,headSha,status,conclusion,createdAt,updatedAt,url,jobs >"$out/$name.json"
gh run view "$run" -R "bjaksic84/$repo" --log >"$out/$name.log" 2>&1 || true
echo "saved $out/$name.log ($(wc -l <"$out/$name.log") lines) and $name.json"
