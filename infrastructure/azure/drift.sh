#!/usr/bin/env bash
# drift.sh — which production services run a digest other than the registry's
# :latest (plans/digest-drift.md).
#
#   drift.sh running.txt latest.txt
#
# running.txt: "name sha256:…" per running container (running-digests.sh);
#              duplicates are fine — two replicas, or the old and new pod of a
#              rollout — and each distinct (name, digest) pair is judged once.
# latest.txt:  "name sha256:…" per repository, the digest behind :latest.
#
# DRIFT_REQUIRED: names that must have at least one line in running.txt.
#   Unset means the core services, the same list as the Compare step in
#   drift-check.yml; set but empty means none. A required name with no
#   running digest is drift too (#946): before, a core service the check
#   could not see passed as "at main".
#
# Prints one line per drifted pair, sorted:
#   name running-digest latest-digest
#   name running-digest (not in registry)     a renamed image cannot hide
#   name absent:not-running latest-digest     a required service is not running
# The marker is one token whose first seven characters stand where "sha256:"
# does, so the Compare step's table shows "not-running" in the running column.
#
# A running.txt line "name scaled-to-zero" (a Deployment set to 0 replicas,
# switched off on purpose) satisfies DRIFT_REQUIRED and is never compared.
# Nothing on stdout means production is at main. Exit 0 either way; the
# caller decides what to do. Pure text in, text out: TestDriftDetection.
set -euo pipefail

if [ $# -ne 2 ]; then
  echo "usage: drift.sh running.txt latest.txt" >&2
  exit 2
fi

required=${DRIFT_REQUIRED-management-api ui data-filter data-converter alert-responder}

awk -v required="$required" '
  NR == FNR { if (NF >= 2) latest[$1] = $2; next }
  NF >= 2 && $2 == "scaled-to-zero" { running[$1] = 1; next }
  NF >= 2 {
    running[$1] = 1
    key = $1 " " $2
    if (seen[key]++) next
    if (!($1 in latest)) print $1, $2, "(not in registry)"
    else if (latest[$1] != $2) print $1, $2, latest[$1]
  }
  END {
    n = split(required, req, " ")
    for (i = 1; i <= n; i++) {
      if (req[i] in running) continue
      print req[i], "absent:not-running", ((req[i] in latest) ? latest[req[i]] : "(not in registry)")
    }
  }
' "$2" "$1" | sort -u
