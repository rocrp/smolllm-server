# smolprobe notifies; this server says how each Upstream is

Date: 2026-12-26
Status: Accepted (decided with the owner)

## Decision

`internal/alert` and its pushes through voii are gone. `GET /healthz/{upstream}`
reports an Upstream's health from the attempt rows. smolprobe samples it, and does the
waiting, the notifying and the recovery, as it does for every other service. Herdra's
`online-check` Schedule reads smolprobe each morning and looks for the cause.

## Why

- Two alert systems. Ours counted per alias, per provider and per leg, and called 30
  quiet minutes a recovery. From 2026-12-21 to 12-26 it pushed 60 times, 20 of them
  on 12-25 and 12-26 for legs leaving Google AI Ultra, whose monthly allowance was spent.
- On 2026-12-26 three pushes were two evals that named their model and drove Codex to
  its rate limit for ten seconds. No alias failed.
- The attempt rows survive a restart. A counter in memory would read as recovered.

## What is lost

- A phone hears of an outage about 10 minutes later.
- A leg that fails often but not always, such as Ultra stalling on some calls while a
  paid leg answers (#13), is not reported. `/stats` and the attempt rows show it.
- An alias that fails for its own reasons while its legs answer others is its caller's
  to notice.
