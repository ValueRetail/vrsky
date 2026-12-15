# #872: SAS tokens in Azure storage errors

## Goal

With a SAS connection string, the query of every request URL is the credential.
Errors from the Azure store quoted that URL, and Azure's answer. No error that
leaves `src/pkg/objectstore` may hold it.

## What was exposed (reproduced on 1d03a621)

| Failure | `Error()` held the signature | Where it went |
|---|---|---|
| Transport (refused, DNS, not HTTP), on all ten operations | yes, in the `*url.Error` URL | Server log of the cloud-storage consumer (it logs the raw error) and the output of `vrsky-cli backup`. Not shown to tenants since #930: `TenantText` replaces a `*url.Error`, `Detail` drops its query |
| An answer from the service (403, 404 ...) | the SDK leaves the query out of the URL but prints the whole body. When the body repeats the request, the signature is in it | Everywhere, tenant-visible places included: `X-Vrsky-Last-Error`, test connection, sample data. `TenantText` sees plain text there and only knows full URLs |
| `BlobEndpoint` that is not a URL | yes, twice: the URL and the parse reason (`invalid port ":..."`) | Server log |
| Connection string that does not parse | no, the SDK uses fixed texts; a bad account key gives a byte offset | |

The cloud-storage connectors write no activity events, and they set
`connections.status` without `last_error`. Before #930 the DLQ header and the
editor endpoints had the transport errors raw as well.

## Approach

`cleanErr` in `redact.go`, called on every error the Azure and GCS stores
return:

- The chain is rebuilt. A wrapper with a safe `Error()` would still give the
  original back through `errors.As`.
- `*url.Error`: a copy with scheme, host and path. A parse error gets a fixed
  reason.
- `*azcore.ResponseError`: a copy with method, scheme, host, path, status, error
  code and request id. No body, headers or reason phrase.
- Wrappers and plain texts that held the query: the same words without it, and
  what `errors.Is` matched still matches.
- Anything else is the same value as before.

`checkAzureEndpoint` refuses an endpoint that cannot be a service URL when the
store is opened, without quoting it.

## How callers use these errors

`errors.Is` with `ErrNotFound`, `ErrVersionChanged` and the context errors; no
code outside `pkg/objectstore` looks for an Azure, Google or AWS type. They are
printed with `Error()`, `%v` or `%w`, and as slog attributes (which call
`Error()`); nothing uses `%+v` or `%#v`.

## S3 and GCS

- S3 signs in headers and the store makes no presigned URLs. The SDK prints the
  error code and message of an answer, not the body. No change, one test.
- GCS puts its token in a header, but a resumable upload's session URL holds
  `upload_id`, which is enough to write to that upload, and the SDK quotes that
  URL. Same fix. Bad service-account JSON does not echo the key.

## Acceptance criteria

- For each operation, with a SAS connection string: no signature or SAS
  parameter in any printed form of any error in the chain, after a refused
  connection, an answer that is not HTTP, a timeout, a cancel, and a 403, 404
  and 412 that repeat the request. Host and path are still there.
- `errors.Is`/`errors.As` work for the context errors, `syscall.Errno`,
  `*url.Error`, `net.Error`, `*azcore.ResponseError`, `ErrNotFound` and
  `ErrVersionChanged`.
- A bad connection string is not quoted.
- Undoing any part of the cleaning fails a test.

## Touched

`src/pkg/objectstore`, `docs/SECURITY.md`, `docs/connectors/cloud-storage.md`,
`plans/backlog.md`.
