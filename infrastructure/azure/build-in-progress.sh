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
# -L: newest first, so an unfinished run is only missed with 1000 newer ones
# (also the most the API returns). GitHub cancels a run after 35 days and
# lets it be re-run for 30, so that takes 15 merges a day for 65 days.
set -euo pipefail
runs=$(gh run list --repo "$GITHUB_REPOSITORY" --workflow build-push.yml --branch main -L 1000 --json status)
# -e: no answer at all is a failure too, not an empty count.
jq -e '[.[] | select(.status != "completed")] | length' <<<"$runs"
