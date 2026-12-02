#!/usr/bin/env bash
# deploy-connectors-azure.sh — deploy the VRSky connectors as standing services.
#
# Every connector subscribes to vrsky.commands.*.connection.{start,stop} on NATS
# and loads per-connection config from the connections table, decrypting
# credentials with ENCRYPTION_KEY. They run in vrsky-platform so they inherit
# the acr-pull secret (default SA) and can read the postgres-credentials secret
# (connection_string + encryption_key). Connectors with an HTTP surface (inbound
# webhooks, uploads, SSE event streams for the UI) also get a Service.
#
# These services ARE the runtime: since #201 (transforms) and #205 (edges) the
# orchestrator deploys no per-connection worker pods at all, so a node kind that
# has no standing service here simply does not run. The set below must therefore
# cover every source/destination type the UI offers — see the two dropdowns in
# ui/src/components/Pipeline/PropertyEditor.tsx. Each connector claims a node by
# its config `type` (e.g. cloud_storage → cloud-storage-{consumer,producer}).
#
# Replica counts. The default is 1; a connector is scaled to 2 + a PDB only
# when it is a PURE JetStream pull-durable subscriber — no local state, no
# per-pod HTTP surface. Replicas of a pull durable share the work correctly
# (same reasoning as data-filter/data-converter, #201), so that set gets HA on
# the destination side for free. Everything else stays a singleton because:
#   consumers        drive ingestion themselves (directory watches, API polls,
#                    CDC cursors) — a second replica duplicates every poll;
#   HTTP producers   serve the UI a live event stream (SSE) held per pod, so a
#                    second replica would show the operator half the events.
# Both are liftable — leader election for the pollers, a shared event bus for
# the streams — but neither is in scope for #205.
#
# SINGLETON_PRODUCERS are pull-durable producers kept at one replica (no PDB)
# on purpose. bifrost-catalogue-producer (#815): one pod delivers serially, so
# a connection's catalogue imports commit in stream order; two pods could run
# messages N and N+1 at once and let the older list win, and would double the
# use of Bifrost's shared cap of 32 open imports.
SINGLETON_PRODUCERS=" bifrost-catalogue-producer "
set -euo pipefail

# Never run this script with -x (bash -x, set -x): the trace prints the
# tokens ensure_file_api_secret and ensure_worker_aux_secret generate.
# shellcheck source=token-lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/token-lib.sh"

REG="${REG:-vrskyprodacr}"
ACR="${REG}.azurecr.io/vrsky"
NS=vrsky-platform
NATS="nats://nats-platform.vrsky-platform.svc.cluster.local:4222"
MGMT="http://vrsky-management-api.vrsky-platform.svc.cluster.local:8080"
# Shared RWX volume backing the file source/destination node types. Azure Files
# is the AKS storage class that supports ReadWriteMany, which file-consumer
# (watch) and file-producer (write) both need to see the same tree.
FILES_PVC="${FILES_PVC:-vrsky-files}"
FILES_CLASS="${FILES_CLASS:-azurefile-csi}"

# Shared bearer tokens for the two file workers' HTTP surfaces: file-producer's
# /files (list + delete) and file-consumer's /upload. Neither endpoint has a
# tenant check reachable without a connection id, so the management API's proxy
# is the boundary and these tokens are what keep anything else on the cluster
# network off them. Generated here, once, rather than left to a manual step —
# an unset token means "allow all", which is exactly how they shipped.
ensure_file_api_secret() {
  if kubectl -n "$NS" get secret worker-file-api >/dev/null 2>&1; then
    return
  fi
  echo "==> creating worker-file-api token secret"
  [ -n "${DRY_RUN:-}" ] && return
  # Both tokens are generated and checked before the create (#892): an empty
  # file token means "allow all" to the file workers, and the Secret is never
  # replaced once made. The values go in on stdin, not in argv.
  local producer consumer
  gen_hex_token producer
  gen_hex_token consumer
  printf 'producer_token=%s\nconsumer_token=%s\n' "$producer" "$consumer" \
    | kubectl -n "$NS" create secret generic worker-file-api --from-env-file=/dev/stdin >/dev/null
  echo "    created"
}

