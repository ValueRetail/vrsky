# Install

VRSky ships as a set of Go microservices, a React UI, NATS JetStream, and
Postgres, orchestrated by Docker Compose (local/single-host) or Kubernetes
(production).

## Local / single host (Docker Compose)

```bash
git clone https://github.com/ValueRetail/vrsky.git
cd vrsky
cp .env.example .env          # works as is; ENCRYPTION_KEY: see below
docker compose up -d --build  # detached; -d is important (see Troubleshooting)
```

The UI dev server runs separately:

```bash
cd ui && npm install && npm run dev   # http://localhost:5173
```

Vite proxies `/api` to `http://localhost:3000`; set `API_PROXY_TARGET` to
use another API. To run the dev server in a container instead, see "Option 1"
in the [deployment guide](../DEPLOYMENT_GUIDE.md#option-1-build-ui-only-dev-mode).

Core endpoints (local): Management API `http://localhost:3000`, gateway
(Traefik) `http://localhost:8090`, Grafana `http://localhost:3001`,
Prometheus `http://localhost:9099`, webhook ingress `http://localhost:9100`.

## Configuration

The local stack runs without any `.env`. `docker-compose.yml` has a dev
default for each variable it reads, and an empty value in `.env` falls back
to that default, so an unedited copy of `.env.example` starts the same stack
as no `.env`. To override one, set it in `.env` (or in the shell, e.g.
`ENCRYPTION_KEY=... docker compose up -d`).

- **`ENCRYPTION_KEY`**: 64 hex chars (32 bytes), `openssl rand -hex 32`.
  Optional for a quick local try, where compose falls back to a dev key that
  every checkout shares. Set your own before you store real credentials, and
  back it up: secrets stored under one key don't decrypt under another, and
  losing it makes them unrecoverable. In production it is required, with the
  same value on the management-API and every worker that resolves secrets.
  See the [encryption-at-rest checklist](encryption-at-rest.md).
- **`WORKER_AUX_TOKEN`**: the shared token the management API sends to the
  connectors' editor endpoints (Test Connection, sample data, schema
  discovery), which answer nothing else. Compose falls back to a dev value
  on every service that needs it. See [Production](#production-kubernetes)
  for the cluster.
- **`VRSKY_FILES_HOST_DIR`**: the host folder file pipelines read from,
  mounted at `/data/input` in the file connectors. Empty means the
  repository's `data/input`. Any path style works, Windows ones included;
  see [File connector](../connectors/file.md#notes).
- **`VRSKY_FILES_OUTPUT_HOST_DIR`**: the host folder file pipelines write
  to, mounted at `/data/output` in the file destination. Empty means the
  repository's `data/output`. Same path styles as above.
- Database passwords and any object-storage credentials. In the local compose
  stack these are fixed dev values written into `docker-compose.yml`, not
  read from `.env`; the stack binds its ports to `127.0.0.1` for that reason.

## Production (Kubernetes)

Manifests live under `infrastructure/kubernetes/`. See the detailed
[deployment guide](../DEPLOYMENT_GUIDE.md) for the Helm/kustomize layout,
the kube-prometheus monitoring stack, and the Loki/Tempo wiring. Once
installed, production updates itself from `main`: see [Deploying](deploy.md).

### Worker editor token (`WORKER_AUX_TOKEN`)

The builder's Test Connection, "Show data structure", "Fetch from Input"
and "Discover fields" go through the management API, which forwards them to
the connector's auxiliary port. The connectors answer those calls only when
they carry the API's `WORKER_AUX_TOKEN` (#753); any other pod in the cluster
gets 401. With no token set, a connector refuses every such call (503) and
logs `WORKER_AUX_TOKEN is not set: refusing every call to this editor
endpoint` at start. The management API logs `WORKER_AUX_TOKEN is not set:
Test Connection, sample data and schema discovery are refused until it is`
at start and answers the builder with a message naming the variable.
Nothing else depends on it: pipelines run without it.

The steps below are the manual form. Until the manifests and
`deploy-connectors-azure.sh` carry them (`plans/backlog.md`, agent item
237), a cluster rebuilt from git comes up without the token.

1. Create the Secret once (the value never goes in git or chat):

   ```bash
   kubectl -n vrsky-platform create secret generic worker-aux-token \
     --from-literal=token="$(openssl rand -hex 32)"
   ```

2. Give the same value to the management API Deployment and to every
   connector that serves an editor endpoint: db-consumer, db-producer,
   sftp-consumer, kafka-consumer, rabbitmq-consumer, nats-consumer,
   cloud-storage-consumer, file-consumer, api-consumer, salesforce-consumer,
   sitoo-consumer, business-central-consumer, visma-consumer,
   brightpearl-consumer, sap-s4hana-consumer and webhook-consumer:

   ```yaml
   - name: WORKER_AUX_TOKEN
     valueFrom:
       secretKeyRef:
         name: worker-aux-token
         key: token
   ```

3. Check: Test Connection on a draft Kafka or SFTP source in the builder
   answers with the connector's result, not with a message about
   `WORKER_AUX_TOKEN`.

To rotate, update the Secret and restart the management API and those
connectors; calls fail with a token-mismatch message until all of them have
restarted.

## Verify the install

```bash
curl -fsS http://localhost:3000/healthz   # liveness
curl -fsS http://localhost:3000/readyz    # readiness (drains on shutdown)
curl -fsS http://localhost:3000/openapi.json | head   # API is up
```

Then follow [Build your first pipeline](../tutorials/first-pipeline.md).
