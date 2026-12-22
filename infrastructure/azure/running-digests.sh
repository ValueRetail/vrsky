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
#
# The digest is the one in imageID (`…@sha256:…`). When imageID has none (a
# bare image ID, or empty for a container that has not started) the spec's
# pinned digest stands in; with neither the line is dropped, never printed as
# "null", which would never equal :latest and dispatch Catch up every run. A
# core service dropped this way is still caught: drift.sh requires it.
#
# A Deployment set to 0 replicas is switched off on purpose (the
# alert-responder, 2026-12-22): it prints "name scaled-to-zero" so drift.sh
# does not report it as a core service that failed to start.
set -euo pipefail

{
for ns in vrsky-platform vrsky-ui; do
  kubectl get pods -n "$ns" -o json
done | jq -r '
  .items[]
  | select(.status.phase == "Running")
  | (reduce (.spec.containers // [])[] as $c ({}; .[$c.name] = $c.image)) as $spec
  | .status.containerStatuses[]?
  | ([$spec[.name], .image] | map(select(. != null and contains("/vrsky/"))) | first) as $image
  | select($image != null)
  | ($spec[.name] // "") as $pinned
  | (if (.imageID // "") | contains("@sha256:") then .imageID | split("@")[1]
     elif $pinned | contains("@sha256:") then $pinned | split("@")[1]
     else "" end) as $digest
  | select($digest | startswith("sha256:"))
  | "\($image | split("/")[-1] | split("@")[0] | split(":")[0]) \($digest)"
'
for ns in vrsky-platform vrsky-ui; do
  kubectl get deployments -n "$ns" -o json
done | jq -r '
  .items[]
  | select(.spec.replicas == 0)
  | .spec.template.spec.containers[]?
  | select((.image // "") | contains("/vrsky/"))
  | "\(.image | split("/")[-1] | split("@")[0] | split(":")[0]) scaled-to-zero"
'
} | sort -u
