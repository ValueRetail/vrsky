# Tenant-to-tenant sharing

The tenant connector (consumer `type: tenant`) lets one workspace receive the
data of a pipeline owned by another workspace, without an external broker or
bucket in between. What it may receive is decided by a data connection the
owning workspace has approved.

## How it works

1. **Request.** The receiving workspace sends a connection request to the
   sharing workspace (`POST /api/v1/tenants/{id}/connection-requests`).
2. **Approve.** The sharing workspace approves it and selects which of its
   pipelines to share. It can also set field rules.
3. **Receive.** A tenant source in the receiving workspace's pipeline gets the
   shared data. Both sides see the link under **Settings → Data connections**.

The node config names the data connection, the sharing workspace and the
pipeline. The editor fills it in:

```json
{
  "type": "tenant",
  "tenant": {
    "connection_id": "<data connection id>",
    "source_tenant_id": "<sharing workspace id>",
    "source_connection_id": "<shared pipeline id>"
  }
}
```

## What a tenant source receives

- Only the pipelines the data connection names. With one pipeline selected it
  receives that one, if it is shared. With "All shared pipelines" it receives
  the shared ones, each through a subscription of its own.
- A data connection that names no pipelines shares nothing.
- The direction counts. The workspace that sent the request receives, and only
  when the permission is **Receive** or **Both**. With **Send** it can post data
  to the other workspace's API and receives nothing.
- When the source starts it replays the last payload of each pipeline it
  receives, under the same rules. A pipeline without one is asked to run.
  The last payload is what the shared pipeline's source read, so when that
  pipeline converts or filters before its destination, it is asked to run
  instead of replaying. Replay at start only asks a running pipeline to run.

A pipeline that can't start under its data connection gets the status `error`
and a reason in `last_error`.

## Which records arrive

A tenant source receives the output of a shared pipeline: the records that
pipeline's own destinations get, each once.

| Shared pipeline | What the receiving workspace gets |
|---|---|
| source → destination | each record the source reads |
| source → converter → destination | the converted records, not the originals; a converter that splits a file gives one record per part |
| source → filter → destination | the records the filter passes |
| two branches into destinations (say source → converter A → destination 1 and source → converter B → destination 2) | the records of both branches, so one per branch |
| source → destination 1, and source → converter → destination 2 | the original and the converted record |
| no destination | what the pipeline's last nodes put out: a source on its own gives what it reads, source → converter gives the converted records |
| nodes saved without connections between them | everything any node puts out (such a destination takes everything too) |

Two destinations on the same branch count once. A change to the shared
pipeline counts within 10 seconds. A record is matched against the shared
pipeline as it is when the bridge takes the record, not when the record was
made, so records still waiting when the pipeline changes follow the new
version. If the shared pipeline is deleted,
nothing more of it arrives. While its settings can't be read, messages wait
and are passed on once they can.

Each record starts in the receiving pipeline as a new message from the tenant
source, so every node there that is fed by the tenant source sees it. Of the
sharing workspace's message metadata it keeps only:

| Key | Kept as |
|---|---|
| `filename` | the file name without its folder |
| `_converted` | `true`, when a converter made the record (a file destination then gives the name the new format's extension) |
| `record_count` | the number |

Everything else in the metadata is left behind, also keys a destination may
read such as `kafka_key`. The payload's content type is kept.

## Field rules

The sharing workspace can list allowed and denied field names.

| Rule | Where it applies |
|---|---|
| Allowed names | the fields at the top level of each record |
| Denied names | every level, inside nested objects and lists too |
| Names containing `password`, `secret`, `token`, `key`, `price`, `credential` or `private` | every level |

A record is the JSON object itself, or each object in a JSON array. Upper and
lower case count as the same name.

The last row applies to a tenant source only when the data connection has field
rules. Approving a request adds those seven names to the denied list, so every
data connection approved in VRSky has rules.

Field rules only work on a JSON object or an array of JSON objects. Anything
else (CSV, XML, a picture, a bare value) is not passed on when there are rules.
The receiving pipeline gets an entry in its dead-letter queue with the reason,
and no content. To share such data as JSON, convert it in the sharing
workspace's source or a pipeline of its own first.

Payloads too large to travel in the message are loaded from storage, filtered
and passed on, up to 64 MiB, or `PAYLOAD_REHYDRATE_MAX_BYTES` when that is
lower. A larger one ends in the receiving pipeline's dead-letter queue with the
reason.

## Revoking and changing

Either side can revoke a data connection. Running pipelines that read through
it are told to stop at once. A source also reads its data connection again
every 10 seconds, and stops by itself when that is no longer active or its
pipelines, field rules or permission have changed. So the longest it goes on is
10 seconds, plus the message it is working on.

A pipeline stopped this way has the status `stopped` and the reason in
`last_error`. After a change, start it again to use the data connection as it is
now.

While the data connection can't be read (the database is away, say), messages
wait. They are passed on when it can be read again.

## Test data in the editor

The sample the editor loads for a tenant source follows the same rules: it
comes from a shared pipeline and has the field rules applied.

## API

See the **Data sharing** tag in the API reference for
`/api/v1/tenants/{id}/connection-requests` and
`/api/v1/tenants/{id}/data-connections`.
