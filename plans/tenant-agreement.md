# Apply the data-sharing agreement everywhere it is read

Advisory: GHSA-8jx4-ffx6-v6fh.

A workspace receives from another one under a row in `tenant_data_connections`.
Two places read that row: the bridge in `cmd/tenant-consumer` and
`GET /api/v1/sample-data/source`. Both now apply all of it, and a running
bridge follows changes to it.

## Acceptance criteria

1. A bridge carries only the pipelines the agreement names. An agreement that
   names none shares none.
2. Field rules apply to a JSON object and to every object in an array, at every
   depth for denied names. A payload they can't be applied to is dead-lettered
   for the receiving workspace with a reason and without content.
3. A running bridge stops when its agreement is revoked or changes, also when no
   stop command arrives. While the agreement can't be read, nothing is passed on.
4. The sample endpoint applies the same list and rules, and the direction.
5. Replay follows 1 to 3 and only reads the pipeline's own last payload.

## What the fields mean

- The requester asked for the agreement. `receive` and `both` let it receive
  from the target, `send` lets it post data to the target. The target approves
  and can only name its own pipelines. So the receiver must be the requester,
  with `receive` or `both`.
- An empty `shared_connection_ids` shares nothing. The approve dialog and the
  docs say only the selected pipelines are shared, and the editor's text now
  says the same.
- Approving through the API adds the automatic name patterns to
  `denied_fields`, so every agreement approved that way has field rules.

## Design

Pipelines. A node that names its pipeline keeps the durable
`tenant-bridge-<connection>` with its position. A node with "All shared
pipelines" gets one durable per shared pipeline,
`tenant-bridge-<connection>-<pipeline>`. JetStream settings stay as they are.
The old single durable of such a node isn't read any more, and what it held
pending isn't delivered. Its ack floor is read at start so the new durables skip
what was already carried. It goes away after seven unused days. The handler also
checks the subject of every message, for copies a durable took under an earlier
filter. #984 adds its "which node's copies" check in the same place.

Following the agreement. A bridge reads its agreement by id every 10 seconds,
and a message that finds an older reading waits for a new one. Revoked or
changed: the bridge stops, with status `stopped` and the reason in
`last_error`. The longest delay is 10 seconds plus the message in hand. If the
read fails, messages are held and passed on later.

Refused copies go to the receiving connection's dead-letter queue as an entry
with the reason, no payload and no id from the source. Retrying such an entry
sends nothing.

Large payloads (claim-check) are loaded, filtered and passed on up to 64 MiB,
one at a time per worker. Larger ones are refused the same way.

Revoking. The API finds the requester's running pipelines whose tenant source
names the agreement, marks them stopped and sends each a stop command. A failure
is logged, and the bridge still stops at its next check.

## Left out

- Which of a pipeline's copies a bridge carries, and their metadata: #984.
- Starting a pipeline with "All shared pipelines" (backlog 315).
- The access log and the hourly limit for bridges (backlog 316, 317).

## Risks

- CSV, XML and other payloads that aren't JSON records end in the dead-letter
  queue of every bridge whose agreement has rules, and approved agreements do.
- A bridge whose agreement names no pipelines, or runs the other way, ends with
  status `error` and the reason when its worker restarts.
