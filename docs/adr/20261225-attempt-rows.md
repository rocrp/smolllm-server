# Keep one row per leg attempt, for a limited time

Date: 2026-12-25
Status: Accepted; amends 20261212

## Decision

Beside the daily buckets, `stats.db` keeps one row per leg attempt: time,
request id, access key name, alias, leg, outcome class, HTTP status, time to
first output, duration, tokens. No prompts, replies, keys or error text. Rows
expire after `server.attempt_retention_days` (90); the buckets stay as they are.

## Why

- 20261212 stored no request traces. Per-leg time budgets are tuned on how long
  legs take to start, why they fail and what they fall back to, which daily
  totals cannot answer: on 2026-12-25 it took throwaway scripts over 195 MB of
  log.
- A closed set of outcome classes and no error text, because an upstream's error
  body can echo the request.
- One background writer with a bounded queue: a slow or locked database drops
  and logs a row instead of delaying a request. The bucket upsert stays
  synchronous as 20261212 decided. Close writes what is queued.
