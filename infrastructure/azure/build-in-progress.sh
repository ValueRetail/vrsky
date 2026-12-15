#!/usr/bin/env bash
# build-in-progress.sh — how many "Build and Push Docker Images" runs are in
# progress on main, as a number on stdout.
#
# The Production check asks twice: its Gate skips the run while a build is
# in progress (the deploy job rolls it), and the Compare step asks again
# after its five-minute second look, before it dispatches Catch up: the
# build's deploy job queues on the `production` concurrency group, which
# keeps one pending run, so a Catch up queued there too would cancel it
# (#948). Runs on the runner with gh and GH_TOKEN, not in-cluster. A failed
# query fails the script.
set -euo pipefail
gh run list --repo "$GITHUB_REPOSITORY" --workflow build-push.yml --branch main --status in_progress --json databaseId -q length