# The shared token the management API sends to the connectors' editor
# endpoints (Test Connection, sample data, schema discovery; #753, #889).
# Since #753 those endpoints answer only a request carrying it, so a cluster
# without it has the builder's editor calls refused. Created here once and
# never rotated: an existing Secret is left as it is.
#
# gen_hex_token (token-lib.sh) checks the value is 64 hex characters before
# the create, and works without openssl, which the in-cluster runtime may not
# have. A Secret with an empty token would be kept forever. The value goes
# in on stdin, not in argv, and is never printed.
ensure_worker_aux_secret() {
  if kubectl -n "$NS" get secret worker-aux-token >/dev/null 2>&1; then
    return
  fi
  echo "==> creating worker-aux-token secret"
  [ -n "${DRY_RUN:-}" ] && return
  local token
  gen_hex_token token
  printf '%s' "$token" \
    | kubectl -n "$NS" create secret generic worker-aux-token --from-file=token=/dev/stdin >/dev/null
  echo "    created"
}

# Connectors that serve an editor endpoint (/test-connection/, /sample-data/,
# /schema/) on their aux port, and so need WORKER_AUX_TOKEN. Only these get
# it: anything holding the token can call every worker's editor endpoints.
# TestWorkerAuxTokenReachesEveryEditorConnector derives this list from the
# code (src/cmd/*) and fails when they differ.
EDITOR_CONNECTORS="
api-consumer brightpearl-consumer business-central-consumer
cloud-storage-consumer db-consumer db-producer file-consumer kafka-consumer
nats-consumer rabbitmq-consumer salesforce-consumer sap-s4hana-consumer
sftp-consumer sitoo-consumer visma-consumer webhook-consumer
"

# aux_token_env <name> — WORKER_AUX_TOKEN for an editor connector. Optional:
# without the Secret the pod still starts and runs its pipelines, and the
# editor endpoints refuse every call and say so in the log (fail closed in
# pkg/workerauth). A required ref would stop the whole connector instead.
aux_token_env() {
  local c
  for c in $EDITOR_CONNECTORS; do
    [ "$c" = "$1" ] || continue
    cat <<EOF
        - name: WORKER_AUX_TOKEN
          valueFrom:
            secretKeyRef:
              name: worker-aux-token
              key: token
              optional: true
EOF
    return
  done
}
FILES_SIZE="${FILES_SIZE:-50Gi}"
# The webhook consumer's edge mTLS port (#454): ingress-nginx proxies the mTLS
# webhook host here. 9101 is the direct-TLS port in Docker Compose; this is a
# different listener with a different trust model, so it gets its own number.
WEBHOOK_EDGE_PORT=9102
REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"; cd "$REPO_ROOT"
OUT="infrastructure/kubernetes/connectors"; mkdir -p "$OUT"
MANIFEST="$OUT/connectors.yaml"

# Service table: "name role port" — role is consumer|producer, port is the
# connector's HTTP surface (WORKER_HTTP_PORT) or "-" when it has none. Ports
# match docker-compose.yml so TEST and prod stay comparable.
#
# Retail/ERP connectors (deployed since 2026-08-25).
RETAIL="
sitoo-consumer            consumer 9260
front-systems-consumer    consumer 9270
brightpearl-consumer      consumer 9280
business-central-consumer consumer 9310
visma-consumer            consumer 9320
sap-s4hana-consumer       consumer 9290
sitoo-producer            producer -
front-systems-producer    producer -
business-central-producer producer -
visma-producer            producer -
brightpearl-producer      producer -
sap-s4hana-producer       producer -
"

