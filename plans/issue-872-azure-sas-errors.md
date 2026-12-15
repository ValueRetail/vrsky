# #872: SAS tokens in Azure storage errors

## Goal

With a SAS connection string, the query of every request URL is the credential.
Errors from the Azure store quoted that URL, and Azure's answer. No error that
leaves `src/pkg/objectstore` may hold it, nor one from event mode's queue client
(`src/cmd/cloud-storage-consumer/events_azure.go`), which takes the same
connection string.

## What was exposed (reproduced on 1d03a621)

| Failure | `Error()` held the signature | Where it went |
|---|---|---|
| Transport (refused, DNS, not HTTP), on all ten operations | yes, in the `*url.Error` URL | Server log of the cloud-storage consumer (it logs the raw error) and the output of `vrsky-cli backup`. Not shown to tenants since #930: `TenantText` replaces a `*url.Error`, `Detail` drops its query |
| An answer from the service (403, 404 ...) | the SDK leaves the query out of the URL but prints the whole body. When the body repeats the request, the signature is in it | Everywhere, tenant-visible places included: `X-Vrsky-Last-Error`, test connection, sample data. `TenantText` sees plain text there and only knows full URLs |
| An answer that Go's HTTP client or the SDK can't read (status line, header, date, trailer) | when the answer repeats the request: the client quotes it, with no scheme in front | Server log. A date the SDK can't parse is not a transport error, so it passes `TenantText` too |
| Event mode's queue: Receive and Ack | yes, as for the store | Server log |
| `BlobEndpoint` that is not a URL | yes, twice: the URL and the parse reason (`invalid port ":..."`) | Server log |
| Connection string that does not parse | no, the SDK uses fixed texts; a bad account key gives a byte offset | |

The cloud-storage connectors write no activity events, and they set
`connections.status` without `last_error`. Before #930 the DLQ header and the
editor endpoints had the transport errors raw as well.

## Approach

`CleanErr` in `redact.go`, called on every error of an Azure request:

- The chain is rebuilt. A wrapper with a safe `Error()` would still give the
  original back through `errors.As`.
- `*url.Error`: a copy with scheme, host and path. A parse error gets a fixed
  reason.
- `*azcore.ResponseError`: a copy with method, scheme, host, path, status, error
  code (one word) and request id (a UUID). No body, headers or reason phrase.
- Other errors keep their text only if they have no room for an answer's: the
  context errors, `io.EOF`, numbers such as `syscall.Errno`, empty structs, DNS,
  address and certificate errors, and a `*net.OpError` around one of those. Any
  other text is replaced by "text left out" and the error's type.
- `errors.Is` matches what it matched before.

The first version searched the text for a URL's query. The review showed that an
answer can repeat the query with no URL around it, and it can be encoded or in
pieces, so no pattern is sure to find it.

`cleanPlain` is for texts that can't quote an answer to an Azure request: the
GCS client's and those of a body the caller passed to `PutStream`. It keeps
them and drops the query of a URL or path. Below a `*url.Error` with an
`upload_id` it does what `CleanErr` does. A `*googleapi.Error` becomes a copy
with status and reasons, without message, details, body and headers
(`X-Guploader-Uploadid` is the session's id).

The stream from `GetStream` cleans its read errors, since a malformed trailer is
quoted there.

`CheckAzureEndpoint` refuses a blob or queue endpoint that cannot be a service
URL when it is opened, without quoting it. `AzureClientOptions` gives the Azure
clients an HTTP client that does not follow redirects: Go would send the URL
along in the `Referer` header, and the next error would name a URL that the
answer chose.

Errors from building a client are not cleaned: no request is made, the SDK
returns fixed texts ("connection string missing AccountName") or a byte offset,
and `CleanErr` would remove that help. Tests cover them.

## Tokens that may already have been in an error

A new SAS token does not cancel the old one. Rotate the account key that signed
it, or remove its stored access policy; leave it only if it expires soon.

## How callers use these errors

`errors.Is` with `ErrNotFound`, `ErrVersionChanged` and the context errors; no
code outside `pkg/objectstore` looks for an Azure, Google or AWS type. They are
printed with `Error()`, `%v` or `%w`, and as slog attributes (which call
`Error()`); nothing uses `%+v` or `%#v`.

## S3 and GCS

- S3 signs in headers and the store makes no presigned URLs. The SDK prints the
  error code and message of an answer, not the body. No change, one test.
- GCS puts its token in a header, but a resumable upload's session URL holds
  `upload_id`, which is enough to write to that upload. The SDK quotes that URL,
  and Google's answer may repeat it. Same fix. Bad service-account JSON does not echo the key.

## Acceptance criteria

- For each operation, with a SAS connection string: no signature or SAS
  parameter in any printed form of any error in the chain, after a refused
  connection, a timeout, a cancel, a 403, 404 and 412 that repeat the request,
  and seven kinds of unreadable answer that repeat it as sent, encoded and in
  pieces. Host and path are still there when the request itself failed.
- The same for the queue's Receive and Ack after a refused connection, a 403 and
  an answer that is not HTTP.
- `errors.Is`/`errors.As` work for the context errors, `syscall.Errno`,
  `*url.Error`, `net.Error`, `*azcore.ResponseError`, `*googleapi.Error`,
  `ErrNotFound` and
  `ErrVersionChanged`.
- A bad connection string is not quoted.
- Undoing any part of the cleaning fails a test.

## Touched

`src/pkg/objectstore`, `src/cmd/cloud-storage-consumer/events_azure.go`,
`docs/SECURITY.md`, `docs/connectors/cloud-storage.md`,
`plans/backlog.md`.
