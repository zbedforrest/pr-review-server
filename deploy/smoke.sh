#!/usr/bin/env bash
# Usage: deploy/smoke.sh <base-url> [revision]
# HTTP checks against base-url; with a revision, also waits for its startup log
# lines and fails on any ERROR it logged. Prints counts only: logs are public.
set -euo pipefail
url=${1:?base url}
revision=${2:-}

expect() {
	local path=$1 want=$2 got=""
	for _ in $(seq 1 10); do
		got=$(curl -s -o /dev/null -w '%{http_code}' --max-time 20 "$url$path" || true)
		[[ $got == "$want" ]] && { echo "ok   $path $got"; return 0; }
		sleep 15
	done
	echo "FAIL $path got $got, want $want"
	return 1
}

expect /health 200
expect / 200
expect /api/prs 401

[[ -z $revision ]] && exit 0

filter="resource.type=\"cloud_run_revision\" AND resource.labels.service_name=\"${SERVICE:?}\" AND resource.labels.revision_name=\"$revision\""
count() {
	gcloud logging read "$filter AND $1" --project "${PROJECT:?}" --freshness=30m --limit=50 --format='value(insertId)' | wc -l | tr -d ' '
}
for _ in $(seq 1 18); do
	db=$(count 'textPayload:"PostgreSQL database initialized"')
	leader=$(count 'textPayload:"acquired poller leadership"')
	[[ $db -gt 0 && $leader -gt 0 ]] && break
	sleep 10
done
errors=$(count 'severity>=ERROR')
echo "logs: db_init=$db leader=$leader errors=$errors"
[[ $db -gt 0 && $leader -gt 0 && $errors -eq 0 ]]
