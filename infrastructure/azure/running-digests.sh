#!/usr/bin/env bash
# running-digests.sh — "name sha256:…" for every VRSky image container running
# in production, one line per distinct pair, sorted (plans/digest-drift.md).
#
# Runs inside the cluster through in-cluster.sh: kubectl and jq only. The name
# is the image repository's last segment (management-api, sitoo-consumer…),
# the digest is what the container actually runs (status.containerStatuses
# imageID), which for a :latest tag is the only place the digest shows.
#
# The name comes from the pod spec container of the same name, not from the
# status entry's image: for a container pinned by digest (the core services,
# `…/vrsky/management-api@sha256:…`) the runtime can report the status image
# as a bare `sha256:…`, which dropped every core pod from the check (#946).
# The status image is the fallback when the spec has no VRSky image for it.
set -euo pipefail

for ns in vrsky-platform vrsky-ui; do
  kubectl get pods -n "$ns" -o json
done | jq -r '
  .items[]
  | select(.status.phase == "Running")
  | (reduce (.spec.containers // [])[] as $c ({}; .[$c.name] = $c.image)) as $spec
  | .status.containerStatuses[]?
  | ([$spec[.name], .image] | map(select(. != null and contains("/vrsky/"))) | first) as $image
  | select($image != null)
  | "\($image | split("/")[-1] | split("@")[0] | split(":")[0]) \(.imageID | split("@")[1])"
' | sort -u
