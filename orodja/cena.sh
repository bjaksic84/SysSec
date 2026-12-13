#!/usr/bin/env bash
# orodja/cena.sh       (on the Mac, with gh)
#
# Criterion 4, the cost of the measures: the last 5 successful runs of ci
# and release in each repository, with every job's start and end, saved to
# ~/syssec-lab/dokazi/cena/. Prints, per workflow, the median runner time
# (the sum of the jobs' durations). A deploy job that waits for approval
# starts only when it is approved, so the wait is not in its duration; the
# approval counts as a manual step instead.
set -Eeuo pipefail
out=$HOME/syssec-lab/dokazi/cena
mkdir -p "$out"
rm -f "$out"/*.json
for repo in SysSec-baseline SysSec; do
	for wf in ci.yml release.yml; do
		for id in $(gh run list -R "bjaksic84/$repo" -w "$wf" -s success -L 5 --json databaseId --jq '.[].databaseId'); do
			gh run view "$id" -R "bjaksic84/$repo" --json databaseId,createdAt,updatedAt,jobs >"$out/$repo--$wf--$id.json"
		done
	done
done
python3 - "$out" <<'EOF'
import glob, json, os, statistics, sys
from datetime import datetime
def t(s): return datetime.fromisoformat(s.replace("Z", "+00:00"))
rows = {}
for f in sorted(glob.glob(os.path.join(sys.argv[1], "*.json"))):
    repo, wf, _ = os.path.basename(f).split("--")
    r = json.load(open(f))
    jobs = [j for j in r["jobs"] if j.get("startedAt") and j.get("completedAt")]
    runner = sum((t(j["completedAt"]) - t(j["startedAt"])).total_seconds() for j in jobs)
    rows.setdefault((repo, wf), []).append(runner)
for (repo, wf), v in sorted(rows.items()):
    print(f"{repo:16} {wf:12} n={len(v)}  median runner time {statistics.median(v):6.0f} s  ({', '.join(f'{x:.0f}' for x in v)})")
EOF