# Generic connectors: the source/destination types that are not tied to one
# vendor. Undeployed until #205 — a pipeline ending in any of them delivered
# nothing, because the orchestrator's per-connection producer was a no-op.
GENERIC="
api-consumer              consumer 9800
webhook-consumer          consumer 9100
file-consumer             consumer 9200
db-consumer               consumer 9300
cloud-storage-consumer    consumer 9240
sftp-consumer             consumer 9210
kafka-consumer            consumer 9220
rabbitmq-consumer         consumer 9230
nats-consumer             consumer 9340
salesforce-consumer       consumer 9250
tenant-consumer           consumer -
remote-agent              consumer 9330
http-producer             producer 9400
db-producer               producer 9500
file-producer             producer 9900
cloud-storage-producer    producer -
sftp-producer             producer -
kafka-producer            producer -
rabbitmq-producer         producer -
salesforce-producer       producer -
bifrost-catalogue-producer producer -
"

# extra_env <name> — connector-specific env beyond the shared block.
extra_env() {
  case "$1" in
    # OAuth output/input (#97): resolve access tokens for auth_type=oauth nodes.
    # The service secret is optional so a cluster without OAuth still starts.
    api-consumer|salesforce-consumer|salesforce-producer|http-producer)
      cat <<EOF
        - name: MGMT_API_URL
          value: "$MGMT"
        - name: OAUTH_TOKEN_SERVICE_SECRET
          valueFrom:
            secretKeyRef:
              name: oauth-token-service
              key: secret
              optional: true
EOF
      ;;
    file-consumer)
      cat <<EOF
        - name: FILE_CONSUMER_BASE_DIR
          value: "/data/input"
        - name: FILE_CONSUMER_AUTH_TOKEN
          valueFrom:
            secretKeyRef:
              name: worker-file-api
              key: consumer_token
EOF
      ;;
    # Edge mTLS (#454). ingress-nginx checks a caller's client certificate on
    # the mTLS webhook host and proxies to the edge port over TLS, presenting
    # its own certificate from the edge CA; only that listener reads the
    # forwarded ssl-client-cert header. The files come from the cert-manager
    # Secret webhook-edge-server (infrastructure/kubernetes/ingress/
    # webhook-edge-tls.yaml, applied by hand). Until it exists the mount is
    # empty and the worker logs that the edge listener is off; every other
    # webhook is unaffected. WORKER_MTLS_PORT (direct TLS) is Compose only.
    webhook-consumer)
      cat <<EOF
        - name: WORKER_MTLS_EDGE_PORT
          value: "$WEBHOOK_EDGE_PORT"
        - name: WEBHOOK_EDGE_CERT_FILE
          value: "/etc/vrsky/webhook-edge/tls.crt"
        - name: WEBHOOK_EDGE_KEY_FILE
          value: "/etc/vrsky/webhook-edge/tls.key"
        - name: WEBHOOK_EDGE_CA_FILE
          value: "/etc/vrsky/webhook-edge/ca.crt"
EOF
      ;;
    file-producer)
      cat <<EOF
        - name: FILE_OUTPUT_DIR
          value: "/data/output"
        - name: FILE_PRODUCER_HTTP_PORT
          value: "9900"
        - name: FILE_PRODUCER_AUTH_TOKEN
          valueFrom:
            secretKeyRef:
              name: worker-file-api
              key: producer_token
EOF
      ;;
  esac
}

# extra_ports / extra_service_ports — a second port beyond WORKER_HTTP_PORT.
# Only the webhook consumer's edge mTLS listener (#454).
extra_ports() {
  case "$1" in
    webhook-consumer)
      cat <<EOF
        - name: mtls-edge
          containerPort: $WEBHOOK_EDGE_PORT
EOF
      ;;
  esac
}

extra_service_ports() {
  case "$1" in
    webhook-consumer)
      cat <<EOF
  - name: mtls-edge
    port: $WEBHOOK_EDGE_PORT
    targetPort: $WEBHOOK_EDGE_PORT
EOF
      ;;
  esac
}

