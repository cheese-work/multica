#!/usr/bin/env bash
# Record the required-check evidence admission.mjs verifies, once every
# required check for the commit has a final result.
#
# cd-qualification finishes long before CI's `backend` does — `backend` is a
# `needs:`-gated job, so its check run does not even exist until the jobs it
# aggregates are done. Snapshotting on cd-qualification's completion therefore
# recorded a running check as a failure (run 35822016641). This re-reads the
# check runs until `admission.mjs pending` reports nothing left to wait for,
# then keeps that snapshot. Terminal results, failures included, end the wait
# immediately and still fail admission; a check still pending at the deadline
# is recorded as-is and admission refuses it. Nothing here excuses a check.
#
# Several workflow runs can report the same check name on one commit: the push
# CI that gates the deploy, and later the nightly `schedule` CI of the same
# SHA. A scheduled run is a re-test, not the gate, so its result never
# replaces a push-gate result for the same name: a flaky nightly failure on an
# already-green SHA must not retract the deploy's admission (CHE-12645). A
# failing push-gate run is still recorded as the failure it is, and a name
# with only scheduled runs still takes the newest of them.
#
# usage: record-checks.sh <source-sha> <output>
# env:   GITHUB_REPOSITORY, GH_TOKEN,
#        CHECKS_WAIT_SECONDS (default 3600), CHECKS_POLL_SECONDS (default 30)
#        APP_TOKEN, FALLBACK_TOKEN (optional, CHE-4251): the App budget is re-read before every poll
set -euo pipefail

# shellcheck source=deploy/cd/refresh-api-token.sh
. deploy/cd/refresh-api-token.sh

source_sha=$1
output=$2
wait_seconds=${CHECKS_WAIT_SECONDS:-3600}
poll_seconds=${CHECKS_POLL_SECONDS:-30}
deadline=${CHECKS_DEADLINE:-$(( $(date +%s) + wait_seconds ))}

work_dir="$(mktemp -d)"
trap 'rm -rf "$work_dir"' EXIT

# Some required checks are path-filtered and legitimately do not run on a
# commit that touches none of their paths (`mobile` is one). Admission must be
# able to tell "excluded" from "missing", so record the raw evidence for that
# decision rather than the decision itself: the commit's changed files, and
# each check's declared path filter read out of the workflow that defines it.
# admission.mjs re-derives the match; nothing here asserts a check may be
# skipped. The workflows are parsed with a real YAML parser (see
# workflow-path-filters.py for why), so run ensure-pyyaml.sh first.
refresh_api_token
python3 deploy/cd/github-api-retry.py "$deadline" "repos/${GITHUB_REPOSITORY}/commits/${source_sha}" \
  --jq '{files: [.files[]?.filename], truncated: ((.files | length) >= 300)}' > "$work_dir/commit-files.json"
python3 deploy/cd/workflow-path-filters.py > "$work_dir/path-filters.json"

while :; do
  refresh_api_token
  # admission.mjs requires backend, frontend, mobile and cd-qualification to
  # all be "success" for this exact SHA. Take them from the commit's check
  # runs — the same source a human reading the PR would use — rather than
  # asserting them here. A running check has a null conclusion.
  python3 deploy/cd/github-api-retry.py "$deadline" "repos/${GITHUB_REPOSITORY}/commits/${source_sha}/check-runs?per_page=100" \
    --paginate --jq '.check_runs[] | {name, conclusion, id, suite: .check_suite.id}' > "$work_dir/check-runs.jsonl"
  # The workflow event behind each check suite, so a scheduled run can be told
  # apart from the push run that gates the deploy.
  python3 deploy/cd/github-api-retry.py "$deadline" "repos/${GITHUB_REPOSITORY}/actions/runs?head_sha=${source_sha}&per_page=100" \
    --paginate --jq '.workflow_runs[] | {suite: .check_suite_id, event}' > "$work_dir/workflow-runs.jsonl"

  SOURCE_SHA="$source_sha" node -e '
    const fs = require("node:fs");
    const [dir, output] = process.argv.slice(1);

    // A re-run adds a check run under the same name. The newest one (highest
    // id) is the result; the API lists newest first, so order cannot be used.
    // A run from a `schedule` workflow only counts for a name that has no
    // non-scheduled run: it never overrides the push gate (CHE-12645).
    const parse = (file) => fs.readFileSync(`${dir}/${file}`, "utf8").split("\n")
      .filter((line) => line.trim()).map((line) => JSON.parse(line));
    const scheduledSuites = new Set(parse("workflow-runs.jsonl")
      .filter((run) => run.event === "schedule").map((run) => run.suite));
    const latest = {};
    const newest = (a, b) => (!a || b.id > a.id ? b : a);
    for (const run of parse("check-runs.jsonl")) {
      const tier = scheduledSuites.has(run.suite) ? "scheduled" : "gate";
      latest[run.name] = latest[run.name] ?? {};
      latest[run.name][tier] = newest(latest[run.name][tier], run);
    }
    const contexts = Object.fromEntries(Object.entries(latest)
      .map(([name, tiers]) => [name, (tiers.gate ?? tiers.scheduled).conclusion]));

    const commit = JSON.parse(fs.readFileSync(`${dir}/commit-files.json`, "utf8"));
    const pathFilters = JSON.parse(fs.readFileSync(`${dir}/path-filters.json`, "utf8"));

    fs.writeFileSync(output, `${JSON.stringify({
      sha: process.env.SOURCE_SHA,
      recorded_at: new Date().toISOString(),
      contexts,
      changed_files: commit.files ?? [],
      changed_files_truncated: Boolean(commit.truncated),
      path_filters: pathFilters,
    }, null, 2)}\n`);
  ' "$work_dir" "$output"

  pending="$(node deploy/cd/admission.mjs pending --checks "$output")"
  if [ -z "$pending" ]; then
    echo "required checks settled for ${source_sha}"
    exit 0
  fi
  if [ "$(date +%s)" -ge "$deadline" ]; then
    echo "::warning::required checks still pending after ${wait_seconds}s: $(echo $pending); recording them as pending"
    exit 0
  fi
  echo "waiting for required checks: $(echo $pending)"
  remaining=$(( deadline - $(date +%s) ))
  [ "$remaining" -gt 0 ] || continue
  [ "$poll_seconds" -le "$remaining" ] || poll_seconds=$remaining
  sleep "$poll_seconds"
done
