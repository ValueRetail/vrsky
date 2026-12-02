#!/usr/bin/env bash
# deploy-azure.sh — bring up the VRSky CORE platform on Azure AKS.
#
# Wraps infrastructure/kubernetes/deploy-vrsky-platform.sh with the Azure-
# specific adjustments, WITHOUT editing the shared manifests (all rewrites
# happen on a throwaway copy):
#   1. pull images from ACR            (ghcr.io / localhost:5000  ->  ACR)
#   2. use an AKS storage class        (local-path  ->  managed-csi)
#   3. wire an `acr-pull` imagePullSecret onto the vrsky-platform namespace so
#      every pod — incl. orchestrator-spawned workers — can pull from ACR
#   4. point the orchestrator at ACR for per-connection worker images
#   5. run MinIO from its ACR copy (minio-images-acr.sh), not Docker Hub
#
# Monitoring is NOT part of this script (SKIP_MONITORING below): it is a
# separate, idempotent install —
#   PROFILE=azure infrastructure/kubernetes/monitoring/install-monitoring.sh
# — see infrastructure/kubernetes/monitoring/README.md ("Azure profile").
#
# FIRST bring-up = Path A: in-cluster Postgres/MinIO + the committed
# secret.example.yaml DEV credentials. Ingress is skipped, so nothing is
# exposed publicly and this is safe for validation. ROTATE to real secrets
# before onboarding any real connection (see the tail of this script).
#
# Usage:  infrastructure/azure/deploy-azure.sh
#         REG=vrskyprodacr STORAGE_CLASS=managed-csi infrastructure/azure/deploy-azure.sh
set -euo pipefail

REG="${REG:-vrskyprodacr}"
ACR_LOGIN="${REG}.azurecr.io"
IMAGE_REGISTRY="${ACR_LOGIN}/vrsky"           # manifests are rewritten to pull from here
STORAGE_CLASS="${STORAGE_CLASS:-managed-csi}"
REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$REPO_ROOT"

echo "Registry      : $ACR_LOGIN"
echo "Storage class : $STORAGE_CLASS"
echo "Cluster       : $(kubectl config current-context)"

# --- 1. ACR pull credentials (fetched at runtime; never hardcoded) ----------
ACR_USER="$(az acr credential show -n "$REG" --query username -o tsv)"
ACR_PASS="$(az acr credential show -n "$REG" --query 'passwords[0].value' -o tsv)"

# --- 2. namespace + acr-pull secret + default-SA patch ----------------------
# vrsky-platform holds filter, management-api, and the orchestrator's workers.
# (Postgres/NATS use public upstream images, so they need no pull secret.
# MinIO does not: see 2b.)
kubectl create namespace vrsky-platform --dry-run=client -o yaml | kubectl apply -f -
kubectl create secret docker-registry acr-pull \
  --docker-server="$ACR_LOGIN" --docker-username="$ACR_USER" --docker-password="$ACR_PASS" \
  -n vrsky-platform --dry-run=client -o yaml | kubectl apply -f -
kubectl patch serviceaccount default -n vrsky-platform \
  -p '{"imagePullSecrets":[{"name":"acr-pull"}]}'

# --- 2b. MinIO from ACR -------------------------------------------------------
# MinIO's upstream images were deleted (Docker Hub 2026-09-11, quay.io
# 2026-09-24). The manifests name the pinned pgsty fork; prod runs an ACR copy
# of it, imported here, so a vanished upstream cannot block a pod start.
infrastructure/azure/minio-images-acr.sh
kubectl create namespace vrsky-storage --dry-run=client -o yaml | kubectl apply -f -
kubectl create secret docker-registry acr-pull \
  --docker-server="$ACR_LOGIN" --docker-username="$ACR_USER" --docker-password="$ACR_PASS" \
  -n vrsky-storage --dry-run=client -o yaml | kubectl apply -f -
kubectl patch serviceaccount default -n vrsky-storage \
  -p '{"imagePullSecrets":[{"name":"acr-pull"}]}'

# --- 2c. worker-aux-token, before management-api is applied in step 4 -------
# The API and the editor connectors share it (#753, #889). Same Secret, key
# and generator as ensure_worker_aux_secret in deploy-connectors-azure.sh,
# which runs after this script and then finds it. Made here because the API
# reads it at start: created later, the API would run without it until its
# next restart. Created once, never rotated, never printed; the value goes in
# on stdin. Never run this script with -x: the trace would print it.
# shellcheck source=token-lib.sh
. "$REPO_ROOT/infrastructure/azure/token-lib.sh"
if ! kubectl -n vrsky-platform get secret worker-aux-token >/dev/null 2>&1; then
  gen_hex_token WORKER_AUX
  printf '%s' "$WORKER_AUX" \
    | kubectl -n vrsky-platform create secret generic worker-aux-token --from-file=token=/dev/stdin >/dev/null
  unset WORKER_AUX
fi

# --- 3. image + storage-class rewrite on a throwaway copy of the manifests ---
WORK="$(mktemp -d)/kubernetes"
mkdir -p "$WORK"
cp -R infrastructure/kubernetes/. "$WORK/"
# perl -pi (not BSD `sed -i`, which mis-parses multi-file in-place edits on macOS)
grep -rlE 'ghcr\.io/[Vv]alue[Rr]etail/vrsky/|localhost:5000/vrsky/|pgsty/(minio|mc):|storageClassName:[[:space:]]*local-path' \
     "$WORK" --include='*.yaml' | while IFS= read -r f; do
  perl -pi -e '
    s{(?:ghcr\.io/[Vv]alue[Rr]etail/vrsky/|localhost:5000/vrsky/)}{'"$IMAGE_REGISTRY"'/}g;
    s{(storageClassName:\s*)local-path}{${1}'"$STORAGE_CLASS"'}g;
    s{\bpgsty/(minio|mc):}{'"$ACR_LOGIN"'/minio/$1:}g;
  ' "$f"