# volume_mounts / volumes — every connector mounts the Postgres CA (#453); only
# the file connectors also touch the shared share, and the webhook consumer its
# edge certificate (#454).
#
# postgres-ca is the public ca.crt that postgres-tls.sh ca-sync copies into this
# namespace. DATABASE_URL names it (sslrootcert=/etc/vrsky/postgres-ca/ca.crt).
# The ConfigMap is optional so a pod starts before it exists, and while the
# Secret still says sslmode=disable nothing reads the file.
volume_mounts() {
  cat <<EOF
        volumeMounts:
        - name: postgres-ca
          mountPath: /etc/vrsky/postgres-ca
          readOnly: true
EOF
  case "$1" in
    file-consumer|file-producer)
      cat <<EOF
        - name: files
          mountPath: /data
EOF
      ;;
    webhook-consumer)
      cat <<EOF
        - name: webhook-edge
          mountPath: /etc/vrsky/webhook-edge
          readOnly: true
EOF
      ;;
  esac
}

volumes() {
  cat <<EOF
      volumes:
      - name: postgres-ca
        configMap:
          name: postgres-ca
          optional: true
EOF
  case "$1" in
    file-consumer|file-producer)
      cat <<EOF
      - name: files
        persistentVolumeClaim:
          claimName: $FILES_PVC
EOF
      ;;
    webhook-consumer)
      # Optional, so the pod starts before a human has applied the cert-manager
      # resources; the worker then runs without the edge listener.
      cat <<EOF
      - name: webhook-edge
        secret:
          secretName: webhook-edge-server
          optional: true
EOF
      ;;
  esac
}

emit_pvc() {
  cat <<EOF
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: $FILES_PVC
  namespace: $NS
spec:
  accessModes:
  - ReadWriteMany
  storageClassName: $FILES_CLASS
  resources:
    requests:
      storage: $FILES_SIZE
EOF
}

emit() {  # $1=name  $2=role  $3=port ("-" for none)
  local name="$1" role="$2" port="$3" replicas=1 scaled="" affinity=""
  [ "$port" = "-" ] && port=""
  # Pure pull-durable subscriber (producer, no HTTP surface) → safe to scale.
  if [ "$role" = "producer" ] && [ -z "$port" ] && [[ "$SINGLETON_PRODUCERS" != *" $name "* ]]; then
    replicas=2
    scaled=yes
    # Keep the two replicas off one node, or the HA they exist for is
    # imaginary. The PodDisruptionBudget below only covers VOLUNTARY
    # disruption — a drain, an upgrade — and does nothing about a node
    # failing, which is the case two replicas are meant to survive.
    #
    # This is not hypothetical: the 2026-09-09 rollout restarted every
    # connector at once and Kubernetes packed most of the new pods onto the
    # node that had room, leaving several pairs co-located.
    #
    # PREFERRED, not required, and deliberately so. The pool is two nodes; a
    # hard rule would leave the second replica Pending whenever one node is
    # cordoned — during exactly the node upgrade that HA is supposed to ride
    # out — and would stall the rollout as well. Preferred spreads when it
    # can and degrades to co-location rather than to nothing. Matches the
    # shape already used by infrastructure/kubernetes/ui/deployment.yaml.
    affinity="      affinity:
        podAntiAffinity:
          preferredDuringSchedulingIgnoredDuringExecution:
          - weight: 100
            podAffinityTerm:
              labelSelector:
                matchExpressions:
                - key: app
                  operator: In
                  values:
                  - vrsky-$name
              topologyKey: kubernetes.io/hostname"
  fi

  # file-consumer is Recreate (#425). A rolling update starts the new pod,
  # which restores every file pipeline and polls the shared folders, before
  # the old one stops, so for a few seconds both can publish the same file.
  # Recreate stops the old pod first. Files that land in the gap aren't in
  # the saved done set, so the new pod's first polls publish them; /upload
  # fails for those seconds. On a live cluster drop_rolling_update (below)
  # also switches it before the apply, as a safeguard.
  #
  # sftp-consumer and cloud-storage-consumer are Recreate for the same reason
  # (#620). They list a remote folder or bucket, and with after_action delete
  # or move two pods can both publish a file before either removes it. Since
  # #538 they keep a saved done set, so files that land in the gap are
  # published by the new pod's first polls. Keep the drop_rolling_update
  # calls below in step with this list.
  local strategy=""
  case "$name" in
    file-consumer|sftp-consumer|cloud-storage-consumer) strategy="  strategy:
    type: Recreate" ;;
  esac

  cat <<EOF
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: vrsky-$name
  namespace: $NS
  labels:
    app: vrsky-$name
    tier: connector
    role: $role
