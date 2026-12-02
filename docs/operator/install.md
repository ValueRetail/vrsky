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

### The `worker-aux-token` Secret

The management API and the connectors that serve the builder's editor
endpoints (Test Connection, sample data, schema discovery) share a token,
`WORKER_AUX_TOKEN`, from the Secret `worker-aux-token` (key `token`) in
`vrsky-platform`. The connectors answer those endpoints only when the API's
call carries it (#753), so no other pod in the cluster can use them.

- `deploy-connectors-azure.sh` creates the Secret on its first run, from
  `openssl rand -hex 32`, before it applies the connectors. It never prints
  the value and never replaces an existing Secret. `deploy-azure.sh` does
  the same before it applies the management API on a rebuild.
- The connectors that get it are `EDITOR_CONNECTORS` in that script; a test
  keeps the list equal to the code. The management API gets it from
  `infrastructure/kubernetes/management-api/deployment.yaml`.
- The reference is optional. Without the Secret every pod still starts and
  pipelines run; only the editor calls are refused, with a log line naming
  `WORKER_AUX_TOKEN`.
- The deploy pipeline rolls the management API by image only, so on a
  running cluster its env entry has to be added once by hand, after the
  Secret exists:

  ```bash
  kubectl -n vrsky-platform patch deploy vrsky-management-api --type=json -p \
    '[{"op":"add","path":"/spec/template/spec/containers/0/env/-","value":{"name":"WORKER_AUX_TOKEN","valueFrom":{"secretKeyRef":{"name":"worker-aux-token","key":"token","optional":true}}}}]'
  ```

  Check first that it isn't there already
  (`kubectl -n vrsky-platform get deploy vrsky-management-api -o yaml | grep WORKER_AUX_TOKEN`);
  the patch adds a second entry if it is.
- To rotate, delete the Secret, run `deploy-connectors-azure.sh` (it creates
  a new one and restarts the connectors), then
  `kubectl -n vrsky-platform rollout restart deploy/vrsky-management-api`.
  Editor calls fail between the two restarts.

## Verify the install

```bash
curl -fsS http://localhost:3000/healthz   # liveness
curl -fsS http://localhost:3000/readyz    # readiness (drains on shutdown)
curl -fsS http://localhost:3000/openapi.json | head   # API is up
```

Then follow [Build your first pipeline](../tutorials/first-pipeline.md).
