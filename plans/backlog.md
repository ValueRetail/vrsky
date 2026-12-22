# Backlog

Work that has no GitHub issue yet. When no open issue is eligible, the
orchestrator (see `CLAUDE.md`) takes the top **agent** item, files it as an
issue with acceptance criteria and works it. Items marked **human** wait on
Ludvik; agents never work them, the progress log lists them. The PR that
closes an item strikes its line and adds the issue number.

Last updated 2026-10-28.

## Agent

1. ~~**Stop the cluster at 16:00 from inside the cluster.**~~ (#352) GitHub fires only
   5–6 of Park's 32 daily runs and the first lands hours late (2026-10-22:
   20:28 Oslo). A Kubernetes CronJob with `timeZone: Europe/Oslo` at 16:00
   calls `az aks stop` through a managed identity with workload identity;
   Park stays as the backstop. Plan first (`plans/cost-cap.md` has the
   context). Touches manifests and Azure identity: PR plus
   `agent:needs-human`, never merged by an agent.
2. ~~**`messaging.ensure` updates every existing stream on every connector
   start**~~ (#353) (`src/pkg/messaging/messaging.go`). Skip `UpdateStream` when the
   existing config already matches; it was the trigger for the nats-server
   race fixed in #339 and is log noise. NATS stream configuration: PR plus
   `agent:needs-human`.
3. ~~**`AGENTS.md` is out of date.**~~ (#354) It says "research phase, no code exists
   yet" and describes a planned layout. Rewrite it from the code: the real
   layout under `src/`, `ui/`, `infrastructure/`, the make targets, the
   test-database and live-API opt-ins, the guard tests.
4. ~~**Check the builder's "Deploy as new" path.**~~ (#355) After `ConnectionGone`,
   the confirm dialog calls `deployPipeline()` from the closure that saw the
   old `deployedConnectionId`; it may PUT the deleted id again instead of
   creating. Reproduce with a test first; fix only if it is real
   (`ui/src/pages/PipelineBuilder.tsx`).
11. ~~**Untrack the Go binaries in `src/`.**~~ (#360) `src/remote-agent`,
    `src/vrsky-cli` and `src/spill-e2e` are 34–64 MB Mach-O build outputs
    committed to git. Remove them from the index and add them to `.gitignore`.
12. ~~**The root Makefile forwards targets that don't exist.**~~ (#361) Eight of them
    (`docker-build`, `docker-push`, `run`, `e2e-test` and the `*-consumer`
    ones) are missing from `src/Makefile`, and root `make help` misses
    `up-core`, `up-core-remote` and `down-core`.
13. ~~**`TestFileConsumer_WatchRoundTrip` looks flaky**~~ (#362) (`src/cmd/file-consumer`).
    It failed once in a full `go test -race ./...` ("no matching envelope
    within 12s") and passed alone. Make it deterministic.
14. ~~**Fix the stale comment on `messaging.MainRetention`**~~ (#363)
    (`src/pkg/messaging/messaging.go`). It says WorkQueue retention removes
    acked messages at once, but `VRSKY_DATA` uses Limits retention and an
    ack deletes nothing. Comment only; it misled the first draft of #354.
15. ~~**Docs still name make targets that are gone.**~~ (#367) `docs/DEPLOYMENT_GUIDE.md`
    (lines ~120–129, in the mkdocs nav) and `PROJECT_STRUCTURE.md` (~127,
    238, 241, 286) tell readers to run `make docker-build`,
    `docker-build-consumer`, `docker-push*` and
    `docker-build-filter`/`-converter`, none of which exist any more. Point
    them at what builds images now, or drop the sections. Found in review of
    #365.
16. ~~**`make docker-build-ui` can't build the UI**~~ (#369) (`src/Makefile`). It runs
    `docker build -t vrsky/ui:latest ../ui`, so the build context is `ui/`,
    but `ui/Dockerfile` copies `ui/...` from the repo root. It fails with
    `"/ui/nginx.default.conf": not found`. `docker-push-ui` pushes to
    Docker Hub `vrsky/`, which nothing uses. Fix the context or drop both
    targets (and the root forwards). Found in #367.
17. ~~**The `ui-prod` service in `docker-compose.ui.yml` has the same broken
    context**~~ (#370) (`context: ./ui` with `dockerfile: Dockerfile`), so "Option 2:
    Build UI Production Image" in `docs/DEPLOYMENT_GUIDE.md` fails. The
    `ui` dev service already uses `context: .`. Found in #367.
18. ~~**`docs/DEPLOYMENT_GUIDE.md` still describes GHCR.**~~ (#371) The registry,
    image naming, image tags and Kubernetes sections name
    `ghcr.io/ValueRetail/vrsky/...`, but no workflow pushes there; images
    are built in ACR (`vrskyprodacr`). The local-development options also
    spell it `docker-compose` rather than `docker compose`. Found in #367.
19. ~~**The file watcher can publish a half-written file**~~ (#374)
    (`src/cmd/file-consumer/service.go`, `watchDirectory`). A new name is
    read on the first poll that sees it, with no check that the writer is
    done, and once the name is known the finished file is never published.
    Wait until size and mtime are unchanged across two polls (or skip
    dotfiles and temp names) before ingesting. Found during #362.
20. ~~**Two starts for one file connection can race**~~ (#375)
    (`src/cmd/file-consumer/service.go`, `startConnection`). The "already
    active" check and the insert are separate lock sections, and the boot
    restore runs alongside the start-command handler, so a start command
    arriving during restore could start a second watcher for the same
    connection. Check and insert under one lock. Found during #362.
21. ~~**The `ui-prod` image exits at once when run locally.**~~ (#377) nginx runs as a
    non-root user and can't write `/var/run/nginx.pid` (`Permission
    denied`). Production avoids it with an emptyDir at `/var/run`
    (`infrastructure/kubernetes/ui/deployment.yaml`). A tmpfs on `/var/run`
    (uid/gid 101) for `ui-prod` in `docker-compose.ui.yml`, or a pid path
    the image can write, would make it run. Found in #370.
22. ~~**The Dockerfile guard test doesn't apply `.dockerignore`**~~ (#385)
    (`src/pkg/managementapi/makefile_guard_test.go`). It checks that each
    COPY/ADD source in `ui/Dockerfile` exists under the build context, but
    not that the root `.dockerignore` lets it through. Changing `!ui` to
    `!ui/src` still passes the guard while `COPY ui/package*.json` would
    fail, and the first place that shows up is a failed ACR build on main
    after the merge. Match paths the way Docker does (probably
    `github.com/moby/patternmatcher`) and check every Dockerfile, not only
    the UI's. Found in review of #369.
23. ~~**`ui/.dockerignore` is dead.**~~ (#380) Every image, the UI included, now builds
    with the repo root as context, so Docker reads only the root
    `.dockerignore`. Delete it, or fold anything it still says into the
    root file. Found in review of #369.
24. ~~**The docs tell people to copy a `.env.example` that doesn't exist.**~~ (#381)
    `README.md`, `docs/operator/install.md` and `docs/operator/windows.md`
    say `cp .env.example .env`; there is no root `.env.example` (only
    `ui/.env.example`), and `docker-compose.yml` has defaults for every
    variable. Add the file with the variables that matter or change the
    docs. Found in #371.
25. ~~**`infrastructure/azure/deploy-ui-azure.sh` isn't executable**~~ (#418) (mode
    100644; every other script there is 100755). The guide now says `bash
    ...`. `infrastructure/azure/**`: PR plus `agent:needs-human`. Found in
    #371.
26. ~~**The k3d path doesn't line up with its manifests.**~~ (#419)
    `k3d-load-images.sh` imports `data-filter` and `data-converter` as
    `localhost:5000/vrsky/...` while their manifests pull
    `ghcr.io/valueretail/vrsky/...`, loads no UI image, and the UI manifest's
    `ghcr.io/ValueRetail/...` is an invalid (uppercase) reference.
    `TestUIDeployRewritesMatchManifest` and `deploy-ui-azure.sh`'s rewrite
    depend on that string, so change them together. Manifests: PR plus
    `agent:needs-human`. Found in #371.
27. ~~**The backup CronJob's image is built nowhere.**~~ (#395)
    `infrastructure/kubernetes/backup/cronjob.yaml` runs
    `ghcr.io/valueretail/vrsky/vrsky-cli:latest`, and its README says CI
    builds it, but no workflow or script builds `vrsky-cli` into any
    registry. Find out whether the CronJob runs on AKS; if it does, it can't
    pull. Manifests: PR plus `agent:needs-human`. Found in #371.
28. ~~**Two out-of-date claims left in `docs/DEPLOYMENT_GUIDE.md`.**~~ (#386) #371
    rewrote the guide down to "Encryption at rest" and left the rest alone.
    "Disaster Recovery" says the management Postgres "is backed up daily",
    but the backup CronJob's image is built nowhere (item 27), so check
    whether any backup runs in prod. The encryption table says TLS
    terminates at Traefik; production runs ingress-nginx. Fix both (and
    `docs/DR.md` if it says the same). Found in review of #376.
29. ~~**A watched file replaced under the same name is never published again**~~ (#420)
    (`src/cmd/file-consumer/service.go`, `pollOnce`). The watcher keys on
    the name only: once `orders.csv` is published, a writer that overwrites
    it or renames a new `orders.csv` over it is ignored, unless the name
    disappeared for at least one poll in between. Decide whether a changed
    size or mtime on a known name means a new file. Found during #374.
30. ~~**Files still settling at a stop or restart are never published**~~ (#391)
    (`src/cmd/file-consumer/service.go`, `startConnection`). The baseline
    taken at start counts every name in the directory as already there, so
    a file that landed before a stop or restart but had not been published
    yet is skipped for good. That was true before #374 too, but the window
    has grown from at most 5 s to at most 10 s now that a file needs two
    unchanged polls. Persisting what was published, or treating files newer
    than the last stop as new, would close it. Found in review of #374.
31. ~~**`docker-compose.ui.yml` sets `VITE_API_BASE_URL` and
    `VITE_ENVIRONMENT`**~~ (#392) on both the `ui` dev service and `ui-prod`. The UI
    never reads either name (`ui/src/config/env.ts` reads `VITE_API_URL`,
    `VITE_WS_URL` and others), so they do nothing and suggest the API URL
    can be set there. Drop them from both services. The file's `version:`
    key is obsolete too (compose warns).
    `infrastructure/kubernetes/ui/configmap.yaml` has the same two keys,
    already commented as dead; dropping them there is a manifest change
    for a human-reviewed PR. Found in #377.
32. ~~**The production UI bundle ships its source maps.**~~ (#650) `ui/vite.config.ts`
    sets `build.sourcemap: true`, so the image serves
    `assets/index-*.js.map` (about 3.8 MB) next to the bundle, and anyone can
    read the original TypeScript. Decide whether that's wanted; if not, turn
    it off for the production build or upload the maps somewhere private.
    Found in #380.
33. ~~**The PowerShell key generator in `docs/operator/windows.md` isn't
    cryptographic.**~~ (#387) It builds `ENCRYPTION_KEY` from `Get-Random`, which is
    `System.Random`, not a CSPRNG. Use
    `[System.Security.Cryptography.RandomNumberGenerator]` instead
    (`::Create().GetBytes($b)` works on Windows PowerShell 5.1 as well as 7),
    and say so next to the `openssl rand -hex 32` advice. Found in review of
    #381.
34. ~~**No way to mount a Windows home folder for the file connectors.**~~ (#422)
    `docker-compose.yml` mounts `${HOME:-./data/input}` at
    `${HOME:-/data/input}` for `file-consumer` and `file-producer`, the same
    path on both sides. A Windows path can't be a target in the Linux
    engine ("mount path must be absolute"), so setting `HOME` on Windows
    breaks `make up-core`, and the stack falls back to `data/input`. A
    proper fix needs a separate source and target (for example a host-path
    variable mounted at a fixed Linux path, with `HOST_HOME` translating
    editor paths), plus a check that a Unix-style shell's
    `HOME=/c/Users/...` doesn't hit the same trap. Found in review of #381.
35. ~~**The other consumers have the start race #375 fixed in the file
    consumer.**~~ (#397) db, api, salesforce, cloud-storage, sftp, sitoo, brightpearl,
    visma, business-central, kafka, rabbitmq, sap-s4hana and tenant each
    check "already active" under `RLock`, release it, do the slow work and
    insert later, while `sdk.RestoreRunning` runs alongside the
    start-command handler. A start command during boot restore can start a
    second poller for one connection. Port the reservation from `src/cmd/file-consumer/service.go`
    (`reserveStart`/`activateStart`/`releaseStart`), or move it into the SDK
    so each consumer gets it once. Until then the comment on
    `RestoreRunning` (`src/pkg/sdk/restore.go`) that a start command during
    the scan is harmless holds only for the file consumer. Found during #375.
36. ~~**A stop just after a file connection becomes active can leave the
    database saying `running`**~~ (#423) (`src/cmd/file-consumer/service.go`,
    `startConnection`). The `running` status write comes after the
    connection is in `activeConnections`. A stop landing in between cancels
    the watcher and writes `stopped`, then the start writes `running`. Older
    than #375, which closed the same gap for a stop that lands earlier in
    the start. Found during #375.
37. ~~**A start refused while another start is in flight is lost if that one
    fails**~~ (#424) (`src/cmd/file-consumer/service.go`, `startConnection`). Since
    #375 a second start for a connection that is already starting returns
    at once. If the first then fails (say a transient database error during
    boot restore), the second start, which might have succeeded, is not
    retried and the connection stays down until someone starts it again.
    A "start again" flag on the reservation would cover it. Found by the
    test author on #375.
38. ~~**A test-only change rebuilds every Go image**~~ (#410)
    (`infrastructure/azure/affected.sh`, the `src/pkg/*` case around line
    36). Any change under `src/pkg/`, `_test.go` files included, marks all
    Go images as affected, so a PR that only adds a test (#379's guard test,
    for one) rebuilds about 37 images in ACR and restarts every connector
    whose image digest changed. Skip `_test.go` files (and probably
    `testdata/`) there and in the `src/cmd/*` case. The script is under
    `infrastructure/azure/**`, so the fix is a PR labelled
    `agent:needs-human`, not an agent merge. Found during #375.
39. ~~**The `ui` dev service in `docker-compose.ui.yml` can't reach the API.**~~ (#399)
    The axios client (`ui/src/services/api.ts`) always sends relative
    `/api/...` requests, and Vite's proxy in `ui/vite.config.ts` forwards
    them to a hardcoded `http://localhost:3000`. Inside the container that
    is the container itself, so every API call fails; no `VITE_*` variable
    changes it. `npm run dev` on the host doesn't have the problem, since
    the local stack publishes the management API on `127.0.0.1:3000`.
    `host.docker.internal` won't help: that port is published on
    127.0.0.1 only. A fix that works on every platform: let
    `vite.config.ts` take the proxy target from an env var (default
    `http://localhost:3000`), put the `ui` service on the stack's external
    `vrsky-network`, and set the target to `http://management-api:3000`.
    Or drop the dev service and point "Option 1" in
    `docs/DEPLOYMENT_GUIDE.md` at `npm run dev`. Found in #392.
40. ~~**Two file-consumer pods watch the same folders during a deploy.**~~ (#425)
    The file-consumer Deployment (`infrastructure/kubernetes/connectors/connectors.yaml`)
    has one replica and the default RollingUpdate strategy, so the new pod
    starts and restores every running file connection before the old one
    stops. For those seconds both pods poll the same folders on the shared
    volume, and a file that lands then can be published by both. #391 has
    each watcher re-read the saved done set before publishing, which
    narrows this, but only `strategy: Recreate` (or a per-connection lease)
    closes it. Manifest change: PR plus `agent:needs-human`. Found during
    #391.
41. ~~**The file consumer's saved done set is rewritten and re-read in full
    on every busy poll**~~ (#426) (`src/cmd/file-consumer/known.go`, `saveKnown`
    and `mergeSaved`). The whole name list is one jsonb value in
    `connection_node_checkpoints.state`: about 3 MB per 100 000 names,
    every 5 s per connection that is publishing, and past jsonb's size
    limit the save fails. Store it incrementally (a row per name, or only
    the changes) or save less often. Found in review of #391.
42. ~~**One failed directory read republishes the whole folder**~~ (#398)
    (`src/cmd/file-consumer/service.go`, `listFiles`). It returns an empty
    set when `os.ReadDir` fails, so `pollOnce` drops every known name as
    deleted and publishes them all again on the next good read. Older than
    #391, which now also saves that empty set. A failed read should skip
    the poll. Found in review of #391.
43. ~~**The management-api README still places it behind Traefik.**~~ (#407)
    `infrastructure/kubernetes/management-api/README.md` says the replicas
    run "behind the Service / Traefik gateway" and advises sticky sessions
    for SSE "at Traefik". Production runs ingress-nginx, and the browser
    reaches the API through the UI pod's nginx (`deploy-ui-azure.sh`
    proxies `/api` and `/ws`), so affinity set on the ingress wouldn't pin a
    client to one management-api replica. Rework the advice for the real
    path. Production runs one replica today (`deploy-azure.sh`), so nothing
    is broken yet. Found in #386.
44. ~~**The backup Secret example names the wrong database for AKS.**~~ (#395)
    `infrastructure/kubernetes/backup/README.md` builds `BACKUP_DB_URL` as
    `postgres://postgres:…/management_db`, but on AKS the database and its
    user are both `vrsky` (`infrastructure/kubernetes/postgresql/configmap.yaml`,
    `infrastructure/azure/rotate-secrets.sh`). Fix it together with item 27,
    and have `docs/DR.md` use the same names. Found in #386.
45. ~~**The encryption-at-rest table reads as if every layer is in place.**~~ (#407)
    `docs/DEPLOYMENT_GUIDE.md` lists an encrypted StorageClass and MinIO
    SSE through KES, but on AKS `deploy-azure.sh` uses `managed-csi`, and no
    script or workflow applies `infrastructure/kubernetes/encryption/`. Say
    which layers production has (Azure disks are encrypted at rest by the
    platform; whether with a customer key can't be told from the repo) and
    which are optional overlays. Found in #386.
46. ~~**The whitepaper promises inbound mTLS for webhooks that production
    can't do.**~~ (#407) `docs/security/whitepaper.md` section 4 says a webhook
    consumer can require a client certificate. That needs the worker's TLS
    listener, but no Kubernetes manifest sets `WORKER_MTLS_PORT`, and the
    webhook Ingress has no SSL passthrough or `auth-tls` annotations, so
    ingress-nginx terminates TLS and the worker never sees a client cert.
    Either wire it up or say it's compose-only for now. Found in review of
    #386.
47. ~~**The encryption-at-rest checklist says `sslmode=require`; production
    uses `disable`.**~~ (#407) `docs/operator/encryption-at-rest.md` tells operators
    to use TLS to the databases in production, but the AKS connection
    strings use `sslmode=disable` (`infrastructure/azure/rotate-secrets.sh`,
    `infrastructure/kubernetes/postgresql/secret.example.yaml`). Either turn
    on TLS for Postgres or make the checklist say where production stands.
    Found in review of #386.
48. ~~**The CNPG manifest calls the restore drill a backup.**~~ (#427) The comment in
    `infrastructure/kubernetes/postgresql/cnpg-cluster.yaml` says backups
    are "covered by the vrsky-cli drill (#86)". The drill tests the tooling
    in CI and backs nothing up (`docs/DR.md`). Fix the comment. It's a
    manifest, so PR plus `agent:needs-human`. Found in review of #386.
49. ~~**`ui/src/services/websocket.ts` is never imported, and `VITE_WS_URL`
    exists only for it.**~~ (#428) It opens an `EventSource` on
    `${config.wsUrl}/api/v1/connections/{id}/metrics/stream`, default
    `http://localhost:3000`: a cross-origin URL in dev that wouldn't carry
    the session cookie, and a wrong host in production. Delete the file and
    `wsUrl` from `ui/src/config/env.ts` (and the `VITE_WS_URL` mentions in
    the docs), or, if something should use the stream, make it relative
    like `api.ts`. Found during #399.
50. ~~**A file folder that can't be read only shows up in the log**~~ (#409)
    (`src/cmd/file-consumer/service.go`, `noteReadFailure`). Since #398 the
    connection shows as `running` while its folder is unreadable, and the
    only sign is one Warn in the file-consumer log. `noteReadFailure` could
    emit a `FileEvent{Type: "error"}` on each failed poll. The File watcher
    panel already shows those in red (`ui/src/pages/PipelineBuilder.tsx`),
    and `emitEvent` only reaches live subscribers, so it costs nothing
    when no panel is open. Found in review of #398.
51. ~~**A failed checkpoint read during a deferred baseline loses files**~~ (#409)
    (`src/cmd/file-consumer/known.go`, `loadKnown`). When the start could
    not read the folder (#398), the first good read calls `loadKnown`. If
    the checkpoint read fails then, it falls back to "everything present is
    done", and that set is saved on the first real change, so files that
    landed during the outage are never published. `takeDeferredBaseline`
    already retries every poll, so it could stay deferred on a checkpoint
    error instead. Found in review of #398.
52. ~~**An ending poller can drop a newer poller's map entry.**~~ (#408) api
    (`pollConnection` one-shot), sftp (one-shot `runPoller`), cloud-storage
    (`finishConn`) and tenant (`runBridge` error paths) delete their
    connection from the active map without checking the entry is still
    theirs. After a stop and a new start, the old poller finishing removes
    the new one's entry; the next start then runs a second poller beside
    it. Older than #397. Delete only when the stored value is this
    poller's own (compare a pointer). Found during #397.
53. ~~**Items 36 and 37 now hold for every consumer on `sdk.StartGuard`,
    and three consumers are not on it yet.**~~ (#429) Since #397 all command-driven
    consumers refuse a start while one is in flight (37) and write
    `running` after activating (36), like the file consumer. The webhook
    consumer still checks and inserts in two steps (a double start only
    overwrites the map entry, but a stop mid-start is lost) and the Front
    Systems consumer can register its webhooks twice. The remote agent
    checks and inserts in two steps too (`src/cmd/remote-agent/service.go`
    around 312-315 and 397-400) and runs each start on its own goroutine,
    so two start commands can race and leak the overwritten session's
    subscription; its fingerprint/replace model doesn't fit `StartGuard`
    as is. Found during #397 and its review. Items 36 and 37 are fixed in
    the guard (#423, #424), but the Sitoo consumer still calls `Reserve`
    rather than `ReserveOrRetry`, so a refused start there is still lost if
    the start in flight fails; switching it is a one-line change, held back
    while another branch works on the Sitoo connector. #429 put webhook and
    Front Systems on the guard and gave the remote agent per-connection
    command lanes (`src/cmd/remote-agent/lanes.go`); the Sitoo switch is
    still open.
54. ~~**`affected.sh` ignores `src/internal`.**~~ (#410) Seven Dockerfiles under
    `src/cmd` copy `src/internal/` (`vrsky-cli` among them), but a change
    there maps to no target, so the deploy job rebuilds none of those images.
    Treat `src/internal/*` like `src/pkg/*` (every Go image) and add a case
    to `TestAffectedServices`. Touches `infrastructure/azure`: PR plus
    `agent:needs-human`. Found in #395.
55. ~~**`vrsky-cli backup` holds the whole dump in memory.**~~ (#430) `pg_dump`'s
    output, the gzipped copy and the encrypted copy all sit in byte slices
    (`src/cmd/vrsky-cli/backup.go`, `pgDump`, `gzipBytes` and the
    `EncryptBytes` call), so a dump of roughly a third of the CronJob's
    512Mi limit or more gets the Job OOM-killed. Fine for today's small
    management DB. Stream pg_dump through gzip and encryption into
    `PutStream`, or at least alert on the dump size. Found in review of #404.
56. ~~**The copied `acr-pull` in `vrsky-database` only refreshes on Catch up or
    a backup change.**~~ (#431) `deploy-backup-azure.sh` copies it from
    `vrsky-platform`, and nothing else runs that script. After an ACR
    password rotation the backup Job can't pull until the next Catch up.
    Run the copy wherever `acr-pull` is rotated, or give the script a step
    in every deploy. Workflow change: PR plus `agent:needs-human`. Found in
    review of #404.
57. ~~**A backup CronJob left suspended is silent.**~~ (#432) `MgmtBackupMissing` is
    quiet while `vrsky-mgmt-backup` is suspended, by design, so a CronJob
    suspended by hand (or never re-enabled after a restore) and left that
    way for more than 7 days after `vrsky-backup-config` exists pages
    nobody. Add a rule for "suspended over 7 days while the Secret exists"
    (kube-state-metrics has `kube_secret_info`), or have Catch up warn.
    Alert rules: PR plus `agent:needs-human` if it touches workflows. Found
    in review of #404.
58. ~~**Production talks to Postgres without TLS.**~~ (#453, rolled out 2026-11-02) The AKS connection
    strings use `sslmode=disable` (`infrastructure/azure/rotate-secrets.sh`)
    and the in-cluster Postgres has no certificate. Turn on TLS for it (a
    cert-manager certificate, `ssl = on`, `sslmode=verify-full` in the
    Secrets) or move to a managed Postgres. Then drop the "doesn't yet" notes
    in `docs/operator/encryption-at-rest.md` and the whitepaper. Manifests
    and secrets: PR plus `agent:needs-human`. Found in #407. Built in #453:
    cert-manager CA and certificate, `ssl = on`, `verify-full` strings, the
    docs and `infrastructure/azure/postgres-tls.sh`. Strike this line when a
    human has run the rollout in `plans/issue-453-postgres-tls.md` and
    `postgres-tls.sh check` is clean.
59. ~~**Inbound webhook mTLS can't reach production.**~~ (#454: checked at
    the edge with ingress-nginx `auth-tls-*` on a host of its own, forwarded
    to the worker over mutual TLS; `plans/issue-454-webhook-mtls-edge.md`.
    The rollout is human item 13.) No manifest sets
    `WORKER_MTLS_PORT`, and the webhook Ingress terminates TLS, so the
    worker never sees a client certificate. Found in #407.
60. ~~**The File watcher panel's `connected` event shows the full volume
    path**~~ (#455) (`src/cmd/file-consumer/server.go`, `handleEvents`): "Watching
    /data/input/<tenant-id>/orders". It's the tenant's own folder, but the
    mount layout and tenant id are internals. Use `folderLabel` (the path
    relative to the tenant root), as the error events from #409 do. Found
    during #409.
61. ~~**An old poller still writes its final status after a newer start.**~~ (#456)
    Since #408 an old poller ending late leaves the newer poller's map entry
    alone, but it still writes status `stopped` (one-shot done) or `error`
    (setup failed) after the new start wrote `running`. api
    (`pollConnection`), sftp (`runPoller`), cloud-storage (`finishConn`) and
    tenant (`runBridge`) do it, so the UI and the boot restore can see a
    running connection as stopped. Write the status only when the entry was
    still this poller's own (`dropActive` could report it). Found during
    #408.
62. ~~**The Sitoo poller re-reads the whole collection every poll**~~ (#457)
    (`src/cmd/sitoo-consumer/service.go`, `fetchAndPublish`). The POS sales
    template sends every receipt to Business Central every 5 minutes, and
    only `dedupe_fields` keeps them from becoming duplicate invoices, at one
    BC GET per receipt per poll. A cursor (Sitoo's modified-after filter,
    stored in `connection_node_checkpoints` like the BC consumer's) would
    send each receipt once. The `resource` key can't carry a query string
    today: the poller appends `?start=…`. Found during #435.
63. ~~**The converter editor doesn't know `each` or `split_records`**~~ (#458)
    (`ui/src/components/Pipeline/PropertyEditor.tsx`). A retail template's
    converter opened in the builder shows the `each` mapping as "Rename"
    (the type select has no `each` option) without its nested mappings, and
    `split_records` not at all. Saving keeps both (`updateMapping` spreads
    the old mapping), but picking another type in that select drops the
    lines. Show them, read-only at least. Found during #435.
64. ~~**Check the other `messaging.Subscribe` callers for cancel-before-Stop.**~~ (#459)
    #444 found the remote-agent gateway cancelling what its handlers wait
    on before stopping the subscriber, so the loop re-fetched the NAK'd
    message until it was dead-lettered. `Subscriber.Halt` now exists for
    this. Check `pkg/sdk/lifecycle.go`, `cmd/data-filter`,
    `cmd/data-converter` and `cmd/tenant-consumer/bridge.go` for a handler
    that returns an error once a context is cancelled ahead of `Stop`.
    Found in #444.
65. ~~**Two remote-agent tests sit on fixed 4 s waits.**~~ (#460)
    `TestOutput_HoldsWhileAgentOffline_NoRedeliveryCount` sleeps four
    AckWaits and `TestOutput_TakesOnlyItsPredecessorsMessage` polls for 4 s
    to prove a message never comes; with cleanup each takes ~6 s. The
    second could wait for the consumer's ack floor to pass both messages
    instead. Not flaky, just slow. Found in #444.

66. ~~**The remote agent's stop tests don't pin cancel-after-halt, and a
    reconcile can start a member on a cancelled context.**~~ (#461) The test seam
    in `src/cmd/remote-agent/service.go` (`afterCancel`) fires after the
    halts, so moving `sess.cancel()` back to the top of `endSession`
    passes both stop tests. Separately, if `endSession` runs during a group
    reconcile, a member subscribed at `groups.go:~235` starts with an
    already-cancelled context and NAKs until the lock at `:~252` halts it
    (older than #447, tiny window). Add a seam right after the cancel and a
    reconcile test. Found in review of #447.
67. ~~**CI never runs `make lint-connector`.**~~ (#462) `make lint` runs it beside
    lint-tenant and lint-openapi, but the Go lint job in `build-push.yml`
    does not, so a connector that bypasses the SDK passes CI. Add it as a
    step (and to `TestEveryLintCheckStillGates`) once it is clean on main.
    Found during #446.
68. ~~**golangci-lint's caches barely help.**~~ (#463) On main the action restores a
    1.4 MB `golangci-lint.cache-…` entry and still spends 2 m 18 s, and
    setup-go's Go build cache uses one key for every Go job, so whichever
    job saves first (a `-race` test shard) wins and the lint job's own
    build output is never kept. A lint-specific `GOCACHE` entry could take
    a minute off; measure before and after. Off the critical path since
    #446. Found during #446.
69. ~~**`promtool test rules` takes four minutes**~~ (#464) because the backup alert
    tests (#404) evaluate up to ten days at one-minute steps. If the
    Alert rules job ever becomes the slowest before a deploy, name the
    test groups and split them over matrix legs with `--run`, with a guard
    that every group runs in exactly one leg. Found during #446.
70. ~~**An open UI tab never learns that a newer UI is deployed.**~~ (#551) The bundle
    is one file with no lazy chunks, so a tab left open across deploys
    keeps running the old code against the new API. That is how #450's
    "Pipeline 15:26:55" happened: a pre-2026-10-14 tab still sent a
    generated name on every Deploy. Write the build's commit to a
    `version.json` beside `index.html`, poll it (and check on focus), and
    show a "A newer version is available, reload" banner. Found during #450.
71. ~~**`ui/src/pages/Dashboard.tsx` is dead code**~~ (#513): no route renders it.
    Delete it, or route it if a dashboard is wanted. Found during #450.
72. ~~**A linked builder tab's `deployedName` never re-syncs with the
    server.**~~ (#502) Opening a connection whose canvas is already linked
    (`PipelineBuilder.tsx` edit flow) only switches to it, so a name changed
    elsewhere leaves the tab and `deployedName` agreeing with each other and
    not with the server; Deploy then sends no name. Refresh `deployedName`
    from the loaded connection on edit-load (and show the server's name if
    the tab was never renamed). Found in review of #450.
73. ~~**A failed workspace delete leaves state as it was**~~ (#514) although
    `TenantSelector`'s catch says "checkAuth will refresh state
    regardless"; it never calls checkAuth. Fix the comment or the code.
    Found during #450.
74. ~~**The Connections list can show the previous workspace's rows.**~~
    (#501)
    `ConnectionsList.tsx`'s own load effect has no latest-only or cancel
    guard, so on a slow switch from A to B, A's answer can land after B's
    and the list shows A's connections under B. Give it the same guard as
    the connections store's `load()`. Found in review of #450 (#466).
75. ~~**The sidebar's status counts cover at most 100 connections.**~~ (#541) They
    come from the store's loaded items (`limit=100`), while the badge shows
    the API total, so a workspace with more than 100 shows a badge that
    disagrees with the running/stopped/error cards. Count by status on the
    server, or label the cards as a sample. Found in review of #450 (#466).
76. ~~**A file-consumer pod can adopt a replacement without publishing it.**~~ (#500)
    If a pod's stat of a known name fails at load (so it has no stamp),
    another pod saved stamp S, and the file is now a newer S', `mergeSaved`
    leaves it alone and the next poll adopts S' as done. Needs a stat
    failure, two pods and a replacement at once. Skip adoption in
    `pollOnce` when the saved row has a different stamp. Found in review of
    #420 (#465).
77. ~~**Every file-consumer poll stats every file in the folder.**~~ (#537) Since
    #420 known files are checked for replacement too, so a share with
    thousands of files costs one SMB round trip per file per poll. Consider
    a cheaper change signal (directory mtime, or stat known files less
    often). Related to #426. Found in review of #420 (#465).
78. ~~**Nothing in the UI reads `GET /api/v1/connections/{id}/metrics/stream`
    any more.**~~ (#651, dropped the route) Its only client was `ui/src/services/websocket.ts`, deleted
    in #428 without ever being imported. `HandleMetricsSSE` is still
    mounted (`src/pkg/managementapi/handler.go`) and listed in the OpenAPI
    registry, and `infrastructure/scripts/e2e-test.sh` probes it. Either
    wire the builder's live metrics to it through a relative URL, the way
    `services/workerEvents.ts` does, or drop the endpoint. Dropping it is
    a public API change, so that PR gets `agent:needs-human`. Found in
    #428.
79. ~~**`TestEveryLintCheckStillGates` matches raw step text**~~ (#462)
    (`src/pkg/managementapi/lintgates_guard_test.go`), so a commented-out
    `gofmt -l .`, `make lint-tenant` or `check rules` line still satisfies
    it. Strip shell comments first, as the shard guard does since #443
    (`stripShellComments` in `gotestshards_guard_test.go`). The alert-rules
    step is already covered by running it (`TestRuleTestGroupsRunOnce`).
    Found during #443.
80. ~~**Every new alert test edits the workflow.**~~ (#495) Since #464 a new test
    group in `infrastructure/prometheus-rules-test.yml` must also be listed
    in a leg of the `alert-rules` matrix in `.github/workflows/build-push.yml`,
    so any PR that adds an alert test touches `.github/` and is
    `agent:needs-human`. Move the leg lists into a file under
    `infrastructure/` (say `prometheus-rules-test-legs.yml`) that the job
    reads, keeping only the leg count in the workflow, and point
    `TestRuleTestGroupsRunOnce` at it. Found in review of #468.
81. ~~**A subscriber's `Stop` waits out its fetch.**~~ (#494) `Subscriber.loop` in
    `pkg/messaging` fetches with `MaxWait(2s)` and `Halt` cannot cut that
    short, so every stop takes up to 2 s even when nothing is held. It is
    most of what the remote-agent tests still spend (a stop in each
    cleanup) and it slows every pipeline stop and redeploy. A fetch that
    also ends on the stop channel (a context-aware `Fetch`) would make
    `Stop` return at once. Shared code: every connector's subscriber.
    Found during #460. Done with short polls instead; the remote-agent
    gateway still ends its handlers' scope right after `Halt`, which is
    #576.
82. ~~**GCS `PutStream` commits a partial object when the body fails.**~~ (#524)
    `pkg/objectstore/gcs.go` calls `w.Close()` after a failed `io.Copy`,
    which finalises the upload; aborting needs the writer's context
    cancelled instead. S3 and Azure abort. A failed `vrsky-cli backup` on
    GCS can leave a cut-off archive that fails restore loudly (no final
    chunk) but still looks like a backup in `list`. Found during #430.
83. ~~**`pgRestore` in `vrsky-cli` has no unit test.**~~ (#523) Its error precedence
    (an archive read error wins over pg_restore's exit status) and the
    drain after pg_restore exits, which is where a chunked archive's final
    chunk and the gzip checksum get checked, are only exercised by the DR
    drill's happy path. Test them with a fake `pg_restore` script first on
    `PATH`: one that exits 0 early, one that fails, one that reads all of
    stdin, each against a good and a damaged archive. Found in review of
    #471.
84. ~~**A backup archive isn't bound to its object key.**~~ (#549) Anyone who can
    write to the bucket can copy an older valid archive over the newest
    key, and `verify` and `restore` accept it. Put the stamp (and the key
    name) in the `VRSKYBK1` header, so it is part of every chunk's AAD,
    and have `backup verify` and `restore` check it against the key they
    were given. Changes the format (`VRSKYBK2`; keep reading v1 until it
    ages out). Found in review of #471.
85. **Delete the legacy single-seal restore path** in `vrsky-cli`
    (`openArchive`'s `crypto.DecryptBytes` branch) once the 14-day
    retention holds only chunked archives, i.e. 14 days after #471 reaches
    production and the CronJob has run on it. Until then restore still
    opens archives sealed directly under `ENCRYPTION_KEY`; removing it
    finishes the key separation. Found in review of #471. Filed as #722.
86. ~~**The file destination's host folder is fixed to `data/output`.**~~ (#553)
    #422 lets `.env` pick the host folder behind `/data/input`
    (`VRSKY_FILES_HOST_DIR`), but file-producer still mounts the
    repository's `data/output`, so a Windows user can read from their home
    folder and not write to it. A second variable for `/data/output`, with
    the same fixed target and the guard in
    `compose_files_mount_guard_test.go`, would close that. Found in #422.
87. ~~**Rename and `each` leave a dotted source in place.**~~ (#525) With the node's
    `drop_unmapped` off, both read `source` as a path but remove it with
    `delete(result, m.Source)` (`src/cmd/data-converter/main.go`, the
    `rename` and `each` cases), which only deletes a top-level key. So
    `order.items` → `lines` keeps `order.items` next to the new `lines`.
    Either delete along the path (a behaviour change for existing
    pipelines, so say so in the PR) or document it. The editor's `each`
    help text says so since #458. Found in #458.
88. ~~**Converter editor accessibility.**~~ (#542) Nested mapping rows repeat the
    accessible names "Mapping type" and "Remove mapping" with no row
    context, so a screen reader can't tell rows apart, and a row's
    warnings aren't tied to its inputs with `aria-describedby`
    (`ui/src/components/Pipeline/ConverterMappingsEditor.tsx`). Name rows
    by position or target ("Remove mapping 2", "Item mapping type for
    lineObjectNumber") and point the inputs at the warning list. Found in
    #458.
89. ~~**A deleted backup CronJob is silent.**~~ (#526) If `vrsky-mgmt-backup` is
    deleted (by hand, or a failed re-apply), its kube-state-metrics series
    end, and both `MgmtBackupMissing` and `MgmtBackupSuspended` match
    nothing, so no backups run and nobody is paged. An `absent()` rule on
    `kube_cronjob_created{namespace="vrsky-database", cronjob="vrsky-mgmt-backup"}`
    while `vrsky-backup-config` exists would catch it; mind the parked
    nights (no samples at all then). Alert rules only. Found in review of
    #473.
90. ~~**The Postgres manifests call the StatefulSet production uses
    "dev-only".**~~ (#527) `statefulset.yaml` opens with "DEV / SINGLE-NODE ONLY" and
    `cnpg-cluster.yaml` says it replaces it, but production runs that
    StatefulSet (`postgresql`, the disk Azure Disk Backup snapshots, see
    `docs/DR.md`) and no CNPG cluster. Either say so in both headers and the
    README, or plan the move to CNPG with its own backup. Manifests: PR plus
    `agent:needs-human`. Found during #427.
91. ~~**A late status write can still land over a newer start's `running`.**~~ (#423)
    #456 left a window in api, sftp, cloud-storage and tenant: with the
    6-connection DB pool saturated, a new start's lookup and its `running`
    UPDATE can both get a connection before an old poller's `stopped` or
    `error` UPDATE does, and the old write lands last. `handleStopCommand`'s
    `stopped` write races a new start's `running` the same way. Fix with a
    conditional UPDATE: the `running` write returns `started_at`, and the
    ending and stop writes add `AND started_at = $n`. Or route the writes
    through the StatusWrite ordering #423/#424 adds to `sdk.StartGuard`.
    Found in review of #456.
92. ~~**The SFTP and cloud-storage consumers forget what they published on
    every restart.**~~ (#538) Their done set is the in-memory `processed` map in
    `runPoller` (`src/cmd/sftp-consumer/service.go`,
    `src/cmd/cloud-storage-consumer/service.go`, poll mode). With `after_action:
    none`, every restart or deploy publishes every file still in the
    remote folder or bucket again. With `delete` or `move` they also have
    #425's overlap: during a rolling update both pods list the same file
    and both can publish it before one removes it. `strategy: Recreate`
    alone would only fix the second, so port the file consumer's saved
    done set (#391, `src/cmd/file-consumer/known.go`) first, then decide on
    Recreate. The other polling consumers (api, db, salesforce, the ERP
    and retail ones, tenant) were not checked for the overlap; each one's
    cursor handling decides whether two pods for a few seconds can publish
    twice. Found in #425.
93. ~~**The `acr-pull` copy in `vrsky-ui` never refreshes.**~~ (#497)
    `deploy-ui-azure.sh` copies it from `vrsky-platform` once, and only a
    human runs that script; the deploy job rolls the UI with
    `deploy-core-azure.sh`, which doesn't copy. After an ACR password
    rotation the next UI rollout can't pull. Add `vrsky-ui` to
    `copy-acr-pull.sh` (#431), which already runs on every deploy. There
    is also no written runbook for rotating the ACR password itself (now
    item 98).
    `infrastructure/azure/**`: PR plus `agent:needs-human`. Found in #431.
94. ~~**A failed `acr-pull` apply can print the registry password.**~~ (#496)
    `deploy-backup-azure.sh` pipes the copied Secret into a bare
    `kubectl apply -f -`. On an existing object a failed apply can print
    "error when applying patch:" with the patch, new `.dockerconfigjson`
    included, into the deploy log, which anyone with repo access can read.
    Capture the output and print only a generic line and the exit code, as
    `copy-acr-pull.sh` does since #431, with a stub test like
    `TestCopyACRPullScript`'s "apply fails". `deploy-ui-azure.sh`'s copy
    into `vrsky-ui` has the same leak; fix it with item 93.
    `infrastructure/azure/**`: PR plus `agent:needs-human`. Found in review
    of #431.
95. ~~**A stop command cancels a connection whatever tenant it names.**~~ (#498) Every
    command-driven consumer's `handleStopCommand` looks the connection up in
    its active map by ID alone and cancels it; only the `stopped` UPDATE
    filters on the command's `tenant_id`. A stop carrying the wrong tenant
    (it would have to be published on internal NATS; the management API
    sends the right one) stops another tenant's poller and leaves its row
    saying `running`. Keep the tenant on each active entry and ignore a stop
    whose tenant doesn't match. Tenant isolation: PR plus
    `agent:needs-human`. Since #423 the status order is already keyed by
    tenant and connection, so such a stop can't reorder the real tenant's
    writes. Found in review of #487.
96. ~~**Two more file-consumer messages show the path on the volume.**~~ (#499) A
    watched file that fails to ingest sends an `error` event with the raw
    Go error (`src/cmd/file-consumer/service.go`, the `ingErr` event in
    `pollOnce`), and `os.Stat`, `os.ReadFile` and `os.Open` put
    `/data/input/<tenant-id>/…` in it. The sample-data endpoint returns
    `pickSampleFile`'s errors as they are ("directory does not exist:
    /data/input/<tenant-id>/…", or `os.ReadDir`'s own text). Name the
    folder with `folderLabel` and keep only the operating system's reason,
    as `readFailureMessage` does since #409. Found in review of #455.
97. ~~**Front Systems keeps its webhooks after a stop.**~~ (#503) A stop forgets the
    connection but never unregisters its callback at Front Systems, and
    `/frontsystems/events/{id}` publishes for any connection that exists,
    running or not. So a stopped pipeline still takes in events, and a
    stop then start registers the callback a second time (Front Systems may
    then deliver each event twice). Unregister on stop, or look up existing
    registrations before posting, and refuse events for connections that
    aren't running. Older than #429, which only stopped two concurrent
    starts from both registering. Found during #429.
98. ~~**Two small leftovers in the Connections list.**~~ (#515) A delete that answers
    after a workspace switch still runs `setTotal(prev => prev - 1)` on the
    new workspace's total, which can skew its page count. And a failed load
    shows "No connections yet" next to the error toast; an error state with
    a retry would read better. Found in review of #501.
99. ~~**No runbook for rotating the ACR password.**~~ (#539) The password enters the
    cluster in `deploy-azure.sh` step 2 (`vrsky-platform`, `vrsky-storage`)
    and `minio-images-acr.sh --repoint` (`vrsky-storage`), and every deploy
    copies it on into `vrsky-database` and `vrsky-ui` (#497). Nothing says
    which of these to run after `az acr credential renew`, in which order,
    or how to check every namespace pulls again. Write it in
    `docs/operator/`. Split out of item 93.
100. ~~**The builder's edit route loads only the first connection it sees.**~~ (#516)
    `useEditConnectionLoad` sets `editLoadDone` once and never resets it
    when `:id` changes, so going from `/connections/A/edit` to
    `/connections/B/edit` on an open builder never switches to or imports
    B; the page stays on A's canvas. Reset it per id (and drop the linked
    canvas id with it). The #502 name sync stays safe meanwhile, because the
    store only applies a name to a canvas linked to that connection. Found
    in review of #502.
101. ~~**A stale edit-route answer can undo a rename deployed meanwhile.**~~ (#540) The
    #502 sync reads the canvas when the GET answers. If the user renames the
    tab and Deploys before that, `deployedName` already equals the new tab,
    so the old answer counts as "not renamed" and puts the old name back on
    both. The server keeps the new name; the tab is wrong until the next
    edit-route open. Capture `deployedName` when the request goes out and
    skip the sync if it changed. Found in review of #502.
102. ~~**A file-consumer start that couldn't read its checkpoint saves its
    guess anyway.**~~ (#536) `loadKnown`'s fallback after a failed checkpoint read
    takes every file in the folder as done with its stamp now, and its
    comment says this isn't saved. But the first real change saves it:
    `saveKnown` takes the `savedGen == ""` path, which writes a snapshot
    with no merge (a deletion-only poll writes it with no read at all). That
    snapshot can replace another pod's stamp S for a file with an
    unpublished S', which that pod then adopts and never publishes, and it
    makes the other pod skip new files the fallback took as done. Merge
    before that first snapshot, or keep the fallback's names out of it.
    Found in review of #500.
103. ~~**A workspace deleted elsewhere stays in the selector.**~~ (#552) Deleting it
    again answers 403 or 404, and since #514 `TenantSelector` only shows
    that error. The server did answer, so a `checkAuth` on 403/404 can't
    turn a network blip into a logout; it would drop the stale workspace.
    Found in review of #514.
104. ~~**The Postgres README's "Architecture" list is out of date.**~~ (#554) It says
    50GB "via Longhorn distributed storage" with "Full durability via
    Longhorn replication", but `statefulset.yaml` asks for `local-path` and
    production runs on `managed-csi` (the rewrite in
    `infrastructure/azure/deploy-azure.sh`), one Azure disk with no
    replication. Its resources line says requests of 2 CPU and 4GB, but the
    StatefulSet requests 250m and 512Mi. Fix the three lines. Manifest
    directory, so PR plus `agent:needs-human`. Found during #527.
105. ~~**The MinIO manifest calls itself dev-only too.**~~ (#555)
    `infrastructure/kubernetes/minio/deployment.yaml` opens with "MinIO —
    DEV / SINGLE-NODE ONLY (#136)" and "NOT for production", but
    `deploy-azure.sh` installs it on AKS and production keeps its data on a
    managed disk (`docs/operator/cost-parking.md`). Check what production
    runs, then fix the header as #527 did for Postgres. Manifest, so PR
    plus `agent:needs-human`. Found in review of #527.
106. ~~**Run the SFTP and cloud-storage consumers with `strategy: Recreate`.**~~ (#620)
    Since #538 they keep their done set, so a restart no longer publishes
    everything again, but a rolling deploy still runs two pods for a few
    seconds. With `after_action: delete` or `move` both can list and
    publish the same file before either removes it (#425's overlap). Set
    `strategy: Recreate` on `vrsky-sftp-consumer` and
    `vrsky-cloud-storage-consumer` in `connectors.yaml`, as #425 did for the
    file consumer. Manifest, so PR plus `agent:needs-human`. Found in #538.
107. ~~**The SFTP consumer publishes a file still being uploaded.**~~ (#562) It has no
    stability check: a file listed mid-upload is published half-written.
    Since #538 the next poll sees the new size and publishes the finished
    file as well, so the complete file arrives, after a partial one. Wait
    for the same size and mtime on two polls first, like the file consumer
    (#374). Found in #538.
108. ~~**The SFTP and cloud-storage connector pages name fields the code
    doesn't read.**~~ (#564) `docs/connectors/sftp.md` says `sftp.path`; the consumer
    reads `remote_dir` (and `file_pattern`, `poll_interval_seconds`,
    `move_dir`, `host_key`, none documented). `cloud-storage.md` says
    `event_mode`; the consumer reads `mode`, and `after_action`,
    `move_prefix`, `file_pattern` and `poll_interval_seconds` are missing.
    Check against `getSFTPConfig`/`getConfig` and the UI property panel.
    Found in #538.
109. ~~**A done set's changes can be written on a snapshot nobody reads.**~~ (#723)
    `ownsSaved` (`src/pkg/doneset`, and `src/cmd/file-consumer/known.go`)
    reads only the changes row. If another poller's snapshot and changes
    reset land between that read and the changes write, or another poller
    writes a snapshot and its changes reset fails, this poller keeps writing
    changes on its old snapshot and every reader ignores them until its next
    snapshot, which on a quiet folder can be days. A restart in between
    publishes those names again. Bound it: compare the snapshot's gen every
    Nth save, or force a snapshot after N changes-only saves or X minutes.
    Found in review of #538. Filed as #723.
110. ~~**The SFTP and cloud-storage consumers never retry a failed
    after-action.**~~ (#640) A file whose `delete` or `move` failed is done, so it
    stays in the folder for good; before #538 a restart published it again
    and retried. Retry the after-action for done names still listed (with
    `delete`/`move` a done name should not be there), with a backoff.
    Found in review of #538.
113. ~~**The file connector page still says every check looks at every
    file.**~~ (#564) Since #537 a folder with more than 1 000 published files has
    them checked for replacement in turns, so a replaced file there goes
    out up to `ceil(files/1000)` checks later (about 50 s at 10 000 files),
    not after two. `docs/connectors/file.md`, the paragraphs on moving files
    out and on replaced files. Left out of #537 because another worker had
    `docs/` at the time.
114. ~~**A file-consumer checkpoint row that can't be decoded is never
    replaced.**~~ (#563) Since #536 a start that couldn't read its checkpoint saves
    nothing until a read works. For a row that fails to decode that is
    never: the watcher logs an Error every poll and falls back to its guess
    at every start. Before #536 the first change overwrote it. Nobody can
    read such a row, so a decode error (not a store error) could count as
    "no checkpoint" in `settleGuess`, the deferred baseline (#409) and
    `keepSavedStamps` (#500). Found in review of #536.
111. ~~**The rest of the Postgres README still talks about Longhorn.**~~ (#618) #554
    fixed the "Architecture" list and the Storage section's first line, but
    `infrastructure/kubernetes/postgresql/README.md` still says "PVC not
    bound: Verify Longhorn is running", has Longhorn in "Increase Storage"
    (expansion on `managed-csi` works differently, and needs checking), and
    links Longhorn's docs under References. Manifest directory, so PR plus
    `agent:needs-human`. Found in #554.
112. ~~**The MinIO README's "Architecture" list is out of date too.**~~ (#619)
    `infrastructure/kubernetes/minio/README.md` says 100GB "via Longhorn
    distributed storage" and requests of 1 CPU and 2GB, but
    `deployment.yaml` claims 8Gi on `local-path` (`managed-csi` in
    production) and requests 50m and 512Mi. Its "High Availability" section
    still reads as if production didn't run `deployment.yaml`, and its
    bucket tree gives `temp/` a 15-minute TTL where `setup-job.yaml` sets
    one day. Manifest directory, so PR plus `agent:needs-human`. Found in
    #555.
115. ~~**A reload during a UI rollout can load a blank page.**~~ (#600) With three UI
    replicas and `maxSurge: 1`, `index.html` from a new pod can name
    `/assets/index-<new>.js`, which an old pod answers with 404 (its
    `error_page 404 /index.html` sends HTML for the script). The #551 banner
    can show as soon as the first new pod serves, so a quick Reload can hit
    this. Keep the previous build's assets in the new image, or have the
    banner wait for two matching checks. Found in review of #551.
116. ~~**`checkAuth` signs the user out when `/me` fails for any reason.**~~ (#611)
    `getMe` returns null on every failure, and `ui/src/store/authStore.ts`
    clears the user and workspaces whenever it gets null, so a network
    error or a 5xx on `/me` (at app load, after a workspace delete, after a
    403/404 on a delete since #552) sends a user with a working session to
    the login page. The session token stays, so a reload recovers. `getMe`
    drops the token only on a 401 of its own, so `checkAuth` can tell the
    two apart the way `reportUnauthorized` in `services/sessionExpiry.ts`
    does: keep the state while the token is still there and say the
    refresh failed. Auth state, so PR plus `agent:needs-human`. Found in
    #552.
118. ~~**An SFTP or cloud-storage done set that can't be decoded stops the
    poller for good.**~~ (#617) `doneset.Set.Load` (`src/pkg/doneset`) returns the
    same error for a row it can't decode as for a store error, and both
    pollers publish nothing until `Load` works, logging an Error every poll.
    A row that fails to decode never loads, so the connection publishes
    nothing until someone fixes the row by hand. Treat a decode error as no
    saved set there too, as #563 does for the file consumer (`loadSaved`
    and `errSavedUndecodable` in `src/cmd/file-consumer/known.go`): the
    first-start rule for these pollers publishes every file in the folder,
    so decide first whether that or "everything present is done" fits.
    Found in #563.
119. ~~**The SFTP and cloud-storage editors show a poll interval they don't
    save.**~~ (#589) Both consumer panels in
    `ui/src/components/Pipeline/PropertyEditor.tsx` show
    `poll_interval_seconds ?? 60` but write the field only when it is
    edited. The consumers read unset as 0, "poll once", so a node saved
    without touching the field shows 60 in the editor and polls once, then
    stops. Write 60 on mount, as `PollOrMethod` in the same file does for
    the retail connectors' 300, or show 0. The connector pages describe the
    current behaviour (#564). Found in #564.
120. ~~**Cloud-storage event mode ignores `prefix` and `file_pattern`.**~~ (#594)
    `runEventLoop` (`src/cmd/cloud-storage-consumer/service.go`) ingests
    every key a notification names, and the S3 parser takes every record,
    not only `ObjectCreated` ones (Azure and GCS filter by event type). The
    editor still shows Prefix in event mode. Either apply `prefix` and
    `file_pattern` to event keys and skip non-create S3 records, or say in
    the panel that the notification must be scoped. Documented as is in
    #564. Found in #564.
124. ~~**A refresh after a refused workspace delete resets the page.**~~ (#630)
    `TenantSelector` calls `checkAuth()` after a 403 or 404, `checkAuth`
    sets `isLoading: true`, and `ui/src/components/Auth/ProtectedRoute.tsx:24`
    swaps the page for the spinner and remounts the builder, so open
    panels, the event history and the selection are lost (the canvas
    survives in `canvasStore`). Since #552 a non-owner's 403 does this too.
    A refresh that doesn't touch `isLoading` would avoid it; that changes
    the auth store, so PR plus `agent:needs-human`. Found in review of #552.
125. ~~**`checkAuth` can select a workspace that isn't active.**~~ (#637) When the saved
    workspace is gone it falls back to `meData.current_tenant`
    (`ui/src/store/authStore.ts` ~193), the server's `tenants[0]`, without
    checking `status === 'active'`, which `switchTenant` would refuse. Auth
    state, so PR plus `agent:needs-human`. Found in review of #552.
130. ~~**Refuse a cloud-storage `move_prefix` inside `prefix`.**~~ (#567) The listing
    is recursive, so an object moved to a `move_prefix` under `prefix` is
    a new key at the next poll and is published again. Its second move
    copies it onto its own key and then deletes it: on Azure and GCS that
    copy succeeds and the object is gone (S3 refuses a copy onto itself, so
    there the after-action fails and the object stays). `start` in
    `src/cmd/cloud-storage-consumer/service.go` already refuses `move`
    without `move_prefix`; it could refuse one inside `prefix` the same
    way, and the editor could say so. The docs warn about it (#564).
    Found in review of #564.
131. **Stop reading `VRSKYBK1` backups** in `vrsky-cli` once the 14-day
    retention holds only `VRSKYBK2` archives, i.e. 14 days after #549
    reaches production and the CronJob has run on it. Delete the v1 branch
    of `readBackupHeader` and `backupKDFInfo`, and with item 85 the
    `--allow-unbound` flag and the unbound warning, so every archive
    restore accepts is bound to its key. Update `docs/DR.md` and
    `docs/operator/backup.md`. Found in #549. Filed as #722.
133. ~~**A cloud-storage start the consumer refuses leaves the connection
    `running`, ingesting nothing.**~~ (#724) `StartConnection` in
    `src/pkg/managementapi/handler.go` writes `running` once the
    orchestrator has deployed, and `RestoreRunning` keeps it. The consumer's
    refusals in `startConnection` (`src/cmd/cloud-storage-consumer/service.go`,
    `move` without `move_prefix`, and since #567 a `move_prefix` the listing
    of `prefix` returns, in poll mode only: event mode warns since #594) return before `claim.Activate` and write no status,
    so only the worker log says why. Refuse these configs in the start-time
    validator (`src/pkg/managementapi/nodeconfig.go`, so the user gets a 400
    with the reason) and/or have the worker write `error`; and show the
    rule at the "Move to prefix" field in
    `ui/src/components/Pipeline/PropertyEditor.tsx`. The rule is the
    consumer's `validateMoveOutsideListing`. Found in review of #567. Filed as #724.
134. ~~**Check `move_prefix` in cloud-storage event mode once it applies
    `prefix`.**~~ (#594) Event mode ignores `prefix` (item 120), so #567 checks the
    start in poll mode only and relies on `afterAction` refusing a move
    onto the object's own key. A moved object that the bucket notification
    covers is still ingested a second time. If item 120 makes event mode
    apply `prefix`, run the same start check there. Found in #567. #594
    runs it there but only warns: a moved key comes back as
    `move_prefix/<base>`, which the own-key guard refuses, so the cost is
    one duplicate publish, and refusing would stop connections already in
    production.
126. **Turn on Sitoo incremental polling in the POS sales template**
    (`ui/src/onboarding/templates.ts`). #457 added `incremental` for
    `orders`, but the template polls `transactions`, which the Sitoo API
    reference does not list. Waits on human item 9: the sandbox has to show
    which collection holds receipts and that `orderidfrom` with
    `sort=orderid` behaves as documented before the template changes. The
    `incremental` key also goes into `consumer/sitoo` in
    `ui/src/types/nodeConfig.ts`, or templates.test.ts rejects it. Found
    during #457. Filed as #738.
127. **Sitoo incremental for collections other than `orders`.** #457 ships
    it for `orders` only, because `orderid` is unique and the API reference
    documents both its filter and its sort. `products` has a
    `datelastmodified` filter but no documented sort, and a timestamp cursor
    is not unique, so records sharing a second need a tiebreaker. Needs a
    Sitoo sandbox to check sort and tie order first. Found in review of
    #457 (#472). Filed as #738.
128. ~~**A far-future cursor value freezes the BC consumer's cursor**
    (`cursorTracker`).~~ (#591) One record stamped years ahead sets the watermark
    there, and every later poll asks only for records after it. Ignore or
    log values above now + overlap. Found in review of #457 (#472).
129. ~~**The Sitoo `base_url` is unvalidated tenant config.**~~ (#616) A tenant can
    point the consumer, with its Basic-auth credential, at any host,
    internal ones included (SSRF). The webhook path also builds
    `resourceURL` with the event's id unescaped; `url.PathEscape` it. Both
    touch connector security, so the PR gets `agent:needs-human`. Found in
    review of #457 (#472).
117. ~~**The SFTP consumer publishes temp names too.**~~ (#590) The file consumer
    skips dotfiles, `~*`, `*.tmp` and `*.part` until they are renamed
    (#374); the SFTP consumer has no such skip, so an uploader that writes
    `x.csv.part` and renames it gets both names published unless
    `file_pattern` excludes the temp one. Since #562 a temp file is waited
    on until it stops changing, but one left unchanged for the settle gap
    (5 to 30 s; a slow uploader, or a rename that comes late) still goes out
    under its temp name, and again under its final name. Skip the same names in
    `pollOnce`. Found in #562.
135. ~~**The other consumers still give up on a failed start, and a failed
    restore list restores nothing.**~~ (#725) #503 retries a Front Systems start that
    fails for a reason that passes (`src/cmd/front-systems-consumer/retry.go`).
    Every other command-driven consumer still gives up when its start fails
    (a database blip at boot restore, a partner API down) while the row says
    `running`, until someone stops and starts it. And `sdk.RestoreRunning`
    returns 0 when its list query fails, which looks the same as "nothing
    running", so a blip at that one query restores nothing on any consumer,
    Front Systems included. Move the retry loop next to `StartGuard` in the
    SDK (each consumer keeps its own transient/permanent split) and have
    `RestoreRunning` retry its list with the same backoff. SDK change, so
    alone. Found in #503. Filed as #725.
136. **Replay Front Systems events refused while a connection wasn't
    running.** Front Systems doesn't resend: an event answered 503 (start in
    progress or waiting to retry, boot restore, shutdown) stays failed in
    `GET /api/WebhooksEvents/{webhookId}?success=false` until someone resends
    it. #503 left the replay out. The resend call and both response bodies
    are undocumented beyond the API catalog and there is no live account to
    check them against, and an event whose 2xx got lost on the way back
    would be published twice, so it needs the event id as an idempotency key
    first. After a start activates, read the failed events since the
    connection last stopped and resend those; events refused with 410 after
    a stop were refused on purpose and stay. Found in #503. Filed as #726.
137. ~~**Decide whether `ui/src/pages/PipelineBuilder.tsx` goes into
    `coverage.exclude` in `ui/vitest.config.ts`.**~~ (#652) Decided: yes. A
    page-level deploy test (real page and stores, mocked canvas widgets)
    works, but rendering the builder counts about 1,667 more lines and took
    global coverage to 78.4 / 66.8 / 76.8 (statements / branches /
    functions) against the 80 / 75 / 80 thresholds. The page is excluded
    from the gate and `src/pages/PipelineBuilder.deploy.test.tsx` covers
    its deploy handler instead. Found in review of #580.
138. **Remember multi-target writes across remote-agent restarts.** Since
    #587 a message NAK'd after some of its targets wrote it skips those
    targets on redelivery, but only within one gateway process (in memory).
    After a restart or a rolling deploy every target writes it again. Keeping
    it across processes needs a JetStream key-value bucket (or a table) keyed
    by stream, sequence and target, with a TTL of the main stream's 72 h.
    A KV bucket is stream configuration: PR plus `agent:needs-human`. Worth
    it only if duplicates after a deploy turn out to matter to a customer.
    Found in #587. Filed as #727.
139. ~~**The SFTP test-connection preview can sample a temp file.**~~ (#601)
    `src/cmd/sftp-consumer/server.go` (~line 138) picks the first file
    matching `file_pattern`; with no pattern it can sample a `.part` or
    dotfile that the poller now skips (#590), so the preview can differ from
    what is published. Skip temp names there too, unless the pattern names
    them. Found in review of #590.
140. ~~**An `Edm.Date` `cursor_field` never sets the BC consumer's
    watermark.**~~ (#602) `cursorTracker.observe` in
    `src/cmd/business-central-consumer/service.go` parses the value with
    `time.Parse(time.RFC3339)`, and a date-only value (`2026-11-01`) fails,
    so the node stores no watermark and every incremental poll reads and
    sends the whole entity. Parse date-only values too (and write them back
    in the filter as a date literal), or refuse the config with a clear
    error. Found in review of #592.
141. ~~**Show "File pattern" in the cloud-storage editor in event mode.**~~
    (#594) `CloudStorageConfigEditor.tsx` rendered the field only in poll
    mode. Event mode applies `file_pattern` since #594, so the editor shows
    it for both modes. Done in #594.
142. ~~**One failed key in a multi-key event message with `after_action`
    `delete` or `move` makes the message loop.**~~ (#609) `runEventLoop` in
    `src/cmd/cloud-storage-consumer/service.go` left the whole message
    for redelivery when any key failed, but the keys that succeeded were
    already deleted or moved, so on redelivery their `get` failed and the
    message looped until the queue's retention dropped it. `pkg/objectstore`
    now returns `ErrNotFound` from `Get` and `GetStream` on S3, Azure and
    GCS, and event mode counts such a key as already handled (Info log, no
    publish, no after-action). Done in #609.
143. ~~**A date `cursor_field` can't see backdated records.**~~ (#629)
    Records dated before the watermark (posting last week's documents today)
    were never read. `lookback_days` (0 to 365, date fields only) filters
    `ge W − N` and remembers the whole window in the existing remembered set.
    Found in review of #602.
144. ~~**Changing `cursor_field` keeps the old watermark.**~~ (#610) Nothing
    reset the Business Central checkpoint when the field changed, so
    `postingDate gt <old DateTime>` was sent (likely a 400 every poll), or an
    old date was applied to a new field silently. The checkpoint state now
    records the field and the watermark is dropped when it changes; a legacy
    row without a field is taken to match. Found in review of #602.
145. ~~**A failed checkpoint save after a `cursor_field` change re-sends the
    whole entity.**~~ (#638) `saveProgress` only logged a failed save. After
    a field change the stored row still names the old field, so a save that
    failed, or a context cancelled at shutdown before it ran, made the next
    poll drop the watermark and read from the start again. `saveProgress`
    now returns the error and retries once on a fresh context, each attempt
    bounded; a poll after a field change that still cannot store keeps the
    checkpoint in memory and stores it before the next read. Found in review
    of #614.
146. ~~**A database blip on `/me` still signs users out.**~~ (#634)
    `SessionAuthMiddleware` answered 401 for every `ValidateSession` error,
    database errors included, so the UI (#611) signed users out. Only a
    rejected session (unknown, revoked, expired, user gone) is a 401 now;
    anything else is a 503 with a fixed body and a server-side log line.
    `GetMe`, `ChangePassword`, `DeleteAccount` and the tenant-header RBAC
    check classify the same way. Found in review of #613.
147. ~~**Other connectors still call a tenant-supplied host unchecked.**~~ (#639) #616
    added `pkg/safeurl` (https only, dial-time refusal of private, loopback,
    link-local and metadata addresses) for Sitoo. The same hole is open in
    every connector that builds a URL from node config and sends a credential
    with it; audit them, starting with the API consumer, the HTTP producer,
    Visma, Front Systems, Brightpearl and SAP S/4HANA. Move each to
    `safeurl.NewClient` and `CheckBaseURL`, one connector per PR; the API
    consumer and HTTP producer are the most exposed because their URL is
    free-form. Found in #616. API consumer done in #639 (plan
    `plans/issue-639-api-consumer-safeurl.md`; it allows public http and
    same-host redirects, via `safeurl.CheckRequestURL` and `NewClientWith`).
    HTTP producer done in #660 (plan
    `plans/issue-660-http-producer-safeurl.md`; mTLS client built on the same
    dialer via `safeurl.Options.TLSConfig`). Visma done in #661 (plan
    `plans/issue-661-visma-safeurl.md`; shared check in `pkg/vismaurl`, https
    only for `base_url` and `token_url`). Brightpearl done in #667 (plan
    `plans/issue-667-brightpearl-safeurl.md`; `base_url` override plus
    `datacenter`/`account_code`), checked in the connectors only: the
    management API's start-time check (`validateEdgeNodeConfig`, as for
    Sitoo) is still to add.
    Front Systems done in #677 (plan
    `plans/issue-677-front-systems-safeurl.md`; `callback_url` is not
    requested, so not checked).
    SAP S/4HANA done in #678 (plan `plans/issue-678-sap-safeurl.md`; `host`
    shape check, token URL, pagination kept on the configured origin),
    checked in the connectors only; the management API's start-time check is
    still to add.
    Business Central done in #686 (plan `plans/issue-686-bc-safeurl.md`;
    `@odata.nextLink` kept on the configured origin). All connectors on the
    list are done; the management API start-time checks are item 173.
148. ~~**Tenant API-key lookups turn a database error into a 401.**~~ (#643)
    `TenantAPIKeyMiddleware` and the API-key branch of `resolvePrincipalRole`
    treated every `GetTenantByAPIKeyHash` error as "invalid API key". The
    repository now returns `ErrAPIKeyNotFound` for no row (unknown, rotated,
    revoked, deleted tenant); that is a 401 and anything else is a 503 with a
    fixed body and a log line, as for sessions (#634). The target-API-key
    lookup in `CreateConnectionRequest` classifies the same way. Found in
    #634.
149. ~~**`GetMe` hides a failed tenant lookup.**~~ (#645) `GetUserTenants` errors
    became an empty tenant list and a 200, so a database blip right after the
    session check showed a signed-in user with no workspaces. Now a 503, as
    for the session lookup. Found in #634.
150. ~~**`TenantMemberMiddleware` turns a failed tenant read into a 404.**~~ (#662) After
    the membership check, any `GetTenantByID` error answers 404 "tenant not
    found", so a database blip on a tenant route looks like a deleted
    workspace. Tell `sql.ErrNoRows` (or the repository's not-found error)
    from the rest and answer 503 for the rest, like #634 and #645. The
    membership lookup just above it answers 500 for a database error; make
    that a 503 too. Found in #645.
151. ~~**Cloud-storage event mode never retries a failed after-action.**~~
    (#672) `ingestObject` logged it, the message was acked, and the object
    stayed in the bucket. Now the key goes to a bounded in-memory queue per
    connection and the after-action is retried with the poll-mode backoff,
    without publishing again; it is lost on restart. Found in #640.

152. ~~**The builder's "connection gone" redeploy has no page-level test.**~~ (#665)
    `PipelineBuilder.tsx` (~512-529) asks to redeploy as a new connection
    when the linked one was deleted, which changes the webhook URL. Add a
    case to `PipelineBuilder.deploy.test.tsx`. Found in review of #654.
153. ~~**Unit tests for `useNodeDrag`, `useCanvasPersistence` and
    `useConnectionDrawing`.**~~ (#663) The page test in #654 loads them for
    the first time and covers them only partly, so global branch and function
    coverage have about 2.5 points of room left. Tests for these hooks win
    the margin back. Found in review of #654.
154. **`GET /api/v1/connections/{id}/metrics/ws` has no caller either.**
    #651 removed `/metrics/stream`; the WebSocket route runs the same
    handler and nothing in the UI opens it. Remove it with `ClientRegistry`
    and `MetricsCache` if they have no other use. Public route, so PR plus
    `agent:needs-human`. Found in #651. Filed as #728.
155. ~~**Platform plan and quota changes are audited under the wrong tenant.**~~ (#685)
    The audit middleware files an entry under the caller's context tenant,
    so `platform.plan.set` lands in the operator's own workspace log, and
    since #637 nothing when the operator has no workspace selected. The
    legacy `PUT /api/v1/tenants/{id}/plan` and quota routes have the same
    gap. File them under the path's `tenant_id`. Found in review of #637.

156. ~~**Postgres TLS: the loose ends of #453.**~~ (#729) (1) Refusing plain
    connections is an edit of `pg_hba.conf` on the volume
    (`infrastructure/kubernetes/postgresql/README.md`, "Optional last step").
    Move it into the manifests with `hba_file` pointing at a ConfigMap, after
    the rollout has shown every client on TLS. (The rule was set by hand on
    the volume on 2026-11-03.) (2) Nothing alerts on the
    server certificate: cert-manager's metrics are not scraped. Add a
    PodMonitor and a rule on `certmanager_certificate_expiration_timestamp_seconds`
    for `postgresql-tls` (alert rules: PR plus `agent:needs-human` if it
    touches workflows). Found in #453. Filed as #729.

157. ~~**The builder loses work silently when localStorage is full.**~~ (#673)
    `canvasStore.saveToStorage` catches a failed `setItem` and only calls
    `console.warn`, so after a quota error the tab keeps editing in memory
    and the next reload brings back the last good save with no notice.
    Show a toast or banner (and keep the in-memory canvas) when a save
    fails. The hook tests in #663 pin the current "no throw, memory kept"
    behaviour, not the silence. Found in #663.

158. ~~**Cancelling the "connection gone" redeploy leaves the canvas unlinked.**~~ (#671)
    `deployCanvas` in `ui/src/pages/PipelineBuilder.tsx` calls `link(null)`
    as soon as the server answers 404, before the dialog asks. After Cancel
    the canvas is unlinked, so the next Deploy click creates a new
    connection without asking and the webhook URL changes silently. Clear
    the link only on Confirm, or ask again on the next Deploy. Found in #665.

159. ~~**A refused fan-out node redelivers to its healthy siblings.**~~ (#730) In the
    HTTP producer's `Deliver`, if one target node fails (now certain for a
    refused private URL) and a sibling succeeds, the whole message is retried
    five times and then dead-lettered, so the healthy sibling gets duplicates,
    and again on DLQ replay. Per-node ack/DLQ, or skipping nodes that already
    succeeded on redelivery (as #587 does for remote-agent multi-target
    writes), would fix it. Found in review of #669. Filed as #730.

160. ~~**`safeurl` dial errors show the resolved private address to the tenant.**~~ (#717)
    The error text includes the resolved IP and reaches the tenant's activity
    feed, so a tenant can map in-cluster DNS names to pod and service IPs. Keep
    the address in the server log and give the user "target address not
    allowed". The same text lands in a dead-lettered message's
    `X-Vrsky-Last-Error` header, which the tenant can read (Visma, Sitoo and
    the others). Part of #639. Found in review of #669 and #668. Filed as #717.

161. ~~**The HTTP producer logs its URL with userinfo.**~~ (#689) Logs and
    events print `httpCfg.URL` raw, credentials in `user:pass@` included. Use
    `u.Redacted()`. Predates #669. Found in review of #669.

162. **A non-UUID tenant id answers 503.** Since #662 any `GetTenantByID`
    error that is not "not found" is a 503 with an Error log line. A tenant
    id in the path or `X-Tenant-ID` that isn't a UUID most likely makes
    Postgres reject the query, so a client mistake reads as an outage and an
    authenticated user can fill the log with it. Validate the id up front and
    answer 403 or 404. Found in review of #675. Filed as #731.

163. ~~**`safeurl.CheckURL(field, raw, allowPrivate)`.**~~ (#700) `pkg/vismaurl` names
    `token_url` in its errors by trimming the `base_url` prefix off
    `CheckBaseURL`'s message, which breaks silently if that wording changes.
    SAP S/4HANA and Business Central have a `token_url` too. Add a field-named
    check to `pkg/safeurl` and have `CheckBaseURL` wrap it. Found in review
    of #668. SAP S/4HANA and Business Central moved to `CheckURL` in #708
    (`pkg/connectorurl`), which dropped the `token_url refused: base_url …`
    wrapping.

164. ~~**Connector docs say `sdk.Permanent` errors go to the DLQ.**~~ (#698)
    Every destination page now says what it drops and what it retries, checked
    against the code; the operator troubleshooting guide has a table per
    destination. The question this item also asked, whether a 4xx or an
    incomplete config should be dead-lettered so it can be replayed, is item
    175. Found in review of #668 and #674.

165. ~~**Check the Brightpearl default host.**~~ (#732) The connectors build
    `https://ws-{datacenter}.brightpearl.com/public-api/{account_code}`, while
    current third-party docs show `https://{datacenter}.brightpearlconnect.com/public-api/{account_code}`.
    Check Brightpearl's own API docs and change the default if it moved.
    Found in review of #674. Filed as #732.

166. ~~**The first after-action still deletes or moves blind.**~~ (#707) In event and
    poll mode the first (non-retry) `delete` or `move` after a publish runs
    without a stamp check, so a replacement uploaded under the same key
    during the publish is deleted or moved unpublished. #672 guards only the
    retries. Stamp before the fetch and compare before the first after-action
    too. Found in review of #676.

167. ~~**Conditional deletes for the cloud-storage after-action.**~~ (#718) The stamp
    check leaves a window between the Stat and the delete (for a `move`,
    through the copy). Close it where the store supports it: Azure `If-Match`
    on the ETag, GCS `ifGenerationMatch`, S3 `If-Match` (check MinIO first).
    Found in review of #676. Filed as #718.

168. ~~**Audit entries have no actor (high priority).**~~ (#695) `AuditMiddleware`
    reads the user from the request it wraps, but `SessionAuthMiddleware` and
    the API-key check add the principal further in, per route, so `user_id`
    and `actor_label` stay empty on every entry, while the Settings page
    promises "who". #685 fixed it for the operator's plan and quota writes
    only (the bag carries the actor there). Do the same for every route: let
    the session and API-key middleware record the principal in the audit bag,
    with `actor_kind` `api_key` for keys. Found in #685.

169. ~~**Owner writes under `/api/v1/tenants/*` are never audited.**~~ (#695)
    Plan requests, members, invites and API-key rotation write nothing to
    `audit_log` in production. `TenantIDMiddleware` skips `/api/v1/tenants`,
    and `TenantMemberMiddleware` sets the tenant only on the inner context,
    which `AuditMiddleware` never sees: an owner's
    `POST /tenants/{id}/plan-requests` with no workspace selected answers 201
    and writes no entry. The bag-based fix from 168 covers it: have
    `TenantMemberMiddleware` record the tenant in the audit bag. Until then
    the `plan.request` line in `docs/operator/billing.md` is wrong in
    production. Found in review of #685.

170. ~~**`safeurl.CheckBaseURL` quotes the raw base URL.**~~ (#700) Its errors use `%q`
    on the input, including the "must not carry a user name or password"
    error, which by definition holds a credential. Its runtime callers
    (Sitoo, Brightpearl, Visma, Front Systems, SAP S/4HANA, Business Central)
    can put that text in logs and the DLQ header. Use `safeurl.RedactURL`.
    While there, `RedactURL` should also refuse a fragment containing `@`
    (`http://apikey:1234#secret@host`). Found in review of #693.

171. ~~**Pagination has no page cap.**~~ (#699) The SAP S/4HANA and Business Central
    consumers follow next links until there are none, so a gateway that
    keeps returning them holds the poll forever. Cap the pages per poll
    (say 10 000) and log when the cap is hit. Found in review of #680.

172. ~~**Sample-data errors pass `err.Error()` through.**~~ (#717) Apart from a dial
    refusal, the sample-data endpoints of Sitoo, the API consumer, SAP and
    others return the raw error text, and a DNS failure names the cluster
    resolver (`lookup x on 10.0.0.10:53`). Map transport errors to fixed
    texts and log the detail. Found in review of #680. Filed as #717.

173. ~~**Start-time URL checks in the management API for every safeurl
    connector.**~~ (#708) Sitoo, the API consumer, the HTTP producer and Visma are
    refused by `ValidateNodeConfigs` when a connection starts, so the user
    gets a 400 with the reason. Brightpearl, Front Systems, SAP S/4HANA and
    Business Central check only in the connector (start, sample data, every
    delivery), so a bad URL shows up as an `error` status or a DLQ entry
    instead. Add their checks to the validator. Found in #667, #677, #678 and
    #686.

174. ~~**Tighten the Docker Hub mirror guard.**~~ (#720) `TestDockerfilesPullBaseImagesFromTheMirror`
    (#692) lets any non-Docker-Hub registry through, so a lookalike host
    (`mirror.gcr.io.example.com/...`) would pass; allowlist `mirror.gcr.io/`,
    `mcr.microsoft.com/`, `ghcr.io/` and `localhost`. It also covers only
    Dockerfiles and the buildx driver: workflow `services:` images, `docker
    run` images in workflows and the compose images CI starts can drift back
    to Docker Hub unnoticed. Found in review of #694. Filed as #720.

175. ~~**Ordered resume for Business Central incremental polls.**~~ (#733) A poll that
    hits the 10 000-page cap (#699) keeps its old watermark, so every later
    poll re-reads and re-sends the same pages and never reaches the rest. BC
    requests carry no `$orderby`, so the feed comes in key order and the
    watermark cannot be advanced to the largest value read without skipping
    unread records. Request `$orderby=<cursor_field> asc`, advance to the
    largest value strictly below the last value read, and rebuild the
    date-cursor remembered set for that prefix. First check against a live
    BC that server paging keeps its place with a non-key `$orderby`, and how
    slow it is on large tables. Found in review of #701. Filed as #733.

176. ~~**`RedactURL` keeps a password that lands in the query.**~~ (#717) For
    `http://apikey:1234?secret@host` url.Parse reads host `apikey`, port
    `1234` and query `secret@host`, and `RedactURL` shows it unchanged,
    because the HTTP producer's test pins `?email=a@b` as shown. #700 made
    `CheckBaseURL` stricter on its own; the HTTP producer and
    `CheckRequestURL` still show it. Decide whether "@" in a query with no
    userinfo should become `[invalid URL]` there too. Found in #700. Filed as #717.

177. ~~**Decide whether permanent errors should be replayable.**~~ (#734) Today a 4xx
    from the target (`401`/`403` included), an incomplete node and a payload
    that is not JSON are acked and dropped (`sdk.Permanent`, or a bare `return
    nil` in the Kafka, RabbitMQ, SFTP, cloud-storage, Salesforce and HTTP
    destinations); the payload is gone and `vrsky_dlq_messages_total` does not
    show it. A fixed credential or node would let the operator replay a `4xx`
    caused by config, as the URL checks already allow (#661, #677, #678, #686).
    Decide per case, and if some move to the DLQ, mark them so a retry does
    not loop for a message that can never work. The behaviour is listed in
    `docs/operator/troubleshooting.md`; update it with the change. Found in
    #698. Filed as #734.

178. ~~**A failed config read drops the message (high priority).**~~ (#704) Filed as
    #704. Every
    destination except the file one treats any error from its `getConfig` /
    `getTargets` (a Postgres blip, a secret that does not resolve) as "this
    connection is not mine" and acks. For visma, sitoo, sap-s4hana,
    front-systems, brightpearl, business-central, http, db, sftp, kafka,
    rabbitmq and cloud-storage the first ack is `ServesConnection`, which
    `pkg/sdk/lifecycle.go` calls before `Deliver`; it returns false on any
    error and logs nothing. Salesforce has none, and its `Deliver` acks at
    debug level. The filter and converter do the same in `getPipelineInfo`.
    Only "no such connection" or "no node of my type" should skip; other
    errors should be `sdk.Retriable`, and `ServesConnection` has to change
    with `Deliver`, as `file-producer` does (it answers true on a lookup
    error so `Deliver` can retry). Found in #698.

179. ~~**The database destination loses messages quietly (high priority).**~~ (#705)
    Filed as #705.
    `getTargetConnections` in `db-producer` `continue`s past a target it
    cannot open or ping, so a failed target is lost even when the others
    deliver; when no target is left it returns an error that `Deliver` logs
    at debug and acks, although the comment on `Deliver` and
    `docs/sdk/migration.md` said open and ping failures are `sdk.Retriable`.
    A row the database refuses (`insertRow`) is logged and skipped, and the
    message is acked. A node with no `host` is skipped the same way. Return
    `sdk.Retriable` for the first, and decide what a refused row should do
    (dead-letter the message with the row's error?). Found in #698.

180. ~~**The Sitoo destination drops a message for a refused `base_url`.**~~ (#721)
    `sitoo-producer` returns `sdk.Permanent` from `safeurl.CheckBaseURL`,
    while the HTTP, Visma, Brightpearl, Front Systems, SAP and Business
    Central destinations retry and dead-letter, so the message can be replayed
    once the node is fixed. Make it `sdk.Retriable`; the existing
    `TestDeliver_RefusesBadBaseURL` (`src/cmd/sitoo-producer/base_url_test.go`,
    ~line 61) asserts `sdk.IsPermanent` and has to be flipped with it. Found
    in #698. Filed as #721.

181. ~~**Salesforce REST writes skip rejected records and ack the message.**~~ (#735)
    `restWrite` logs a `4xx` per record and moves on; the message is acked
    and the rejected records are in no queue. When another record in the same
    message fails transiently, the whole message is retried and the records
    that went in are sent again, so `insert` creates duplicates. Decide
    whether the rejected records should be dead-lettered (as their own
    message) and whether retries should skip what already succeeded. The Bulk
    API path retries every non-`2xx`, a `4xx` too, so the two paths disagree.
    Found in #698. Filed as #735.

182. ~~**`sdk.RateLimited` carries a delay nothing reads.**~~ (#794) `sdk.RetryAfter` has
    no caller; the SDK NAKs and the redelivery follows the fixed backoff
    (1 s, 5 s, 30 s, 2 min) whatever `Retry-After` or the 5 s that Visma,
    Brightpearl, Business Central and SAP pass. Either honour it (NAK with a
    delay) or make the connectors use `sdk.Retriable` and say so. The Sitoo
    and Front Systems pages used to promise the hint; #698 removed that. Found
    in #698. Filed as #721.

183. ~~**`docs/connectors/database.md` describes a destination config the code
    does not read.**~~ (#705) The page shows `connection_string_secret_id`, `table` and
    `operation`; `db-producer` reads `database.host`, `port`, `user`,
    `password` (as `password_secret_id`), `database`, `sslmode`, `table` and
    `mode` (`insert`, `upsert` or `create_insert`) and skips a node without
    `host`. Check the editor and the consumer, then fix the page. The rest of
    `docs/NATS_ARCHITECTURE.md` (the retry sketch above "Dead Letter Queue",
    the `dead_letter_queue` stream name, who is notified) also predates the
    five-attempt DLQ; check it against `pkg/messaging`. Found in #698. Filed with #705.

184. ~~**SAP sessions are never logged off.**~~ (#736) Since #682 every delivery opens
    its own SAP security session (a fresh cookie jar), and nothing logs it
    off, so sessions pile up per technical user until SAP's idle timeout.
    Some SAP setups cap them. Watch the session count on the first real SAP
    tenant; if it matters, log off at the end of a delivery. Found in review
    of #696. Filed as #736.

185. ~~**Creating a workspace is not audited.**~~ (#719) `POST /api/v1/tenants` sits
    behind the session check only, with no workspace in the context, so
    `AuditMiddleware` drops it. File it under the created workspace once the
    handler has it (`recordAuditVerifiedTenant` after the insert, as
    `HandleAcceptInvite` does since #695). Found in #695. Filed as #719.

186. ~~**Anonymous requests are filed under any `X-Tenant-ID`.**~~ (#719) A request
    with no valid credential that sends a workspace id in the header is
    still written to that workspace's log (a 401 with no actor), so anyone
    can add rows to any workspace's audit log. Predates #695, which stopped
    it only for authenticated callers. Decide which unauthenticated routes
    need an audit entry at all (failed logins, say, belong in a security
    log, not a tenant's), and drop the rest. Found in review of #697. Filed as #719.

187. **SAP and Business Central build their default URLs twice.** Since
    #708 `pkg/connectorurl` checks the service root and token URL it builds
    from `host` (SAP) or `aad_tenant_id` (BC), while the connectors still
    build the URLs they call in their own `serviceRoot`, `apiRoot` and
    `effectiveTokenURL`. The host part cannot drift (checked by the host
    rule, or a Microsoft constant), but the paths could. Have the connectors
    take the builders from `pkg/connectorurl`. Left out of #708 to keep the
    connector edits clear of #704. Filed as #737.

188. ~~**The dev stack's `management-api` has no `ALLOW_PRIVATE_UPSTREAMS`.**~~ (#720)
    `docker-compose.yml` sets it on `http-producer` and both SAP services, so
    their mocks work, but the management API's start check refuses the same
    URLs: httpbin since #660, mock-sap since #708. Decide whether compose
    sets it on `management-api` too. Found in #708. Filed as #720.

189. ~~**The poll-mode after-action retry runs blind.**~~ (#718) The #640 retry pass
    calls `afterAction` for a key that is done at the listing's stamp,
    without a Stat check, so an object replaced with the same size within
    the same second (S3 listings have whole seconds), or replaced between the
    listing and the retry, is deleted or moved unpublished. Add
    `Object.Version` to `doneset.Stamp` (compared only when both sides have
    one), or make the same Stat check as the first after-action (#707) in
    `retryAfterAction`. Found in review of #710. Filed as #718.

190. ~~**GCS metadata edits read as replacements.**~~ (#718) The stamp check before a
    cloud-storage after-action compares `Updated`, which GCS changes on a
    metadata-only edit (labels, content type) while the generation stays.
    Such an object is left (event mode) or published once more (poll mode).
    On GCS compare generation and size and ignore `Updated`. Found in review
    of #710. Filed as #718.

191. ~~**Salesforce Bulk API jobs are never checked.**~~ (#760) `bulkWrite` creates,
    fills and closes the job and acks; it does not poll the job state or
    read `failedResults`, so a record the job refuses while Salesforce
    processes it reaches no queue and no log. A close whose answer is lost
    also makes the retry submit a second job. Poll the job (bounded, with
    the SDK's in-progress heartbeat) and treat failed rows like the REST
    path's refused records, or abort the open job on a failed upload at
    least. Found in #735. Filed as #760.

192. **Three copies of the redelivery skip set.** `writtenSet` lives in
    `src/cmd/remote-agent`, `src/cmd/db-producer` (#705) and
    `src/cmd/salesforce-producer` (#735), and the HTTP destination (#730)
    has one in `sent.go`. Move it into a small SDK-side package that connectors
    may import (`make lint-connector` allows it), keyed by a comparable
    type parameter, together with #727, which makes it survive a restart.
    Found in #730 and #735. Filed as #758.

193. ~~**A large streamed HTTP upload is cut off after 30 s.**~~ (#774) `DeliverStream`
    uses the same client, whose 30 s timeout covers the whole request, so an
    upload that takes longer ends in the DLQ. Give the streamed path a
    timeout that scales with the size or bounds idle time instead. Found in
    #773. Filed as #774.

194. **The edge CA bundle for inbound webhook mTLS is kept by hand.** The
    Secret `webhook-client-ca` must hold every tenant's webhook client CA
    (#454), so a tenant who adds or rotates one waits for an operator.
    Build it from the connections instead: the management API (or a small
    job) collects each running webhook connection's resolved `client_ca`
    and writes the Secret. Needs RBAC to write one Secret in
    `vrsky-platform`: PR plus `agent:needs-human`. Found in #454. Filed as #798.

195. **Two tenants with the same client CA can reach each other's mTLS
    webhooks.** The worker checks a caller's certificate against the
    connection's CA only, so a CA that two tenants share (a public CA, a
    parent company's) opens both. Add an optional per-connection pin
    (subject, SAN or SHA-256 fingerprint) to the `tls` block and check it
    after the chain. Applies to the direct-TLS mode too. Found in #454. Filed as #797.

196. **The builder doesn't know about inbound mTLS.** A Webhook (HTTP)
    source has no client CA field (`tls.client_ca_secret_id` is API only),
    and its panel shows `https://vrsky.valueretail.no/webhook/<id>` even for
    a connection that requires a client certificate, where that URL always
    answers 401. Add the field and show `https://mtls.vrsky.valueretail.no/webhook/<id>`
    for such a connection (`ui/src/config/env.ts`, the source panel in
    `PropertyEditor.tsx`). Found in #454. Filed as #798.

197. **The webhook consumer reads its edge certificate once.** cert-manager
    renews `webhook-edge-server` 90 days before it ends, but the consumer
    loads the files at start (#454), so a pod that runs past the old
    certificate's end breaks the hop from the ingress (mTLS webhooks get
    502). Parking restarts pods daily, which hides it. Reload on change
    (`tls.Config.GetCertificate` reading the mounted files when they change),
    or alert on the served certificate's expiry. Found in review of #454.
    Filed as #799.

198. **The SDK's 5 s Stop budget is shorter than a worst-case checkpoint
    save.** `pkg/sdk/lifecycle.go` gives a connector's `Stop` 5 s, but a
    Business Central poller's save can need two attempts (the first fails on
    the cancelled context, the second gets `defaultSaveTimeout`, 5 s), so
    `Stop` can return its deadline error with a save still running. Align
    the lifecycle budget with about twice the save timeout, or make it
    configurable per connector. Found in review of #795. Filed as #808.

199. ~~**A message whose last attempt fails to reach the DLQ is lost.**~~ (#811) When
    the DLQ publish fails on the fifth delivery, or the handler panics on
    it, `Subscriber.dispatch` NAKs and logs `will NAK and retry`. But
    nats-server makes no delivery past `MaxDeliver` (`getNextMsg` drops a
    redelivery with `dc > maxdc` from pending, with only an advisory), so
    the message is neither retried nor dead-lettered. Read in the 2.15.1
    source, not measured. Retry the DLQ publish in place, or ack only after
    it succeeded and otherwise leave the message to its ack wait with a
    `MaxDeliver` one higher than the attempts the subscriber counts. Found
    in #794. Filed as #811.

200. **Some Postgres tests fail instead of skipping without a database.**
    `cmd/db-consumer/password_pg_test.go` and `cmd/db-producer/deliver_pg_test.go`
    say they are skipped without `VRSKY_TEST_POSTGRES_URL`, but they open
    `os.Getenv(testdb.EnvVar)` directly and fail on `dial tcp [::1]:5432`
    when it is unset, so `go test ./...` on a laptop goes red. Skip through
    the `testdb` helper like the other database tests. Found in #794. Filed as #785.

201. ~~**A way to dead-letter on the first attempt.**~~ (#825) Since #734 a node with a
    setting missing, a template that cannot be rendered or a `401`/`403` is
    retried and then dead-lettered, so it is kept for a replay. Its five
    attempts fail the same way, about 2.5 minutes of retries (and slots) for
    nothing. An `sdk.DeadLetter(err)` kind that the runner hands to
    `pkg/messaging`'s subscriber to publish to the DLQ at once and ack would
    cut that out. Needs `pkg/sdk` and `pkg/messaging` (kept out of #734
    while #810 reworked them). Found in #734. Filed as #825.

202. ~~**Count dropped messages.**~~ (#825) A message acked with `sdk.Permanent`
    (a payload that is not JSON, a `4xx` the target gives about the record)
    leaves only a Warn log line; `vrsky_dlq_messages_total` does not see it.
    A `vrsky_messages_dropped_total{worker,connection_id}` counter next to the
    `IsPermanent` branch in `pkg/sdk/lifecycle.go` would let an alert see
    drops. The HTTP destination's `4xx` (a per-node nil, for its skip set)
    would need to report its drop too. Found in #734. Filed as #825.

203. **Evict the config cache on a connection command everywhere.** Only
    the cloud-storage destination drops a connection's cached config on the
    start/stop command (#141). The HTTP, Kafka, RabbitMQ, SFTP and Salesforce
    destinations keep it 5 minutes, so a DLQ retry right after fixing a node
    can meet the old config and land in the DLQ again (the docs now say to
    wait). Found in #734. Filed as #826.

204. ~~**`401`/`403` and incomplete nodes in the other six destinations.**~~ (#827)
    Ludvik's rule for #734 (a `401`/`403` is retried and kept in the DLQ) is
    in the HTTP, Kafka, RabbitMQ, SFTP, cloud-storage and Salesforce
    destinations. Sitoo, Front Systems, Visma, Brightpearl, Business Central
    and SAP still mark a `401`/`403` and an incomplete node `sdk.Permanent`.
    Apply the same split there and update the table in
    `docs/operator/troubleshooting.md`. Found in #734. Filed as #827.

205. **Start-time checks for the destination fields.** `nodeConfigRules`
    requires only the `kafka`, `rabbitmq`, `sftp` and `cloud_storage` blocks,
    not `brokers`/`topic`, `url` and an exchange or queue, `host`/
    `username`/`remote_dir` and a credential, or `bucket`. A connection with
    one missing starts and then sends every message to the DLQ (#734).
    Refusing it at start would catch it before any message. While there:
    a node of the destination's own type whose config does not parse into
    the typed struct (`"port":"22"`, `"brokers":"a,b"`) is still skipped as
    "not ours" and its messages acked, in the HTTP, Kafka, RabbitMQ, SFTP
    and cloud-storage destinations; keep it as a failing node instead. And
    `src/pkg/managementapi/nodeconfig.go` (comment at the top) and
    `nodeconfig_test.go` still quote the HTTP destination's old
    `|| nodeConfig.HTTP.URL == ""` skip. Found in #734. Filed as #828.

206. ~~**Messages dropped at `MaxDeliver` never reach the DLQ on their own.**~~ (#832: `MaxDeliver` 6, the sixth delivery only dead-letters)
    Since #811 a failed DLQ copy on the fifth delivery is retried three
    times and then logged with its stream sequence and counted
    (`vrsky_dlq_publish_failed_total`), but recovering it is by hand
    (`docs/operator/troubleshooting.md`). A worker killed during its fifth
    attempt loses the message the same way, with only the server's
    `MAX_DELIVERIES` advisory. A listener on
    `$JS.EVENT.ADVISORY.CONSUMER.MAX_DELIVERIES.VRSKY_DATA.*` that copies the
    message from `VRSKY_DATA` by sequence to the DLQ (when no copy with that
    `Msg-Id` exists) would cover both; the other option is `MaxDeliver` one
    above the attempts the subscriber counts
    (`plans/issue-811-last-delivery-dlq.md`). New advisory consumer or
    consumer config: needs a human decision. Found in #811. Filed as #832.

207. ~~**No alert on `vrsky_dlq_publish_failed_total`.**~~ (#833, `DLQCopyFailed`)
    The counter from #811 marks a message that is in neither its durable
    nor the DLQ. Found in #811.

208. **A collecting step for sources that emit one message per page.** The
    Bifrost catalogue producer imports one message at a time (#815), so a
    `full` import needs the whole list in one message. A paged source (Business
    Central, Retailhero) has none. An aggregator node that holds the pages of
    one run and emits a single message when the run ends would feed it; it
    needs a run boundary the envelope does not carry today. Found in #815.
    Filed as #841.

209. **`DeliverStream` for the Bifrost catalogue producer.** It reads the whole
    message into memory (the claim-check cap is 128 MiB). A 200,000-article
    list is about 60 MB; streaming the array item by item would hold only one
    batch. Found in #815. Filed as #842.

210. **The connection test cannot reach most workers in AKS.**
    `buildTestTarget` (`src/pkg/managementapi/connection_test_endpoint.go`)
    defaults to compose names such as `http://rabbitmq-consumer:9230`, and
    no `TEST_URL_*` variable is set in the manifests, while the AKS services
    are `vrsky-<name>` in vrsky-platform. Build the defaults from
    `workerAddrTemplate()` the way schema discovery does (the NATS case
    already does). Check with the Test button on a deployed Kafka or SFTP
    node first. Found in #814. Filed as #753.

211. **Durable dedup for the NATS source.** `nats-consumer` relies on
    VRSKY_DATA's five-minute duplicate window. A crash between VRSky's
    publish ack and the source ack, followed by more than five minutes of
    downtime, publishes the message again. A per-connection store of seen
    `Nats-Msg-Id`s (like `pkg/idempotency` for webhooks) would close it.
    Found in #814. Filed as #845.

212. **Schema preview for the NATS source.** The builder's "Discover fields"
    has no `nats` entry; it needs a `/sample-data/` endpoint that peeks the
    last message on the filter without acking (an ordered consumer) and a
    row in `schemaSources` and `schemaDiscovery.ts`. Until then the preview
    works once data has flowed (last_payload). Found in #814. Filed as #846.

213. **The Kafka brokers box eats the comma.** `KafkaConfigEditor`
    (`ui/src/components/Pipeline/PropertyEditor.tsx`) rebuilds the text from
    the parsed list on every keystroke, so typing `a,` leaves `a` and a second
    broker can only be pasted. Keep the typed text in local state, as the
    NATS editor does. Found in #814. Filed as #847.

214. **Worker test and sample endpoints take any tenant.** The aux ports of
    the NATS, SFTP, cloud-storage and similar workers resolve stored secrets
    for the `tenant_id` in the body, and anything in the cluster can reach
    them (the Services are ClusterIP without a NetworkPolicy). The management
    API sets the tenant from the session, but a pod can call the worker
    directly. A shared token like `FILE_PRODUCER_AUTH_TOKEN`, or a
    NetworkPolicy that admits only the management API. Found in #814.
    Filed as #753.

215. **The HTTP producer cannot send a stored bearer token.** It sets
    `Authorization` only from an OAuth grant; a header typed into
    `http.headers` is stored in plain text, and Retailhero's intake takes a
    tenant-workload bearer credential (ValueRetail/Retailhero#2675). The
    Bifrost sales template ships without credentials until this exists:
    `http.bearer_secret_id` (minted from a `bearer` field in `SECRET_FIELDS`)
    or a static-token grant. Touches secrets handling, so it needs a human
    review. Found in #817. Filed as #850.

216. **The Bifrost sales template sends no journal position.** Retailhero's
    BIFROST-BASKET-v1 batch needs one per entry and the Basket events carry
    none. The NATS source's `nats_stream_seq` (envelope metadata) is the
    natural value; the converter reads only the payload. Either a mapping
    that can read envelope metadata, or Retailhero's intake assigns it.
    Wait for ValueRetail/Retailhero#2678 and Bifrost#248, then settle it.
    Found in #817. Filed as #851.

217. **Template for returns.** Retailhero's profile maps `return.completed`
    as a refund; Bifrost publishes no such event yet (the till queues it,
    `plans/returns-to-bc.md` in Bifrost). Add the event type to the
    template's filter when Bifrost#248 publishes it. Found in #817. Filed as #852.

218. **Agree the Retailhero message for the Bifrost template.** The template
    (#816) reads one profile import batch per message (`rows[].importItem`).
    How Retailhero wraps the profile output in an `rh.evt.v1` event and on
    which subject is open (Retailhero#2680). Settle it there, then correct the
    converter paths and the filter help if they differ. Found in #816. Filed as #855.

219. **Full-list variant of the Retailhero template.** The first load and
    clean-ups of a store need `mode: full` with the whole list in one message
    (#841) and a named person for `allow_shrink`. Add the variant once #841
    lands. Found in #816. Filed as #856.

220. **A multi-line secret field in the onboarding wizard.** The wizard's secret
    field is one line, so a NATS `.creds` file can't be pasted there. The
    Retailhero template asks for user and password instead; a textarea field
    kind would let templates use creds. Found in #816. Filed as #857.

221. **HTTP producer config cache by tenant.** The http producer caches a
    connection's resolved config (stored bearer and OAuth tokens included) by
    connection ID only, and reads `connections` by id without `tenant_id`.
    Secrets are resolved for the envelope's tenant, but a cached config is
    served to any envelope naming that connection. Key the cache by tenant
    and connection, and add `AND tenant_id = $2`. Found in the review of #850.

222. **Typed credentials in the canvas's localStorage.** The pipeline
    builder saves the canvas, node configs included, to localStorage, so a
    secret typed into a SecretInput but not deployed yet sits there in plain
    text. Keep secret fields out of the saved canvas. Found in the review of
    #850.

223. **The HTTP producer's inline-token check depends on key order.**
    `hasInlineToken` and `validateHTTPProducerBearer` (#862) decode into a
    struct, which keeps the last of two keys that differ only in case. The
    check reads the stored JSONB (keys ordered by length, then bytes), the
    producer reads the token after the secret resolver re-encodes the block
    with Go's byte order. `ToKen` with a Kelvin-sign K (7 bytes) sorts after
    `token` in one and before it in the other, so
    `{"ToKen":"","token":"…"}` could pass
    the check and still send the inline token. Reasoned from the code, not
    reproduced against Postgres. Fix as the NATS source does (#859): refuse
    a non-empty value under every spelling. Found in the review of #859.

224. **Ordered delivery for sequenced Bifrost imports.** Bifrost refuses a
    lower `sequence` with 409 and the catalogue producer drops it, so a batch
    that reaches it after the next one is lost. The Retailhero template's
    source forwards one batch at a time (#855), but VRSky can still reorder:
    a converter or producer retry waits out its backoff while the next batch
    goes on, the converter's two pods can convert n and n + 1 at once, and a
    rolling deploy runs two source or producer pods side by side.
    Options: hold the line per connection in the converter and producer while
    a message of that connection waits for a retry, or, since Retailhero's
    `fact.sequence` grows by exactly one per store, have the producer retry a
    batch whose number is not the last committed plus one. Delivery
    semantics: Opus review. Found in #855.

225. **One Retailhero tenant, several stores, one durable.** Retailhero's
    `fact.sequence` counts per tenant and store, and its partner durable
    `vrsky_bifrost-catalogue-batch_<tenant>` carries every store of the
    tenant, while the template sends to one Bifrost catalogue. A second
    store's batches would land in the first store's catalogue. Needs either a
    durable per store from Retailhero or routing on `fact.storeId` to a
    Bifrost node per store. Found in #855.

226. **Bind a stored secret to the connections that may use it.** After
    #853 a secret can only land in a credential setting, but any editor can
    still point one at a host they control (a header on an HTTP
    destination, a database or SFTP host) and receive any of the
    workspace's secrets there: secrets belong to the workspace, not to a
    connection. Header values still accept inline placeholders, so a secret
    can also be sent to any public echo service, not only a host the editor
    controls. Record which node a secret was minted for and refuse others,
    or make reuse an admin action. Secrets handling: human review. Found in
    #853. Filed as #869.

227. **The DB connectors' password tests fail without a test database.**
    `TestDBConsumer_PasswordWithSpaceAndQuote` and its siblings in
    `cmd/db-consumer` and `cmd/db-producer` say they are skipped without
    `VRSKY_TEST_POSTGRES_URL`, but open the admin connection first and fail
    on `localhost:5432`. Call `testdb` (or skip on an empty variable) before
    dialling. Found in #853. Filed as #870.

228. **`CONNECTOR_KEYS` puts the HTTP destination's `tls` inside the `http`
    block.** `ui/src/types/nodeConfig.ts` lists `tls` among the keys of
    `producer/http`, but http-producer reads `tls` beside the block, at the
    root of the node config (`docs/SECURITY.md`, mTLS). A template that
    followed the table would set mTLS where nothing reads it. Found in #853.
    Filed as #871.

229. **The remote agent gateway does not retry a failed start.** #725 put
    the start retry next to `StartGuard`, but `cmd/remote-agent` starts
    through its own lanes (`lanes.go`) and is not on the guard, so a
    database blip at its start still leaves the connection `running` with
    nothing behind it until someone stops and starts it. It does get the
    `RestoreRunning` list retry, which blocks `restoreRunning` while the
    database is down, and so the membership loop that starts after it;
    start that loop first. Either move its lanes onto `StartRetrying` or
    give them the same loop. Found in #725. Filed as #874.

230. **Consumers read the connection at start without the start's
    context.** Several `getConfig`/`getConnection` lookups in the
    command-driven consumers (brightpearl, business-central, visma,
    sap-s4hana, sitoo, cloud-storage, db) use `context.Background()` or no
    context, so a stop or shutdown does not cut a slow lookup short, and
    `RetryOptions`' row check is the only read that honours the retry's
    context. Pass the `ctx` `tryStart` gets. Found in #725. Filed as #875.

231. **The pipeline workers do not check an envelope's tenant against the
    connection.** data-filter, data-converter and http-producer read the
    connection by `integration_id` alone (`WHERE id = $1`); only the
    secrets are resolved under the envelope's `tenant_id`. With a `direct`
    source an outside system publishes into `VRSKY_DATA`, so what keeps a
    message out of another workspace's pipeline is the publisher's NATS
    permission on `vrsky.data.<tenant>.>`, not VRSky. Drop (and count) an
    envelope whose tenant does not own the connection, and whose subject
    tenant differs from its `tenant_id`. Tenant isolation, so a human
    reviews it. Found while adding the `direct` source.

232. **Stopping a connection with a `direct` source does not stop it.** The
    workers process every message on the connection's subject whatever its
    status; for other sources stop works because VRSky's own consumer stops.
    With an outside publisher nothing stops. Either the workers skip (and
    ack, or hold) messages of a connection that is not running, read from
    the same cached row they already load, or the stop is refused with a
    message saying to stop the publisher. Changes pipeline delivery
    semantics. Found while adding the `direct` source.

233. **NetworkPolicy for the workers' aux ports.** Since #753 the editor
    endpoints check `WORKER_AUX_TOKEN`; a Cilium NetworkPolicy that lets
    only the management API (and, for webhook-consumer's `/webhook`, the
    ingress controller) reach ports 9100-9900 on the connector pods would be
    a second layer, and would cover the SSE `/events/` streams too. A
    manifest change, so a human reviews and applies it. Found in #753.
    Filed as #884.

234. **`/events/` and data-converter's `/preview/` without the token.** The
    SSE streams (file-consumer, db-consumer, db-producer, http-producer,
    data-converter, data-filter, remote-agent) and the converter preview
    answer any pod in the cluster. The API is their only caller (it proxies
    both); `worker_events_proxy.go` and `ConverterPreview` could send
    `WORKER_AUX_TOKEN` and the workers check it like the editor endpoints.
    Found in #753. Filed as #885.

235. **No private-address rule for Postgres, SFTP, Kafka and RabbitMQ
    hosts.** `pkg/safeurl` covers the HTTP connectors; the database, SFTP,
    Kafka and RabbitMQ connectors dial any host a node names, at test time
    and when running, including in-cluster services such as the platform's
    own Postgres. A dial-time check like `safeurl`'s (with an operator
    opt-out for customers whose systems sit on a private network that the
    cluster reaches) would close it. Changes what a saved pipeline may do,
    so a human decides. Salesforce's `instance_url`, which had no rule
    either, is covered by #753's PR (a Salesforce domain, https). Found in
    #753. Filed as #886.

236. ~~**The database editor endpoints ignore `password_secret_id`.**~~ (#887,
    done)
    db-consumer's and db-producer's test-connection, sample-data and schema
    handlers read `password` only, so a saved node whose password became a
    stored secret probably fails Test Connection and the sample. Resolve it
    for the body's tenant (the API sets it from the session) the way the
    other connectors' sample handlers do. Not checked against a running
    stack. Found in #753. Filed as #887.

237. ~~**Put `WORKER_AUX_TOKEN` in the manifests.**~~ (done in #890) An
    `ensure_worker_aux_secret` in `deploy-connectors-azure.sh` that creates
    `worker-aux-token` once with `openssl rand -hex 32` (as
    `ensure_file_api_secret` does for `worker-file-api`), and a
    `secretKeyRef` to it on management-api and the 16 connectors listed in
    `docs/operator/install.md`. Without it the token lives only in the
    cluster and a rebuild from git comes up with editor calls refused. A
    manifest change, so a PR with `agent:needs-human`; it should land with
    or before #753's PR. Found in the #753 review. Filed as #889.

238. **webhook-consumer's `/tunnel/` routes are open on every pod.**
    `/tunnel/start`, `/stop`, `/status` and `/register` are plain routes
    with CORS `*`, and the production image ships cloudflared: any pod in
    the cluster can publish the consumer's aux port on a trycloudflare URL,
    and `/tunnel/register` POSTs to any `registration_url`. The builder only
    uses them when `appConfig.isDev`. Register them only behind a dev flag
    the manifests never set, or behind `RegisterInternalHTTPHandler`.
    Found in the #753 review. Filed as #888.

239. **A rebuild stalls on `worker-file-api`.** (Numbered after #883's
    233–238.) management-api's manifest needs `worker-file-api` (not
    optional), but only `deploy-connectors-azure.sh` creates it, and
    `deploy-azure.sh` applies management-api and waits for it to be ready
    first. On an empty cluster that wait times out and the rebuild stops.
    Create it before step 4 the way #889 does for `worker-aux-token`. A
    deploy script change, so `agent:needs-human`. Found in #889. Filed as
    #891.

240. **`ensure_file_api_secret` can create empty file tokens.** It runs
    `--from-literal=producer_token="$(openssl rand -hex 32)"`; a failed
    substitution does not stop `set -e`, so without openssl the Secret is
    created with empty tokens, which the file workers read as "allow all",
    and the "create once" rule keeps them. Check the value first, as
    `ensure_worker_aux_secret` does (#889). Whether the `az aks command
    invoke` runtime has openssl is not verified. Secrets handling, so
    `agent:needs-human`. Found in #889. Filed as #892. The script
    half is done in #890: both file tokens now come from `gen_hex_token`
    (no openssl needed) and are checked before the create; the workers
    failing closed on an empty token and the human check stay in #892.

241. **The Salesforce destination does not check `instance_url` itself.**
    Since #753 the API refuses a non-Salesforce `instance_url` at start for
    both Salesforce connectors, and salesforce-consumer checks it again
    before every call. salesforce-producer does not: a node saved before
    the rule, or a start that bypasses the API, still sends the bearer
    token wherever `instance_url` points, and its errors quote Salesforce's
    answer. Add `connectorurl.Salesforce` in its `request`, and decide how a
    refused URL is classed for delivery (dead-letter, not retry). Delivery
    semantics, so its own PR. Found in #753. Filed as #894.

242. **SSO calls a workspace owner's issuer with no limits.** Sign-up is
    open and `validateOIDCUpsert` only asks for an `https://` issuer, so
    anyone can point their workspace's SSO at a server they run. go-oidc
    reads a failed discovery body with `io.ReadAll` (no cap) and the
    oauth2 token exchange reads up to 1 MiB, in the management API's
    memory, and the issuer can be any address the API can reach (SSRF).
    Pass an `http.Client` with a timeout, a body limit and a check that
    refuses private and link-local addresses through `oidc.ClientContext`
    to discovery, the JWKS fetch and the exchange. Auth, so
    `agent:needs-human`. The audit rows themselves are capped since #770.
    Found in the #770 review.

243. **Let a signed-in user link SSO to their account.** Since
    `plans/oidc-link-by-subject.md` the OIDC callback links accounts by
    (issuer, subject) only and refuses an email that already has an
    account, so a password user cannot start using their workspace's SSO.
    Add an explicit link step started from a signed-in session (the user
    proves both identities), then point the `AccountExists` message at it.
    Authentication, so `agent:needs-human`.

244. **Tighten OIDC auto-provisioning.** Follow-up to the same change.
    Options: verify a workspace's `allowed_domains` before they count for
    provisioning, or provision only an email that has a pending invite to
    the IdP's workspace. Authentication, so `agent:needs-human`.

245. **OIDC auto-provisioning ignores `default_role`.** A user created
    through a workspace's SSO gets no membership in that workspace;
    `oidc_config.default_role` is stored and never read. Decide whether
    first SSO sign-in should join the IdP's own workspace with that role
    (only that workspace), or drop the field. Depends on 244.
    Authentication, so `agent:needs-human`.

246. **Accept Entra's verified-email signal for SSO provisioning.** New
    SSO users need `email_verified: true` in the ID token (since
    `plans/oidc-link-by-subject.md`). Microsoft Entra ID may not send that
    claim by default; it has an optional claim for a verified email domain
    (`xms_edov`). Check what a real Entra tenant sends, then decide whether
    `xms_edov` (or similar) counts as verified for provisioning, and
    document the IdP setting in docs/SECURITY.md. Authentication, so
    `agent:needs-human`. Now issue #907.

247. **Read Bifrost's catalogue reports and add the template branch.** #898
    built the `retailhero_catalogue_report` destination (lane, answers,
    DLQ) but nothing feeds it: Bifrost#1238 has not chosen whether VRSky
    polls catalogue-api (`since=<seq>`) or Bifrost pushes each line into
    VRSKY_DATA. Once it has, build the source (a poller keeps one report in
    flight per store and its cursor in the lane), add a branch to the
    Retailhero → Bifrost template with the wizard asking once for the
    Retailhero URL, credential and store id, and run the rehearsal on till
    T07 in D1-store-5. Found in #898.
    Binding: the reader publishes a store's next report only after the
    lane has moved past the previous one, or once `gapWait` has passed
    since that report first failed; one in flight per lane. (Waiting only
    for the lane would stall it for good when the previous report is
    dead-lettered: the lane never moves and no successor arrives to pass
    the gap.)
    Without that, reports queued behind a failing one exceed the
    subscriber's delayed-NAK slots and are dead-lettered at once (#904
    review). Now issue #905.

248. **Refuse a shared source for catalogue and report nodes.** A
    `bifrost_catalogue` node and a `retailhero_catalogue_report` node fed
    by the same predecessor get the same messages; the worker treats them
    as catalogue deliveries, so report lines go to Bifrost as items (and
    are refused there) instead of to Retailhero. Refuse that topology when
    the connection starts. Found in the #898 review. Now issue #906.

249. ~~**Account deletion skips the owner guard and has no transaction.**~~
    `DeleteUser` (`DELETE /api/v1/auth/me`) runs six statements outside a
    transaction and ignores the errors of four of them. It deletes the
    user's `user_tenant_roles` rows without the last-owner check, so a user
    who is the only `owner` of a workspace they did not create (their id is
    not `tenants.owner_id`) leaves it with no owner, and a failure partway
    leaves a half-deleted account. Do it in one transaction, take
    `lockTenantRoles` (#776) for each membership, refuse with 409 where the
    user is the last owner. Found in #776. Now issue #912 (done in the PR
    that closes it).

250. **OIDC first sign-in creates the user and links it in two
    statements.** `findOrProvisionOIDCUser` calls `CreateUser` and then
    `LinkUserOIDC`. A failure between them leaves a password-less account
    with no SSO link, which the next SSO sign-in refuses as "account
    exists" and nobody can sign in to. Two first sign-ins at once are kept
    apart by the unique indexes, but the loser gets a 500. Insert the user
    with its `oidc_provider`/`oidc_subject` in one statement and treat a
    unique violation on the identity as "found". Found in #776. Now issue
    #913.

251. **The agent gateway updates revoked agents.** `handleAnnounce` and
    `touch` in `src/cmd/remote-agent` update `agents` by id and tenant with
    no `revoked_at IS NULL`, so a request authenticated just before a
    revoke still writes `last_seen_at` and the directories, and the UI shows
    a revoked agent as recently seen. Add the condition. Found in #776. Now
    issue #914.

252. **A connector token refresh can write tokens into a revoked grant.**
    `UpdateTokens` (`repo_oauth.go`) reads the grant, then rewrites its
    secrets and clears `refresh_failed_at` without `revoked_at IS NULL`, so
    a refresh racing a revoke stores fresh tokens on the revoked grant.
    Readers check `IsRevoked`, so nothing uses them, but they should not be
    stored: make the grant update conditional and skip the secret writes
    when it matches nothing. Found in #776. Now issue #915.

253. **Account deletion fails for anyone whose workspace has a
    provisioning job.** `provisioning_jobs.tenant_id` and both tenant
    columns of `tenant_data_access_log` reference `tenants` without
    `ON DELETE CASCADE`, so deleting a created workspace that has such rows
    fails. Before #912 that left a half-deleted account; now the whole
    deletion rolls back with a 500. Add the cascades in a migration
    (`agent:needs-human`: changes what a delete removes). Found in #912. Now issue #917.

254. **The UI swallows a failed account deletion.** `Header.tsx` catches
    any error from `deleteAccount()` and does nothing, so the new 409
    `LastOwner` (and any 500) leaves the user with no message. Show the
    API's message. Found in #912. Now issue #918.

255. **The `account_deleted` success row never reaches the security log.**
    `DeleteAccount` writes it after the user row is gone, with the deleted
    user's id, and `auth_audit_log.user_id` references `users`, so the
    insert fails and only a warning is logged. Write it with no user id
    (keeping the email), or inside the deletion transaction before the
    user delete so `ON DELETE SET NULL` keeps it. Found in the #912 review. Now issue #919.

256. **Email verification and account deletion lock in opposite order.**
    `UseEmailVerificationToken` locks the token row and then updates the
    user; `DeleteUser` locks the user and then deletes the user's
    verification tokens. If both run for one user at once, Postgres aborts
    one with a deadlock and it answers 500. Lock the user row first in the
    verification, as the password reset does since #786. Found in the #786
    review. Now issue #923.

257. **A consumer per connection (or tenant) for the shared producer
    durables.** #778 lets a worker run different connections side by side,
    but the server still hands out one durable's messages in stream order
    under one `MaxAckPending` (32). A connection with a backlog behind a
    slow delivery can still hold every slot, and the others wait. Separate
    consumers per connection, with their own filter subject, would give
    each its own ack-pending count and redelivery queue, and would make the
    #794 caps and #813 unnecessary. This needs new consumers and subjects,
    a feed of which connections exist, and cleanup of deleted ones
    (`agent:needs-human`, consumer configuration). See option B in
    `plans/issue-778-concurrent-dispatch.md`. Found in #778. Now issue #926.

258. **`pkg/oauthtoken` can put an older token back over a fresher one.**
    The cache is keyed by grant only. Since #778, two connections on one
    grant can fetch at the same time, and a normal fetch that ends after a
    concurrent `ForceToken` overwrites the newer token. That costs one more
    401 and a forced refresh, and loses no data. Keep the newer of the two
    (compare expiry) when storing. Found in #778. Now issue #927.

259. **db-producer `create_insert` races itself on a new table.**
    `ensureTable` checks and then creates, so two connections writing to the
    same new table at once (possible since #778) both issue `CREATE TABLE`,
    and one fails with a retriable "already exists". Use
    `CREATE TABLE IF NOT EXISTS`, or treat that error as success. Found
    in #778. Now issue #928.

260. **The data-converter, data-filter and remote-agent error events still
    show raw error text.** Their live-event streams reach the builder
    through `ProxyWorkerEvents`, and events such as "Payload offload
    failed: …", "Failed to re-publish: …" and the remote agent's "failed"
    events carry `err.Error()`. A payload-store or NATS error can name this
    platform's own object-store URL and service addresses. Route them
    through `safeurl.TenantText` (with `safeurl.Detail` in the log), as
    #819 did for the HTTP and DB producers. Found in #819. Now issue #931.

261. **The API consumer puts the full endpoint URL in `envelope.Source`.**
    `publishToNATS` stores the request URL, query included, and a key in
    the query (the `params` field) travels with every message: into the
    DLQ copy, the sample-data preview and any destination that forwards
    the envelope. Store `safeurl.LogURL(url)` (scheme, host and path)
    instead, or the endpoint path alone. Found in #819. Now issue #932.

262. **A poller's own `error` carries no reason.** The sftp one-shot that
    could not read its done set, and the cloud-storage `finishConn`, write
    status `error` through `updateConnectionStatus`, which sets no
    `last_error` (and the connection page shows an error with no text).
    Give them a reason through `sdk.MarkStartRefused`-style write, ordered
    by the same status lane. Found in #822. Now issue #936.

263. **A refused start can overwrite a stop made a moment earlier.** The
    API writes `stopped` itself when the user stops a connection. A
    consumer refusing the start whose `error` write reaches the database
    just after that, before the consumer has seen the stop command,
    replaces the user's `stopped` with `error` (`sdk.StartClaim.Refuse`
    only yields to a stop the consumer already took). cloud-storage behaved
    this way before #822, which gave the other consumers the same write.
    One option: make the write skip a row stopped since the start began,
    the way the API's `MarkConnectionRunning` skips a newer error. Found
    in the review of #822. Now issue #937.

264. **Count the HTTP destination's per-node drops.** A `4xx` other than
    `401`/`403`/`429` is a per-node nil in `sendHTTPRequest` (so the fan-out
    skip set marks the node done), not `sdk.Permanent`, so
    `vrsky_messages_dropped_total` from #825 does not see it. The SDK would
    need a way for a connector to report a drop it acks itself, with a
    bounded reason. Found in #825. Now issue #940.

265. **No alert on `vrsky_messages_dropped_total`.** #825 added the counter
    and documented it; nothing in `infrastructure/prometheus-rules.yml`
    watches it. A rate rule per `connector` (warning, platform targets like
    `DLQGrowing`) would make silent drops visible. Found in #825. Now issue #940.

266. **More credential errors that could dead-letter at once.** #825 covered
    the errors #734 listed. These still spend all five attempts though no
    retry gets past them: an SFTP `private_key` or `host_key` that does not
    parse (`src/cmd/sftp-producer/sftp.go`) and an SSH server refusing the
    credential, RabbitMQ `ACCESS_REFUSED`, Kafka SASL authentication
    failure. Each needs care to tell a refused credential from a passing
    outage. Found in the review of #825. Now issue #941.

267. **One throttle rule, not two copies.** #827 put the HTTP destination's
    "is this 401/403 throttling" check (`src/cmd/http-producer/throttle.go`)
    into `pkg/httpthrottle` for the six vendor destinations. The HTTP
    destination still has its own copy; `throttled` could call
    `httpthrottle.Credential`, and `TestThrottled` would keep it honest.
    Found in #827. Now issue #944.

268. ~~**The vendor destinations write to the first node only.**~~ (#945) Sitoo, Front
    Systems, Visma, Brightpearl, Business Central and SAP take the first
    producer node of their type on a connection (`getConfig` returns at the
    first match) and never see a second one, where the HTTP, Kafka and other
    destinations fan out. A pipeline with two Sitoo destinations silently
    writes to one. Either fan out like the others (joining errors, as #825
    did) or refuse a second node at start. Found in #827. Now issue #945.

269. ~~**The builder hides why a start was refused.**~~ (#964) `startDeployed`
    (`ui/src/services/deployPipeline.ts`) reports a refused start with
    `getErrorMessage`, which is the API's top-level `message`. For a
    `NodeConfigError` that is "pipeline is not fully configured"; the actual
    reasons are in `details.errors` and never reach the toast. Every start
    check in `ValidateNodeConfigs` and `checkRemoteAgentNodes` is affected.
    Show the list (or its first entries) in the "saved, not started" toast.
    #945 worked around it for its own rule with a builder-side check. Found
    in #945.

270. **Four Postgres password tests don't skip without a database.**
    `TestDBConsumer_PasswordWithSpaceAndQuote` and
    `TestDBConsumer_HandlersAcceptPasswordWithSpaceAndQuote`
    (`src/cmd/db-consumer/password_pg_test.go`), and
    `TestDeliver_PasswordWithSpaceAndQuoteSignsIn` and
    `TestTestConnection_PasswordWithSpaceAndQuote`
    (`src/cmd/db-producer/deliver_pg_test.go`, through `oddRole`) open
    `os.Getenv(testdb.EnvVar)` directly. With the variable unset, lib/pq
    falls back to localhost:5432, and the tests fail instead of skipping as
    their comments say (locally: "SSL is not enabled on the server" against a
    Docker Postgres). Go through `testdb` or skip on an empty URL. Found in
    #945.

271. ~~**Four vendor destinations write the raw copy as well as the converted
    one.**~~ (#965) Visma, Front Systems, Brightpearl and SAP S/4HANA have no route
    check: `Deliver` (`src/cmd/visma-producer/service.go`,
    `front-systems-producer`, `brightpearl-producer`, `sap-s4hana-producer`)
    never reads `_last_processed_by`. Every node publishes on
    `vrsky.data.<tenant>.pipeline.<connection>` (`messaging.DataSubject`;
    `cmd/data-converter` publishes its result there too), every producer
    durable reads `vrsky.data.>`, and nothing in `pkg/sdk` filters on the
    route. So with a converter or filter in front, the vendor gets the
    source's raw page and then the converted one: a harness test on main
    (981ea6e6) counted two writes per message on each of the four. Sitoo and
    Business Central have the `route` check (#435); give these four the
    same, with a harness test per producer. Found in the review of #945.
    Now issue #965.

272. ~~**Nine destinations still carry their own copy of the route rule.**~~ (#967) The
    HTTP, database and file destinations (`main.go`) and the Kafka,
    RabbitMQ, SFTP, cloud-storage, Salesforce and Bifrost catalogue ones
    (`service.go`) each work out the predecessor from `connections.edges`
    and compare `_last_processed_by` inline. #965 moved the six vendor
    destinations onto `src/pkg/noderoute`; moving these too would leave one
    rule to fix if it ever changes. A refactor with no behaviour change,
    so check first that each producer has a test for the route before moving
    it. Found in #965. Now issue #967.

273. **Decide whether a 401 to a catalogue report goes to the DLQ at once.**
    Retailhero's merged contract ("Reports (#3946)") calls 401
    `authentication-required` permanent, like 403. #968 kept 401 as #904
    built it (retried for the whole window, the lane waits), as the issue
    asked. A 401 for a token being rotated clears on a retry; one for a
    revoked token holds the store's reports for about 2.5 minutes each.
    Switching it is one case in `postReport`
    (`src/cmd/bifrost-catalogue-producer/report.go`) plus the docs table.
    Found in #968.

274. **`reportSourceStub.publish` gives every call the same envelope ids.**
    It numbers ids `report-1`, `report-2`, … from each call's first line, so
    a second `publish` in the same test reuses `report-1` and JetStream's
    duplicate window drops the message without a sound
    (`src/cmd/bifrost-catalogue-producer/report_stub_test.go`). #968's test
    works around it. Number the ids by seq, or take a prefix. Found in #968.

275. ~~**With two sources in a pipeline, every node fed by a source takes both
    sources' copies.**~~ (#973, done: a pipeline has one source. A second one
    is refused at start and in the builder, since production could never start
    such a pipeline. Telling two sources apart in the routing was looked at
    and not built; see `plans/issue-973-two-sources.md`.)

276. **`ensure` drops the error of a stream update without a log line.**
    `EnsureStreams` updates `VRSKY_DATA` or `VRSKY_DLQ` when their config
    drifts and ignores what `UpdateStream` answers
    (`src/pkg/messaging/messaging.go`, `TestEnsure_UpdateErrorIsIgnored`).
    Ignoring it is right, since a worker should still start, but nobody
    learns that the update failed: #832 relies on it to raise the DLQ's
    duplicate window to 10 minutes, and if the server refused, the window
    would stay at 2 minutes in silence. Log the refusal at warn level with
    the drifted fields. Found in #832.

277. **A Production check that skips is green and closes its CI red issue.**
    When the Gate finds the cluster parked or a build in progress, every
    other step is skipped and the run succeeds, so `ci-failure-alert.yml`
    closes an open "CI red on main: Production check" though nothing was
    checked. A core service that stays missing (#948) or a dead monitoring
    stack then gets a new issue after every park instead of one that stays
    open. Options: leave the issue alone on a run whose Gate said no (an
    output the alert can read, or a distinct conclusion), or accept it.
    Touches `.github/workflows/`, so needs a human. Found in #948. Filed as
    #976.

278. ~~**The build-in-progress check may miss a deploy that waits for the
    `production` group.**~~ (#981) `infrastructure/azure/build-in-progress.sh` (used by
    the Production check's Gate and, since #948, after its five-minute wait)
    counts only build-push runs with status `in_progress`. If GitHub reports
    a run whose only job left is a deploy queued on the group as `waiting`
    or `pending`, the check misses it and a dispatched Catch up replaces the
    pending deploy. Check the status on one real run (a merge while Catch up
    runs), then count those statuses too if needed. Found in #948.

279. **`DLQCopyFailed` cannot see a worker killed during the sixth delivery.**
    That case leaves no log line and no count, only NATS's `MAX_DELIVERIES`
    advisory for the stream sequence (#832 chose not to build a listener).
    The alert also resolves 30 minutes after the increase whether or not
    the message was recovered, so nothing shows how many are still
    unrecovered. A gauge or a stream-side check (messages in `VRSKY_DATA`
    with no DLQ copy) would need a design decision. Found in #833.

285. **Reactivating a plan skips some start checks, and nobody is told what
    stayed stopped.** `resumeBillingStoppedPipelines`
    (`src/pkg/managementapi/billing_handler.go`) doesn't run
    `ValidateNodeConfigs`. In production the orchestrator's `StartPipeline`
    runs `ValidateDAG`, so what a save refuses stays stopped (a webhook
    client CA while mTLS is off, #839), but the reason only goes to the API
    log. What only `ValidateNodeConfigs` refuses, such as two vendor
    destinations (#945), comes back as "running". Run the check there too,
    and store the reason on a pipeline that stays stopped. Found in #839.

289. **`RetailheroReportConflict` can fire again for an old 409 after a failed
    scrape.** Its second branch uses a bare `offset 30m`; a failed scrape
    marks the series stale, so 30 minutes later it looks new. `DLQCopyFailed`
    uses `last_over_time(...[5m] offset 30m)` and has a test for it; do the
    same here. Found in the #977 review.

290. **The alert responder has no note for `DLQCopyFailed`.**
    `src/cmd/alert-responder/playbooks.go` runs on platform alerts too, and
    its DLQ retry can't help here: the message is not in the DLQ. Add a note
    that points to the recovery section. Found in the #977 review.

295. **Onboarding swallows a refused start.** `OnboardingWizard.deploy`
    catches a failed `/start` and moves on ("best-effort"), so a template
    that the API refuses to start (`NodeConfigError`) lands the user on the
    canvas with a stopped pipeline and no reason. Show `refusalMessage`
    (`ui/src/utils/refusalReasons.ts`) on the done step or as a toast. Found
    in #964.
296. **Saved nodes have no names to show in a refusal.** On the connection
    list and detail pages a refused start names nodes by id, since a saved
    node carries no label (the canvas label is not sent). Send the label in
    the node config, or look the name up from the type, so those pages can
    use `refusalMessage`'s node names too. Found in #964.

300. **A red or skipping Gate takes the heartbeat and the budget stop with
    it.** Every later step of the Production check needs the Gate's go, so
    while a build is in progress, or after the Gate failed on a build run
    stuck for a day (#981), nobody checks that the monitoring is alive or
    that the month is within budget. The red run opens an issue, so it isn't
    silent any more. Let only the drift steps wait for a build, and run the
    heartbeat and the budget whenever the cluster runs. Touches
    `.github/workflows/`, so needs a human. Found in #981.

301. **A queued deploy is cancelled when another run joins the `production`
    queue.** GitHub keeps one pending job per group and a newcomer replaces
    it, and the deploy job, Catch up, Park and the Production check all use
    the group. Two cases: a scheduled check, Park or Catch up that queues
    while a deploy waits takes its place before its own Gate runs, so
    `build-in-progress.sh` can't prevent it; and with one deploy running and
    a second waiting, a third merge's deploy cancels the second, while the
    third's plan only diffs `HEAD^..HEAD` and leaves out what the second
    changed. No build-push run on main has ended as cancelled so far. GitHub
    now has `queue: max`, which lets up to 100 wait. Touches
    `.github/workflows/`, so needs a human. Found in #981. Filed as #986.

302. **`infrastructure/kubernetes/management-api/README.md` applies the
    manifest without saying where.** Its "Deploy" section runs `kubectl apply
    -f deployment.yaml`, which works on k3d and not on AKS (#979). Say it is
    for k3d, and point to `deploy-core-azure.sh` and
    `docs/operator/billing.md` for production. The guard from #979 reads
    `docs/` only. Found in #979.

305. ~~**The tenant bridge loses copies that went through a converter or filter
    in the shared pipeline.**~~ (#984) `handleSourceMessage`
    (`src/cmd/tenant-consumer/bridge.go`) copies the source envelope's
    metadata as it is, `_last_processed_by` included, so in the receiving
    pipeline a node fed by the tenant source acks such a copy unsent. Found in
    #973. Filed as #984.

306. **Tenant bridge: a re-run request ignores whether the owner stopped the
    pipeline.** `triggerSourcePipeline` (`src/cmd/tenant-consumer/bridge.go`)
    doesn't go through the management API's start path. Read from the code,
    not reproduced. Found in #973. Filed as #985.

311. **A Google Cloud Storage call to an endpoint that does not answer keeps
    retrying until its context ends.** List and Get against a closed port had
    returned nothing after 60 s, so a poll cycle hangs without a log line while
    the network is down. S3 and Azure give up after three or four attempts.
    Bound it with the client's retry options or a context per call. Found in
    #872.

312. **A cloud-storage source that can't open its store or event queue gives
    the tenant no reason.** `runPoller` and `runEventLoop`
    (`src/cmd/cloud-storage-consumer/service.go`) log the error and call
    `finishConn` with status `error`, which leaves `last_error` empty. Write
    `safeurl.TenantText(err)` there, as the refused starts do. Since #872 an
    unusable Azure endpoint ends up here as well. Found in the #988 review.

313. **Two narrow ways an answer can still put text in a storage error.**
    The error code is kept when it is one word (`redact.go`), so an answer
    can choose a word for it, through `<Code>`, `x-ms-error-code` or a JSON
    `code`. And `cleanPlain` keeps a JSON decode error from the last answer of
    a GCS resumable upload (`gcs.go`), which can quote the session URL; the
    session has ended by then. Allow only known codes or letters without
    digits, and clean every error from `w.Close()` strictly. Found in the
    review of #988.

315. **"All shared pipelines" can't be started.** The editor offers it for a
    tenant source, but `nodeconfig.go` requires
    `tenant.source_connection_id`, so a start is refused. The bridge handles
    it (one durable per shared pipeline). Drop the requirement when
    `tenant.connection_id` is set, or take the choice out of the editor. When
    a node goes from all pipelines back to one, its durable resumes at its
    old position, so check for repeated copies then. Found in the
    tenant-agreement work (`plans/tenant-agreement.md`).

316. **Record what a bridge carries in the data access log.** Only data posted
    to `/api/v1/tenant/{id}/data` is written to `tenant_data_access_log`. One
    row per message is too much for a busy bridge, so decide on a summary per
    pipeline and hour. `docs/guide/data-sharing.md` says it isn't recorded.

317. **Apply an agreement's hourly limit to bridges.** `rate_limit_per_hour`
    only counts posted data. Decide whether a bridge over the limit waits or
    stops.

318. **A copy a bridge can't publish ends in the sharing workspace's
    dead-letter queue.** `messaging.Subscribe` dead-letters under the
    message's own subject after five attempts, so the receiving workspace
    doesn't see it. Refused copies already go to the receiver's queue.

320. **Two nodes with the same id pass the save check.** `ValidateDAG`
    (`src/pkg/managementapi/validator.go`) doesn't refuse duplicate node
    ids. The builder can't draw them, only the API can save them, and a
    pipeline whose one source is listed twice is then refused at start with
    a reason that names the same id twice. Refuse duplicates on save. Found
    in the review of #987.

321. **Start a bridge at the agreement, not at the start of the stream.** New
    durables in `cmd/tenant-consumer` start at the oldest copy the stream
    keeps (72 hours), and an old one resumes where it stopped. Skip copies
    older than the agreement's approval, and older than a re-approval. Found
    in the review of #992.

322. **Small hardening in the bridge.** Hash the dead-letter message id
    (`VRSKY_DATA-<seq>-<conn>`) so the receiving workspace doesn't see the
    source's stream sequence; allow claim-check keys under
    `spill/<source>/<carried pipeline>/` only; give the agreement reread a
    context, since a hanging database holds its lock for 5 seconds per
    pipeline. Found in the review of #992.

323. **The tenant source editor lists agreements a bridge can't use.**
    `PropertyEditor.tsx` offers send-only and reverse agreements; such a bridge
    ends with status `error`. List only the requester's `receive` and `both`
    agreements. Found in the review of #992.

324. **Four bridge tests are missing.** No test covers the field filter's depth
    limit, a bridge that stops on its timer with no message after a revoke, the
    replay query against Postgres (the fake database ignores the SQL), or a
    dead-letter entry's metadata. Each survived a mutation in the review of
    #992.

325. **Other editor endpoints don't look up a stored credential either.**
    #887 fixed the database connectors. Still reading only what is typed:
    sftp-consumer's and cloud-storage-consumer's Test Connection (their
    sample data does look it up), and both endpoints of kafka-consumer and
    rabbitmq-consumer and the sample data of api-consumer. A saved node
    with a stored credential therefore fails there, or says none is set.
    The builder also leaves the `_secret_id` out for Kafka, RabbitMQ and
    API in `schemaDiscovery.ts` and `PropertyEditor.tsx`, and
    `buildTestTarget` drops it for `api`. Reproduce per connector, then
    move `withStoredPassword` (copied in both database connectors) into a
    shared package and use it for all of them. Found in #887, from reading
    the code.

326. **Narrow who can call the connectors' internal editor routes.** They are
    guarded by one shared `WORKER_AUX_TOKEN`, held by the management API and
    every editor connector, and no NetworkPolicy covers the aux ports. Add a
    policy that lets only the management API reach them, or give each
    connector its own token. Also: `crypto.ResolveBlockSecrets` decodes the
    re-marshalled block last-key-wins, so a key that `encoding/json` folds to
    `password` (such as `paſſword`) can override the stored value with the
    caller's own. Refuse every spelling, as the NATS consumer does. Found in
    the review of #993.

## Human

5. ~~**Grant the deploy identity Cost Management Reader** on both resource
   groups, then set the repository variable `MONTHLY_BUDGET_NOK=1500`.~~
   (#713, done: both role assignments exist and the variable has been set
   since 2026-10-28; checked 2026-11-03)
6. ~~**First start on the ephemeral OS disk.**~~ (#714, done: the cluster
   has started on it every working day since 2026-10-22 and every deploy's
   smoke check passed)
7. ~~**Rename the three production pipelines** in the builder.~~ (#715,
   done 2026-11-03; the BC → File pipeline also got a new client secret)
8. ~~**Delete the four disk snapshots after 2026-10-29**~~ (#434, done 2026-10-29)
   (`nats-{0,1,2}-before-shrink-20261022`, `minio-before-shrink-20261022`
   in `MC_vrsky-prod_vrsky-prod_norwayeast`).
9. **Sitoo ⇄ Business Central templates.** Need a field mapping tested
   against a real Sitoo sandbox and the BC trial before they return to the
   gallery (`plans/template-fields.md`). While there, check which
   collection holds POS receipts (`transactions` or `orders`) and that
   `incremental: true` sends each one once (#457, agent item 126). Filed as #716,
   parked 2026-11-03: there is no Sitoo system to test against.
10. ~~**Close #266** (the remote agent shipped).~~ (done, #266 is closed)
11. ~~**Postgres TLS step 10: refuse plain connections.**~~ (done
   2026-11-03: `hostssl` set on the volume after `postgres-tls.sh check`
   showed 39 of 39 clients on TLS, and 36 of 36 after the change; moving it
   into the manifests is agent item 156, #729)
12. ~~**Check `$orderby` paging against a live Business Central.**~~ (done
   2026-11-03 for #733: `$orderby=lastModifiedDateTime asc` keeps its order
   across 40 server pages with no duplicates, at about the same cost)
13. **Roll out inbound webhook mTLS at the edge** (#454). DNS record for
   `mtls.vrsky.valueretail.no`, the cert-manager resources, the Ingress,
   the CA bundle Secret, `WEBHOOK_MTLS_ENABLED=true` on the management API
   (off until then, so a webhook client CA is refused, #839), and the curl
   checks, in that order: `docs/operator/webhook-mtls.md`. Parked until a
   tenant needs inbound mTLS (decided 2026-11-10). Also say whether the cluster enforces
   NetworkPolicy (`az aks show --query networkProfile.networkPolicy`),
   which decides whether the optional policy there does anything.
14. ~~**Add `WORKER_AUX_TOKEN` to the running management API, once**~~
    (#753, #890, done: Ludvik ran the one-time `kubectl patch` from
    `docs/operator/install.md` on 2026-12-02, after #890's deploy created
    the `worker-aux-token` Secret.)
15. **Decide what deleting an account does to the workspaces it
    created.** Today `DeleteUser` hard-deletes every tenant whose
    `owner_id` is the user, with all its data and every other member's
    access, even when someone else is also an owner (kept as it was in
    #912). Options: hand the workspace to another owner, refuse like the
    last-owner guard does, or keep deleting with a clearer warning. Once
    decided, an agent can build it. Now issue #920.