spec:
  replicas: $replicas
${strategy:+$strategy
}  selector:
    matchLabels:
      app: vrsky-$name
  template:
    metadata:
      labels:
        app: vrsky-$name
        tier: connector
        role: $role
    spec:
${affinity:+$affinity
}      containers:
      - name: $name
        image: $ACR/$name:latest
        # Explicit, though Kubernetes would infer Always from the :latest tag.
        # The inference is a rule people forget, and the whole deploy depends on
        # it: with IfNotPresent a node that already holds some :latest keeps
        # serving it, which is how a green rollout redeployed a stale UI bundle
        # on 2026-09-07 (see deploy-core-azure.sh).
        imagePullPolicy: Always
        env:
        - name: NATS_URL
          value: "$NATS"
        - name: LOG_LEVEL
          value: "info"
        - name: DATABASE_URL
          valueFrom:
            secretKeyRef:
              name: postgres-credentials
              key: connection_string
        - name: ENCRYPTION_KEY
          valueFrom:
            secretKeyRef:
              name: postgres-credentials
              key: encryption_key
        # Claim-check spill store (#187/#201): consumers offload >256KiB
        # payloads; producers rehydrate/stream them. Prereq: minio-credentials
        # secret copied into this namespace from vrsky-storage.
        - name: PAYLOAD_STORE_PROVIDER
          value: "s3"
        - name: PAYLOAD_STORE_BUCKET
          value: "vrsky-objects"
        - name: PAYLOAD_STORE_ENDPOINT
          value: "http://minio.vrsky-storage.svc.cluster.local:9000"
        - name: PAYLOAD_STORE_REGION
          value: "us-east-1"
        - name: PAYLOAD_STORE_ACCESS_KEY
          valueFrom:
            secretKeyRef:
              name: minio-credentials
              key: accesskey
        - name: PAYLOAD_STORE_SECRET_KEY
          valueFrom:
            secretKeyRef:
              name: minio-credentials
              key: secretkey
EOF
  extra_env "$name"
  aux_token_env "$name"
  if [ -n "$port" ]; then
    cat <<EOF
        - name: WORKER_HTTP_PORT
          value: "$port"
        ports:
        - name: http
          containerPort: $port
EOF
    extra_ports "$name"
  fi
  cat <<EOF
        resources:
          requests:
            # 7-day peak per connector is 2m; 44 pods at 25m reserved a core
            # for nothing (plans/cpu-request-headroom.md). Limits unchanged.
            cpu: 10m
            memory: 64Mi
          limits:
            cpu: 250m
            # 512Mi, NOT 128Mi: a producer that does not implement the ADR 0001
            # streaming path buffers an offloaded payload up to the rehydrate
            # cap (PAYLOAD_REHYDRATE_MAX_BYTES, 128 MiB default). A 128Mi limit
            # OOM-kills the pod before the cap can reject anything.
            memory: 512Mi
EOF
  volume_mounts "$name"
  volumes "$name"

  if [ -n "$port" ]; then
    cat <<EOF
---
apiVersion: v1
kind: Service
metadata:
  name: vrsky-$name
  namespace: $NS
  labels:
    app: vrsky-$name