done

# --- 3c. right-size app requests + run core services HA (2 replicas) ---
# Nodes are E4ds_v6 (4vCPU/32GB; one node, pool epool, ephemeral OS disk —
# plans/disk-costs.md) with ample headroom, so filter runs 2
# replicas for HA (paired with its PDB, applied in step 4b). Requests stay
# trimmed for good bin-packing.
# The manifests are sized for big ServeTheWorld nodes; the filter alone asks for
# 1 CPU + 2Gi x3, which won't schedule here. Shrink it and drop replica counts.
# (management-api is already 100m/128Mi; just trim it to a single replica.)
# (data-filter/data-converter manifests are already sized for these nodes —
# 100m/128Mi requests, 2 replicas — no right-sizing needed.)
perl -pi -e 's/^(\s*replicas:)\s*2\b/${1} 1/;' "$WORK/management-api/deployment.yaml"

# management-api runs under its OWN service account (for orchestration RBAC),
# not the default one we patched — so give that SA the acr-pull secret too, or
# its pod pulls anonymously and gets 401 from ACR.
perl -0777 -pi -e 's/(kind: ServiceAccount\nmetadata:\n  name: vrsky-management-api\n  namespace: vrsky-platform)\n---/$1\nimagePullSecrets:\n- name: acr-pull\n---/' "$WORK/management-api/rbac.yaml"

# --- 3b. make the deploy script's readiness waits race-safe -----------------
# The script runs `kubectl wait --for=condition=ready pod -l ...` immediately
# after applying a statefulset/deployment; on AKS the pod object often doesn't
# exist yet, so `kubectl wait` errors ("no matching resources found") and the
# script aborts. Route those waits through a helper that first waits for the
# pod to appear. (Job waits are by-name and don't race, so they're untouched.)
DEPLOY="$WORK/deploy-vrsky-platform.sh"
perl -pi -e 's/\bkubectl wait --for=condition=ready pod -l\b/kubectl_wait_ready -l/g' "$DEPLOY"
HELPER='kubectl_wait_ready() { local sel ns to=300s; while [ $# -gt 0 ]; do case "$1" in -l) sel="$2"; shift 2;; -n) ns="$2"; shift 2;; --timeout=*) to="${1#--timeout=}"; shift;; *) shift;; esac; done; for _ in $(seq 1 60); do kubectl get pod -l "$sel" -n "$ns" 2>/dev/null | grep -q . && break; sleep 2; done; kubectl wait --for=condition=ready pod -l "$sel" -n "$ns" --timeout="$to"; }'
awk -v h="$HELPER" 'NR==1{print; print h; next} {print}' "$DEPLOY" > "$DEPLOY.tmp" && mv "$DEPLOY.tmp" "$DEPLOY"

# --- 4. run the platform deploy (core only) ---------------------------------
# Feeds the "Press Enter" prompt; monitoring/ingress are skipped via SKIP_*,
# and any later y/n prompt (demo tenant) gets 'n'.
echo ">>> deploying core: NATS -> Postgres -> MinIO -> filter -> management-api"
SKIP_MONITORING=true SKIP_INGRESS=true bash "$WORK/deploy-vrsky-platform.sh" <<< $'\nn\nn\nn'

# NOTE: there is no step to point the orchestrator at per-connection worker
# images. It stopped spawning them in #201 (transforms) and #205 (edges) — every
# node kind is served by a standing connector service instead, deployed by
# deploy-connectors-azure.sh (ADR 0004).

# --- 4b. HA: PodDisruptionBudget so a node drain keeps a filter replica up ----
kubectl apply -f infrastructure/kubernetes/data-filter/pdb.yaml
kubectl apply -f infrastructure/kubernetes/data-converter/pdb.yaml
# Headless Services for the transforms' live-event streams (see service.yaml).
kubectl apply -f infrastructure/kubernetes/data-filter/service.yaml
kubectl apply -f infrastructure/kubernetes/data-converter/service.yaml

cat <<EOF

Core platform deployed. Verify:
  kubectl get pods -A | grep vrsky
  kubectl port-forward -n vrsky-platform svc/vrsky-management-api 8080:8080 & curl -s localhost:8080/healthz

NEXT (not done by this script):
  * real secrets  — replace the DEV secret.example values (ENCRYPTION_KEY, DB
    password, MinIO creds) with real ones before any real connection.
  * UI            — run infrastructure/azure/deploy-ui-azure.sh. Do NOT
    'kubectl apply -f infrastructure/kubernetes/ui/' directly: those manifests
    are shared with the local k3d path and reference ghcr.io, which this
    cluster cannot pull. The script rewrites the image to ACR, copies in the
    acr-pull secret, and applies the ingress.
  * ingress + TLS — deploy-ui-azure.sh applies the Ingress that owns the host
    certificate; deploy-connectors-azure.sh and
    infrastructure/kubernetes/ingress/webhooks-ingress.yaml cover the retail
    webhook routes. A real DNS record -> the LB IP is still outstanding.
EOF
