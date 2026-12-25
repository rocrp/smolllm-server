# Keep usage history in smolllm-server

Date: 2026-12-12
Status: Accepted; "no individual request traces" amended by
[20261225](20261225-attempt-rows.md)

## Decision

Persist one SQLite bucket per UTC day, access key name, requested alias and
served provider/model. Record each smolllm-go attempt when it finishes. Render
model and provider totals from the same buckets. Split smolayer's nested model
spec only for display. Keep the original fields for the JSON API.

2026-12-18 (#15): image requests, which bypass smolllm-go, count once each with
no tokens in the same buckets; a failure is any request whose client got no 2xx.

## Why

- The router sees direct legs, fallback order and caller identity. smolayer
  sees only its own turns and may retry internally. Adding their totals would
  double-count gateway traffic.
- In-memory counters disappeared at every binary reload. Daily aggregates
  retain history without storing prompts or individual request traces.
- A synchronous upsert adds one local write per attempt. It avoids a second
  in-memory tally and a flush window during launchd restarts. Startup fails if
  the database cannot open. A failed write is logged without retrying the
  upstream call.

## Scope

Provider-specific quota and login state stay with smolayer. A client calling
smolayer directly bypasses this ledger. Revisit coverage if the single front
door decision changes.