spec:
  selector:
    app: vrsky-$name
  ports:
  - name: http
    port: $port
    targetPort: $port
EOF
    extra_service_ports "$name"
  fi

  # Only the scaled-out producers need a disruption budget; a singleton has
  # nothing to keep available during a drain.
  if [ -n "$scaled" ]; then
    cat <<EOF
---
apiVersion: policy/v1
kind: PodDisruptionBudget
metadata:
  name: vrsky-$name
  namespace: $NS
spec:
  minAvailable: 1
  selector:
    matchLabels:
      app: vrsky-$name
EOF
  fi
}

ALL="$RETAIL$GENERIC"

{
  emit_pvc
  while read -r name role port; do
    [ -z "$name" ] && continue
    emit "$name" "$role" "$port"
  done <<< "$ALL"
} > "$MANIFEST"

# GENERATE_ONLY=1 renders the manifest without touching a cluster — used by the
# manifest test and handy for reviewing a diff before applying.
if [ -n "${GENERATE_ONLY:-}" ]; then
  echo ">>> generated $MANIFEST (GENERATE_ONLY set — not applying)"
  exit 0
fi

# Before applying: the file connectors mount worker-file-api, so a missing
# secret would leave them stuck in CreateContainerConfigError.
ensure_file_api_secret
# And the editor token, so the connectors restarted below start with it.
ensure_worker_aux_secret

echo ">>> validating $MANIFEST"
kubectl apply --dry-run=client -f "$MANIFEST" >/dev/null

# drop_rolling_update <deployment> — switch a live RollingUpdate Deployment to
# Recreate before the apply. A safeguard, not a requirement: the client-side
# apply below already drops the server-defaulted rollingUpdate block, since
# DeploymentSpec.strategy merges with retainKeys. Grafana's switch failed on
# that block ("rollingUpdate: Forbidden", kubernetes/kubernetes#24198, #320),
# but through helm. This is the same patch install-monitoring.sh runs, so the
# outcome doesn't depend on which apply path is used. A no-op once the
# Deployment is Recreate, and on a fresh cluster. The pod template is
# unchanged, so the patch restarts nothing; the restart below does, already
# as Recreate.
drop_rolling_update() {
  if [ "$(kubectl -n "$NS" get deploy "$1" -o jsonpath='{.spec.strategy.type}' 2>/dev/null)" = RollingUpdate ]; then
    echo "==> switching $1 from RollingUpdate to Recreate"
    [ -n "${DRY_RUN:-}" ] && return
    kubectl -n "$NS" patch deploy "$1" --type merge \
      -p '{"spec":{"strategy":{"rollingUpdate":null,"type":"Recreate"}}}'
  fi
}
drop_rolling_update vrsky-file-consumer
drop_rolling_update vrsky-sftp-consumer
drop_rolling_update vrsky-cloud-storage-consumer

echo ">>> applying"
kubectl apply -f "$MANIFEST"

# Apply alone does NOT pick up a rebuilt image.
#
# The manifest pins :latest, so after a rebuild the Deployment spec is byte for
# byte what the cluster already has. kubectl reports "unchanged", no new
# ReplicaSet is created, no pod restarts, and the rollout status below returns
# instantly — a completely successful-looking run that ships nothing. Re-running
# this script after build-push-acr.sh was silently a no-op until this restart
# was added.
#
# With imagePullPolicy: Always above, the restart is what makes the new image
# reach the nodes.
echo ">>> restarting to pick up rebuilt images"
while read -r name role port; do
  [ -z "$name" ] && continue
  kubectl rollout restart deploy/vrsky-"$name" -n $NS >/dev/null
done <<< "$ALL"

echo ">>> waiting for rollouts"
while read -r name role port; do
  [ -z "$name" ] && continue
  kubectl rollout status deploy/vrsky-"$name" -n $NS --timeout=180s
done <<< "$ALL"

echo ""
kubectl get pods -n $NS -l tier=connector -o wide
