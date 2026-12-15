# #964: show why a save or start was refused

## Problem

The API refuses a save with 400 `DAGValidationError` ("pipeline validation
failed") and a start with 400 `NodeConfigError` ("pipeline is not fully
configured", also used by the remote-agent checks). The reasons are in the
response's `details.errors`, mostly prefixed `node <id>`. The UI showed only the
top-level message, so the user could not tell what to change.

## Response shape (read from `src/pkg/managementapi`)

`ErrorResponse{error, message, details, status}`; `details.errors` is a
`[]string` (`DAGValidationError.Errors`, `checkRemoteAgentNodes`). Ids appear as
`node <id>:`, `node <id> (<kind>):` and `'<id>'` (isolated, orphaned, edge
errors). `apiClient` rejects with `VRSkyAPIError` whose `details` is
`{status, ...body}`, so the list sits at `error.details.details.errors`.

## Approach

- One helper, `ui/src/utils/refusalReasons.ts`: `refusalReasons(err, names?)`
  and `refusalMessage(err, names?)`. It looks for the list at
  `details.details.errors`, `details.errors` and `response.data.details.errors`,
  keeps strings (and `message`/`reason`/`error` of objects), drops blanks and
  duplicates, trims each to 300 characters, swaps known node ids for the node's
  name, shows 5 and counts the rest.
- `refusalMessage` is the API's message, then one `• reason` per line. With no
  reasons it is exactly `getErrorMessage(err)`. `getErrorMessage` itself is not
  changed: it is used by load/stop/delete paths where the extra list would be
  wrong, and other tests pin it.
- The toast paragraph gets `whitespace-pre-line` so the lines show. Server
  text goes through React as text, never as HTML.
- Callers: builder deploy (save error and the "saved, not started" toast, with
  canvas node labels), `startDeployed` (new optional `nodeNames`), connections
  list Start, connection detail Start and Clone (a clone is a create, so it can
  be refused as a save).

## Round 2 (review)

- A toast whose message carries a reason list (`carriesReasons`, checked in
  `uiStore.addNotification`, so every caller gets it) has duration 0, which
  the store treats as "no timer"; the toast has a dismiss button. An explicit
  duration is kept. Plain messages stay at 5 s. The toast body scrolls past
  `max-h-60`.
- `nameNodes` is one regex pass over all ids (longest first, escaped), and
  only touches `node X:`, `node X (kind)` and `'X'`. Reasons are deduped
  before naming.
- The connection detail page's Start and Clone have page tests.

## Round 3

- `addNotification` does not add a second toast when a sticky one (duration
  0) with the same type and message is showing; it returns the existing id.
  Timed toasts are unchanged. The fixed container scrolls past the viewport
  height; it is `pointer-events-none` and each toast `pointer-events-auto`,
  so the empty area never blocks the page behind.
- `nameNodes` also covers `orphaned nodes [a b c]`, `destination nodes (a, b)`
  and `destination node X is fed through more than one branch (m takes from
  f1, f2; ...)` (text from `errors.go` and `pkg/onenode`), still one pass and
  only in those exact shapes.
- The coverage dip against main is the new ConnectionDetail page test pulling
  the page and its MetricsDisplay components into the report.

## Not covered

Onboarding wizard swallows a refused start on purpose ("best-effort"); that is
a separate behaviour change (backlog 295). List/detail pages have no node
names to show (backlog 296).

## Verification

vitest for the helper, `startDeployed`, the builder page (save and start) and
the list Start button; a mutation making the helper ignore `details.errors`;
`tsc -b`, lint, build, coverage thresholds.
