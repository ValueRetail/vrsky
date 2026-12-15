#!/usr/bin/env bash
# build-in-progress.sh — how many "Build and Push Docker Images" runs on main
# are not finished, as a number on stdout.
#
# The Production check asks twice: its Gate skips the run while a build is
# in progress (the deploy job rolls it), and the Compare step asks again
# after its five-minute second look, before it dispatches Catch up: the
# build's deploy job queues on the `production` concurrency group, which
# keeps one pending run, so a Catch up queued there too would cancel it
# (#948). Runs on the runner with gh and GH_TOKEN, not in-cluster. A failed
# query, or an answer jq can't read, fails the script.
#
# Everything but `completed` counts, not just `in_progress`: a run whose
# deploy job is still waiting to start is reported as `queued` (#981), and
# GitHub also has `waiting`, `pending` and `requested`. One listing with the
# status in it, because a run that changes status between two filtered
# queries can be missed by both.
#
# A run that has been unfinished for more than a day is stuck: it fails the
# script, with an ::error that names it. Counting it would keep the check off,
# heartbeat and budget stop included, behind green runs until GitHub cancels
# the run after 35 days; not counting it could cost a deploy. The ::error goes
# to stderr, because the callers capture stdout and the runner reads
# workflow commands from both. The age is from startedAt, the start of the
# latest attempt (a re-run keeps its old createdAt); gh prints year 1 for a
# run without one, and then createdAt counts.
#
# -L: newest first, so an unfinished run is only missed with 1000 newer ones
# (also the most the API returns). GitHub allows re-runs for 30 days after the
# first attempt, so that takes over 30 merges a day for a month.
set -euo pipefail
runs=$(gh run list --repo "$GITHUB_REPOSITORY" --workflow build-push.yml --branch main -L 1000 --json databaseId,status,startedAt,createdAt)
# -e: no answer at all is a failure too, not an empty count.
unfinished=$(jq -ce '[.[] | select(.status != "completed")]' <<<"$runs")
stuck=$(jq -r '.[]
  | (.startedAt // "" | if . == "" or startswith("0001-") then null else . end) as $started
  | select(now - ($started // .createdAt | fromdateiso8601) > 24 * 3600)
  | .databaseId' <<<"$unfinished")
if [ -n "$stuck" ]; then
  for id in $stuck; do
    echo "::error title=Build run $id is stuck::It started more than 24 hours ago and isn't finished, so the Production check can't go on. If it is stuck, cancel it: gh run cancel $id (add --force if that does nothing). See docs/operator/deploy.md." >&2
  done
  exit 1
fi
jq length <<<"$unfinished"
