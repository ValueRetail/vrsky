# #819: transport error text no tenant should read

## Goal

#818 (#717) gave the Sitoo, API, Visma, Brightpearl, SAP and BC consumers'
sample-data answers fixed texts for transport errors. Other places still pass
raw error text to tenants:

1. A dead-lettered message's `X-Vrsky-Last-Error` header. Producers return the
   raw `client.Do` error, wrapped in their own words, and the text names the
   request URL with its query (keys), the resolved address of the target and,
   for a DNS failure, the cluster resolver.
2. The test-connection, sample-data and schema-discovery answers of the
   cloud-storage, db, kafka, rabbitmq, sftp and salesforce consumers.
3. From the #818 review: poll-path errors of the six #818 consumers; the
   Salesforce and cloud-storage discovery endpoints;
   `cmd/api-consumer/server.go` returning a raw `NewRequestWithContext` error.

## Acceptance criteria

- One function, `safeurl.TenantText(err)`, makes any error safe to show: it
  keeps the caller's words, replaces each transport error in the chain
  (bare or wrapped with `%w`, at any depth, or in `errors.Join`) with its
  `UserMessage` text, maps a URL parse error to "URL is not valid", and
  scrubs what is left (URL userinfo/query/fragment, IP addresses).
- `pkg/messaging` builds `X-Vrsky-Last-Error` with `TenantText` and logs
  `safeurl.Detail`. An SDK-level test on the embedded NATS server asserts the
  header has no URL query, IP or resolver address, for a real client refusal
  and for injected DNS, address, broker-dial and flattened errors. Undoing the
  central call fails that test (mutation run).
- The HTTP and DB producers' error events (tenant-visible through
  `ProxyWorkerEvents`) and the database consumer's use `TenantText`; the DB
  producer's test connection too.
- The six consumers' editor endpoints answer `TenantText` and log the detail,
  each with a test (injected transport errors for cloud storage and
  Salesforce, real refused dials to a closed port behind `localhost` for db,
  kafka, rabbitmq and sftp, and a bad AMQP URL with a password).
- Poll-path logs of the six #818 consumers use `safeurl.Detail`; the API
  consumer's logged URLs drop the query (`safeurl.LogURL`).
- `pkg/messaging`'s retry log lines and the HTTP producer's own error text
  keep query keys out of the server log (`safeurl.Detail`, `safeurl.LogURL`).
- `docs/SECURITY.md` describes it, and names what is not covered yet.

## Packages touched

`pkg/safeurl` (new `TenantText`, `TenantTextLogged`, `LogURL`),
`pkg/messaging/subscriber.go` (dead-letter header and log only, not the
dispatch logic #925 changed), `cmd/http-producer`, `cmd/db-producer`,
`cmd/{cloud-storage,db,kafka,rabbitmq,sftp,salesforce}-consumer` (server.go),
`cmd/{sitoo,api,visma,brightpearl,sap-s4hana,business-central}-consumer`
(one log line each), `docs/SECURITY.md`, `plans/backlog.md`.

## Decisions made without asking

- Central fix in `pkg/messaging`, not `pkg/sdk`: the subscriber's
  `deadLetter` is the one place every producer's, filter's and converter's
  error becomes the header, so no producer needs its own change for the
  header. Producers that flatten with `%v` (the HTTP producer's timeout
  wrapper) are covered by the scrub backstop.
- Keep the connector's own wording ("visma post invoice: connection
  refused") rather than replacing the whole message with a fixed text: it
  tells the tenant which step failed. When a wrapper rewords its cause so the
  cause's text is not in the message, only the fixed texts are shown.
- Scrub IPv4 and bracketed IPv6 addresses from the whole message, a tenant's
  own literal IP included. Losing a literal the tenant typed costs little;
  bare IPv6 is not matched (too close to times like 10:30:00), and Go prints
  dial addresses bracketed. A host name the tenant configured stays.
- Poll-path errors of the six #818 consumers: checked, they go to the server
  log only (no `last_error`, no connection event, no proxied event stream).
  So the change there is log hygiene: `safeurl.Detail`, and `LogURL` for the
  API consumer's URL attributes, which carried the query key.
- `cmd/api-consumer/server.go`'s `NewRequestWithContext` error already
  answers "request failed" (done in #818/#838); nothing to change.
- The db consumer's editor endpoints are package functions without a logger;
  they log through `slog.Default()`.
- JSON decode errors of the request body ("invalid cloud storage config: …")
  are left as they are: they quote no address or credential.
- Out of scope, filed in the backlog: data-converter, data-filter and
  remote-agent error events (260); the API consumer's `envelope.Source` with
  the query key (261). The missing private-address rule for Postgres, SFTP,
  Kafka and RabbitMQ is backlog 235 already.

## Review round 1 (fresh reviewer, Opus)

Changes requested, all taken: the database consumer's error events and the
DB producer's test connection still returned raw dial errors; the docs
claimed "everywhere"; `*net.AddrError` lost its reason; the IPv6 scrub missed
zones and matched `[a:b]`; a query ending a sentence took its colon with it;
retry log lines and the HTTP producer's error kept query keys in the server
log; the dial tests now accept "connection failed" where `localhost` is
dialled on an `::1` that does not exist; the RabbitMQ bad-URL test asserts
the text. Already-dead-lettered copies keep their raw header (noted in the
docs). The database consumer's events are not in `workerEventSources` today,
so no tenant reads them yet; fixed anyway.

## Risks

- A message containing a dotted quad that is not an address (an
  unusual version string) shows `[address]` in the header. Harmless.
- Operators who grep DLQ headers for raw dial text now find the fixed text;
  the detail is in the worker log line "Message moved to DLQ" (`last_error`).

## Verification

`go build ./...`, `go vet ./...`, `gofmt -l .`, `golangci-lint run`,
`go test -race` on the touched packages and their dependents (Postgres via a
throwaway container for the db-producer test), `make lint-tenant`,
`make lint-connector`. Mutation runs: undo the central call in
`pkg/messaging`; make `TenantText` return `err.Error()`; drop the scrub; undo
the HTTP producer event, the API consumer poll log and the RabbitMQ handler.
Each made the matching tests fail.
