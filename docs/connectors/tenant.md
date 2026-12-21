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

A pipeline that can't start under its data connection gets the status `error`
and a reason in `last_error`.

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
