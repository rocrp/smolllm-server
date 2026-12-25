# smolllm-server

OpenAI-compatible HTTP front-end for [smolllm-go](../smolllm-go). Routes requests
across 41 providers via short alias names, runs locally on macOS under launchd.

## Layout

```
cmd/server/         entrypoint: serves, or `check`
internal/config/    YAML loader, env-file loader, alias resolution
internal/auth/      bearer token middleware
internal/llm/       OpenAI ↔ smolllm adapter (request build + response shapes + failure mapping)
internal/modelspec/ fallback-chain grammar incl. the `!effort` and `!<duration>` suffixes, shared by config and adapter
internal/check/     every alias leg against its provider's model list
internal/alert/     one phone Notice per alias, provider or fallback Episode, sent through voii
internal/ledger/    SQLite daily usage buckets and one row per leg attempt
internal/server/    HTTP wiring: chat / embeddings / images / models / health
internal/apierr/    OpenAI-style error envelope
launch/             LaunchAgent plist + install/reload/uninstall script
```

One `smolllm.Client` is built at startup and shared by every request: it owns the
API-key and endpoint balancer, so a per-request client would restart key rotation
on every call. Credentials still resolve per leg at call time, so hot-reloading
the env file reaches it without a restart.

## Configuration

Default config path: `~/.config/smolllm-server/config.yaml`. Override with
`--config <path>` or `$SMOLLLM_SERVER_CONFIG`.

```yaml
server:
  bind: 0.0.0.0:11435
  access_key: change-me       # SMOLLLM_SERVER_ACCESS_KEY env wins if set; logged as key=default
  access_keys:                # one per client, revocable alone; logged by name
    rctlsr: another-secret
  env_file: ~/Library/Application Support/smolllm-server/env    # provider keys: ${PROVIDER}_API_KEY etc.
  log_level: info
  image_timeout: 330s         # bounds one image request; default 330s (smolayer's own deadline is 300s)
  attempt_retention_days: 90  # how long attempt rows are kept (see Usage); default 90

aliases:
  fast: cerebras/qwen-3-235b-a22b-instruct-2507,groq/qwen/qwen3-32b!none,gemini/gemini-flash-latest
  translator: ollama/frob/hy-mt1.5:latest,gemini/gemini-flash-lite-latest

# Optional. List existing chat aliases that should return 502 empty_response
# on a blank turn instead of trying another model. Overload still falls back.
# stop_on_empty: [fast]
image_aliases:                # POST /v1/images/generations and /edits; one smolayer leg each
  zelna-cover: smolayer/codex/gpt-image-2

alert:
  voii: /Users/rocry/.local/bin/voii   # empty = no Notice (each one that would fire is logged)
  paid: [gemini-server, gemini-rclv]   # providers that bill; a fallback counts only onto these (empty = any)
```

At least one key is required: `access_key`, `access_keys`, or both (the union
authenticates). Load refuses one key under two names, an empty key, and a named
key `default` beside `access_key` (that name is `access_key`'s).

Aliases pass straight through to smolllm-go's `WithModel("a,b,c")`, which tries
each in order and falls back on error. Each leg gets 45s to start responding,
across its retries, before the chain moves on (`WithLegBudget`), unless it names
its own ([below](#per-leg-time-budget)); a leg already streaming is never cut by
it.

`prompt_cache_key` and `user` on a request are forwarded only to `smolayer` and
`openai` legs; other providers may reject unknown fields. smolayer maps the key
to Codex's prompt cache and session, so give one conversation one stable key.

A request field the server does not model is dropped, not forwarded and not
reported: `chat_template_kwargs` (`enable_thinking`) never reaches a local leg.
Turn thinking off with `reasoning_effort: "none"` on the request or `!none` on
the leg (below).

Each request logs one `msg=request` line with `key` (the name of the access key
that authenticated it, never the key), `alias` (what the client asked
for), `model` (the leg that served it, or the last one tried) and `request_id`
(the caller's `X-Request-ID` header, when sent). A stream that fails after its
200 went out logs the failure's status at WARN, not 200.

### Per-leg reasoning effort

Each leg of a chain may carry `!effort`:

```yaml
fast: groq/openai/gpt-oss-120b!low,gemini/gemini-flash-latest!none,deepseek/deepseek-v4-flash
```

`!effort` is **smolllm-server config syntax, not smolllm-go's.** The library
dropped the suffix in v0.3 so a wire model name could contain any punctuation.
The server keeps it because a fallback chain wants a different reasoning budget
per leg, which the library's chain-wide setting cannot express. `internal/modelspec`
parses each leg into a spec and an optional effort, and the adapter hands
smolllm-go the bare specs plus one `WithLegReasoningEffort(spec, effort)` per
suffixed leg. The suffix never reaches a provider, and everything after the first
`/` and before the `!` is the wire model name, sent verbatim.

**Precedence.** A leg's own `!effort` wins for that leg. Legs without one use the
request's `reasoning_effort` field, which applies to the chain as a whole. The
two live in different library fields, so the outcome never depends on the order
the options were applied.

```
config:  fast: mock/alpha!none,mock/beta
request: {"model": "fast", "reasoning_effort": "high"}
         → alpha runs at "none"   (its own suffix wins)
         → beta  runs at "high"   (no suffix, so the request's value applies)
```

Two constraints:

- **One spec, one effort per chain.** The override is keyed by model spec, so
  `gemini/pro!high,gemini/pro!low` is rejected at config load rather than
  silently collapsed to whichever came last.
- **The provider still has to accept the value.** smolllm-go allows `none`,
  `minimal`, `low`, `medium`, `high` and `xhigh` (Ollama takes a narrower set),
  and a leg whose provider rejects its effort fails so the chain advances.
  `gpt-oss` rejects `none`, for instance, so it takes `!low`.

### Per-leg time budget

A leg may carry `!<duration>` to wait a shorter or longer time than 45s:

```yaml
balance: smolayer/antigravity/gemini-4-neon!30s,smolayer/antigravity/gemini-3-flash,deepseek/deepseek-v4-flash
fast: groq/openai/gpt-oss-120b!low!20s,deepseek/deepseek-v4-flash
```

- A suffix starting with a digit (or a sign) is a budget, any other one an
  effort; a leg takes one of each, in either order. The value is a Go duration
  from `1s` to `10m` (`30s`, `1m30s`); anything else is refused at load, and
  nothing of the suffix reaches the provider.
- It bounds the wait for the leg's response to start, across its retries. A
  spent budget moves to the next leg.
- One spec repeated in a chain must carry the same budget.
- Chat only. Embeddings have no leg budget, and an image alias refuses one.

smolayer ends a leg whose upstream stays silent at 43s (its
`first_byte_timeout_s`), so that its 504 with the reason arrives inside the 45s.
A leg with a shorter budget hangs up first: smolayer logs a 499, and the leg
fails as `budget`.

A shorter budget also gives up on an upstream that may still be working on the
request, and the next leg is called: keep 45s on a leg whose successor bills.

## Install / run

Public hostname: `https://smolllm.rocry.com` is the smoledge Cloudflare Worker
(`~/w/smoledge/CONTEXT.md`) since 2026-10-20. It verifies the same access keys
and forwards to this server through the Access-gated `origin-llm-studio.rocry.com` tunnel
hostname; nothing reaches `:11435` from the internet directly.


```bash
just install      # build, seed config, link plist, bootstrap agent
just reload       # rebuild + kickstart (full restart; needed for bind changes)
just uninstall    # bootout + remove symlink (binary & config preserved)
just logs         # tail ~/Library/Logs/personal.smolllm-server.log
```

### Hot reload

Just edit the YAML — the server picks it up automatically (~200 ms debounce
via fsnotify). Hot-reloadable: `aliases`, `stop_on_empty`, `server.access_key`, `server.access_keys`
(a removed key is refused on the next request),
`server.log_level`, `server.attempt_retention_days` (applies at the next hourly expiry), and the `server.env_file` contents (the file is watched
too and re-sourced with overwrite, so a rotated provider key takes effect
within a second). Invalid YAML is rejected and the
previous snapshot is retained.

For `server.bind` changes, or to force a clean restart, run `just reload`.

The agent runs at `0.0.0.0:11435` (all interfaces, LAN-accessible) and reads
`~/Library/Application Support/smolllm-server/env`, a 600 copy of
`~/Documents/ifiles/env.smolllm` that ifiles' `scripts/sync-ifiles.sh` writes
(manually, after an edit; interactive zsh warns when the copy is stale).
Edit only the ifiles file. Never point `env_file` into `~/Documents`
(where `~/.env.smolllm` links): a launchd process opening a TCC folder hangs in
`open()` on an unanswered prompt, alive and unbound. A missing env file fails startup.

### Checking the aliases

```bash
smolllm-server check            # same config and env file as serving; --config, --json
```

It asks each provider for its model list (`GET /models`), never for an answer,
and holds every leg of `aliases` and `image_aliases` against it. Run it after an
edit: it exits 1 when a leg has a problem.

```
assistant
  ok       smolayer/codex/gpt-6.2-sol@fast!high  tools yes  images yes
  ok       smolayer/workbuddy/hy3                tools yes  images no
           - warning: takes no images, but smolayer/codex/gpt-6.2-sol@fast!high does
  problem  smolayer/codex/gpt-6.1-sol!medium     tools ?    images ?
           - smolayer does not list codex/gpt-6.1-sol: gone, misspelled, or hidden by its upstream (it still takes a hidden one)
  unknown  groq/openai/gpt-oss-120b!low          tools ?    images ?
           - the model is listed, but groq does not say which Efforts it offers

2 ok, 1 problem, 1 unknown, 1 warnings
```

- **ok**: the model is listed and offers the Effort and Service Tier the leg names.
- **problem**: it is not listed, does not offer one of them, does not serve the
  alias's route, or smolllm-go would refuse the leg (no key, an effort it does not
  know).
- **unknown**: something the leg names could not be checked. The provider is down,
  refuses the request, lists nothing, or (every one but smolayer) does not say
  which Efforts it offers. A smolayer Provider with no model in the list is
  unknown too.
- `tools` and `images` are what smolayer says of the model, `?` when nobody does.
  A leg without them beside one that has them is a warning: neither a problem nor
  an exit code.

## Endpoints

| | |
|---|---|
| `GET /healthz`           | Public liveness probe. |
| `GET /stats`             | JSON usage buckets for today and the preceding 31 UTC days. Bearer auth. |
| `GET /stats/`            | Browser dashboard by model and provider. HTTP Basic auth. |
| `GET /v1/models`         | Lists configured aliases; image aliases carry `supported_operations: ["images.generations", "images.edits"]`. Auth required. |
| `POST /v1/chat/completions` | OpenAI Chat Completions. Auth required. Streaming via `stream: true`. |
| `POST /v1/embeddings`    | OpenAI Embeddings. Auth required. |
| `POST /v1/images/generations` | Forwards one `image_aliases` entry to its smolayer leg. Auth required. |
| `POST /v1/images/edits` | Same, with reference `images` (JSON); 64 MiB body bound. Auth required. |

API auth: `Authorization: Bearer <key>`, any key of `access_key` / `access_keys` (the
bare `<key>` form is also accepted for clients that omit `Bearer`).

### Usage

Open [Stats](http://127.0.0.1:11435/stats/) directly on the server. Use any
username and an access key as password. The public Worker expects a bearer
token and cannot show the browser prompt. Both endpoints cover all keys.
Choose Today, 7d (default), 30d or All. Days include today and use UTC.

- Chat and embeddings count each smolllm-go attempt, including retries and
  fallbacks. A failed leg followed by a successful one gives 2 attempts and a
  50% failure rate. smolayer's internal retries are excluded.
- An image request sent to smolayer counts once, with 0 tokens, in the bucket a
  chat leg on the same smolayer model uses, so it shows in the Model and
  Provider tables and the totals; per-key and per-alias counts are in JSON
  `GET /stats`. A request with `n > 1` still counts once. A failure is any request whose client got no 2xx, so a
  failed image request (499, 504, smolayer's 502 `image_result_unknown`) may
  still have been billed. Requests refused before the upstream call are not
  counted. Images delivered = attempts − failures.
- Total tokens = input + cached reads + output. Output includes reasoning.
  Estimates are included. Rows sort by token total.
- `smolayer/codex/gpt-6.1-terra@fast` contributes to provider `smolayer/codex`
  and model `gpt-6.1-terra`. Same model names merge across channels and tiers.
  Other providers keep their model IDs intact, including slashes.

SQLite `stats.db` lives beside the config file. The directory must be writable.
Each row of table `bucket` groups by day × key name × alias or raw request model ×
original provider/model. History survives restarts without expiry. The JSON endpoint
keeps the original bucket names and time window.

#### Attempt rows

Table `attempt` holds one row per try of one leg, retries, fallbacks and failed
streams included, for `server.attempt_retention_days` (90). No prompt, reply,
key or error text is stored; the error text is in the log.

| column | |
|---|---|
| `at` | when the attempt ended, UTC, `2026-12-25T12:00:00.000Z` |
| `request_id` | the caller's `X-Request-ID` (first 200 bytes), else made up per request, so one call's attempts share it (and so do calls whose caller reuses an id) |
| `key`, `alias`, `leg` | access key name, requested alias or model, `provider/model` |
| `outcome` | `ok`, `http` (see `status`), `budget` (leg budget spent), `dial`, `timeout`, `canceled` (client hung up), `empty`, `setup` (never sent: no provider key, bad effort), `error` (cut or broken stream, unusable answer) |
| `status` | HTTP status of a leg that failed with one, and of every image reply; else NULL |
| `first_output_ms` | from sending this attempt to its first output, reasoning included; NULL when none arrived, and for embeddings and images |
| `duration_ms` | the whole attempt |
| `input_tokens`, `cache_read_tokens`, `output_tokens`, `reasoning_tokens`, `estimated` | as in the buckets; images carry none |

Rows are written after the fact by one background writer, so they never delay a
request; one that cannot be written is logged (`record attempt failed`) and lost.

First output p50/p90 and failures per leg over 14 days
(`sqlite3 ~/.config/smolllm-server/stats.db`):

```sql
WITH a AS (
  SELECT leg, outcome, CASE WHEN outcome = 'ok' THEN first_output_ms END AS ms
  FROM attempt
  WHERE at >= strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '-14 days')
), r AS (
  SELECT *, cume_dist() OVER (PARTITION BY leg, ms IS NULL ORDER BY ms) AS q FROM a
)
SELECT leg,
  count(*) AS attempts,
  sum(outcome NOT IN ('ok', 'canceled')) AS failed,
  sum(outcome = 'budget') AS over_budget,
  min(ms) FILTER (WHERE q >= 0.5) AS p50_ms,
  min(ms) FILTER (WHERE q >= 0.9) AS p90_ms
FROM r
GROUP BY leg
ORDER BY attempts DESC;
```

The percentiles cover answers only, so a leg's budget cuts off its own slow
tail: read them beside `over_budget`. A [leg budget](#per-leg-time-budget)
bounds the wait for the response to start, which can come before the first
output. What failed, and how:

```sql
SELECT leg, outcome, status, count(*) AS n FROM attempt
WHERE outcome <> 'ok' GROUP BY leg, outcome, status ORDER BY n DESC;
```

### Examples

```bash
# Health (no auth)
curl -fsS http://127.0.0.1:11435/healthz

# Set your access key once (matches server.access_key in config.yaml)
export ACCESS_KEY=your-access-key

# Models
curl -fsS http://127.0.0.1:11435/v1/models -H "Authorization: Bearer $ACCESS_KEY"

# Non-streaming chat against an alias
curl -fsS http://127.0.0.1:11435/v1/chat/completions \
  -H "Authorization: Bearer $ACCESS_KEY" -H 'Content-Type: application/json' \
  -d '{"model":"fast","messages":[{"role":"user","content":"say hi in 3 words"}]}'

# Streaming
curl -N http://127.0.0.1:11435/v1/chat/completions \
  -H "Authorization: Bearer $ACCESS_KEY" -H 'Content-Type: application/json' \
  -d '{"model":"translator","stream":true,"messages":[{"role":"user","content":"translate: hello"}]}'

# Direct provider/model also works (bypasses aliases)
curl -fsS http://127.0.0.1:11435/v1/chat/completions \
  -H "Authorization: Bearer $ACCESS_KEY" -H 'Content-Type: application/json' \
  -d '{"model":"gemini/gemini-flash-latest","messages":[{"role":"user","content":"hi"}]}'

# Embeddings
curl -fsS http://127.0.0.1:11435/v1/embeddings \
  -H "Authorization: Bearer $ACCESS_KEY" -H 'Content-Type: application/json' \
  -d '{"model":"ollama/qwen3-embedding:0.6b","input":["hi","there"]}'
```

### Pointing tools at it

- **Cursor / Open WebUI / Aider**: set base URL to `http://127.0.0.1:11435/v1`,
  API key to your access key, and pick `fast`, `translator`, or any
  `provider/model` string.

## Images

`POST /v1/images/generations` and `POST /v1/images/edits` ask for a picture by alias, as
chat does. The alias must be under `image_aliases` and name exactly one
`smolayer/<model>` leg (load refuses two legs, another provider, an `!effort` or budget suffix,
or a name also used under `aliases`); either route takes any image alias. The body is
forwarded as JSON to `SMOLAYER_BASE_URL`/v1/images/<operation> under
`SMOLAYER_API_KEY`, with `model` replaced by the leg's model id; every other field passes
through unvalidated, since smolayer owns them. `X-Request-ID` is forwarded too.

- Edits take smolayer's JSON wire: the generation fields plus `images`, an ordered
  non-empty array of `{"image_url":"data:image/png;base64,..."}` (PNG, JPEG or WebP;
  smolayer allows 1-5 references, 40 MiB decoded in total). Multipart is not relayed (400).
- The reply is relayed untouched, whatever its status: smolayer's own 4xx/5xx body
  (`image_timeout`, `image_capacity_exhausted`) reaches the client as sent. Only a
  call with no reply is the server's own error: 504 `image_timeout` once
  `server.image_timeout` (default 330s) runs out, 499 on a client hang-up, 502
  otherwise, and 502 for a reply over smolayer's 64 MiB bound.
- Never retried, never failed over, no leg budget, no alerts. Counted in the Ledger
  per request with no tokens (see [Usage](#usage)).
- Request body capped at 1 MiB on generations and 64 MiB (smolayer's own bound) on edits (413).
  No streaming.
- A chat alias on these routes, or an image alias on chat, is a 400 before any upstream call.
- The `msg=request` line carries `key`, `alias`, `model` (the full leg spec), `request_id`
  and `duration_ms`, as for chat; `path` tells generations from edits.
- `/v1/models` lists image aliases with `supported_operations`
  `["images.generations","images.edits"]`.

```bash
curl -fsS http://127.0.0.1:11435/v1/images/generations \
  -H "Authorization: Bearer $ACCESS_KEY" -H 'Content-Type: application/json' \
  -d '{"model":"zelna-cover","prompt":"a quiet harbour","response_format":"b64_json"}'

curl -fsS http://127.0.0.1:11435/v1/images/edits \
  -H "Authorization: Bearer $ACCESS_KEY" -H 'Content-Type: application/json' \
  -d '{"model":"zelna-cover","prompt":"make the sky red","images":[{"image_url":"data:image/png;base64,..."}],"response_format":"b64_json"}'
```

## Tool calling

`tools`, `tool_choice`, `parallel_tool_calls` and `response_format` are
pass-through fields: forwarded to the provider verbatim, never modeled here, so
a provider error about one surfaces unchanged. A leg whose provider refuses a
`response_format` it cannot honour (smolayer's WorkBuddy and Qoder, a 400 naming
`param: response_format`) does not end the call: smolllm-go v0.4.1 advances past
it, and the refusal shows only if every leg refuses. Assistant messages carrying
`tool_calls` and `tool` role messages replay as sent.

smolayer's Codex legs return Reasoning Items: opaque `rsn_…` tokens under
`reasoning_items`, on the reply message (non-streaming) or on the finish frame's
delta (streaming; only the answering leg's, so a leg that failed mid-reasoning
never leaks its tokens). Echo them back verbatim as `reasoning_items` on the
replayed assistant message and the model does not re-reason that step. They are
forwarded to every leg of the chain, so a fallback leg whose provider rejects
unknown message keys may refuse the replayed turn; keep chains that replay them
on smolayer legs.

Streaming forwards tool calls fragment by fragment, the way OpenAI does: one
frame opens the slot with its `index`, `id`, `type` and function name, and later
frames carry argument text only. smolllm-go v0.3 streams those fragments rather
than withholding complete calls until the end, so an agent loop can render
arguments as they arrive. Any provider keys on the call (Gemini's thought
signature, say) ride along on the opening frame and replay losslessly.

Two things worth knowing before pointing an agent at an alias:

- **`finish_reason` is OpenAI-shaped here.** A turn carrying tool calls always
  reports `tool_calls`, even when the provider said `stop` (Gemini does). The
  libraries still surface the provider's string verbatim; only this
  OpenAI-compatible surface normalizes it, so agent loops that branch on the
  field work unchanged.
- **Not every leg supports tools.** A leg that rejects them 400s and the chain
  advances; a leg that *ignores* them answers in prose, which no agent loop can
  detect. [`smolllm-server check`](#checking-the-aliases) shows what each
  leg takes, and warns where one lacks what another leg of its alias has. Only
  smolayer says so; a leg of any other provider shows `?` and needs a probe
  before it goes into an agent's alias.

## Not yet supported

`functions` (the legacy function-calling API, superseded by `tools`), `n>1`,
and `/v1/completions` (legacy text completion). Requests using these get a 400.

## Errors and timeouts

smolllm-go v0.3 never reports an operational failure as a Go error: a call comes
back with a stop reason and a message naming **every** failed leg. It also
classifies each failure, and that classification picks the status:

| what happened | status |
|---|---|
| a leg rejected the request shape (400, 422) and aborted the chain | the upstream's own status, `invalid_request_error` |
| every leg advanced and the chain ran out (401, 403, 404, 413, 429, a 400 naming a leg-local `param`/`code` such as `model`, `response_format` or `reasoning_effort`, connection, EOF) | 502 `api_error` |
| the whole-call budget expired | 504 `api_error` |
| the client hung up mid-call | 499 |
| nothing was attempted (unusable request, empty chain) | 400 `invalid_request_error` |

The error message names every candidate that failed, not just the last one, so a
chain that dies everywhere says so.

### Alerts

A chat call that fails with a 5xx (502, 504) counts against its alias; a 4xx is
the caller's and a 499 its hang-up. Three such calls for one alias inside 10
minutes push one Notice through `voii push` (`alert.voii`): the alias, the access
key name, the count and the last upstream message. That opens an Episode: no
further Notice for that alias until it has gone 30 minutes without a failed call,
after which the next run of failures is a new problem and notifies again. A leg
the chain recovers from never counts against its alias.

A provider counts on its own: a call that meets a Dial failure on it (connection
refused, unroutable, name unresolved, connect timeout) counts once for that
provider, however many of its legs failed to dial and whether or not the chain
recovered on another leg. Three such calls inside 15 minutes push one Notice
naming the provider, with the same 30-minute Episode rule. This is what sees one
shared upstream going away: on 2026-12-04 smolayer was down for 40 minutes, the
502s were spread over four aliases and aliases with a direct `openai/` leg
recovered, so no alias reached three (#11). A reply of any status, a stall, and
the image routes (which bypass the chain) do not count.

A leg counts on its own too, as `provider/model` (the name in the `leg failed`
log line): a call that a later leg answered after this leg failed counts one
fallback for it, however often it was retried. Three such calls inside 15
minutes push one Notice naming the leg and the leg that answered instead, with
the same 30-minute Episode rule. This is the case where every call succeeds but
not where its chain wanted: on 2026-12-18 Ultra `gemini-4-hydrogen` stalled for
the 45 s leg budget on each call and the paid Gemini API leg answered (#13).
`alert.paid` lists the providers that bill (`gemini-server`, not a leg); when it
is set, only a call answered by one of them counts and the Notice marks that leg
`(paid)`; empty, every fallback counts. A Dial failure counts for its provider,
not here, and a leg aborted by the caller or a rejected request never counts.
When a leg in a notified Episode answers a call after 30 minutes without a
fallback, a passive recovery Notice says so and ends the Episode; a leg that
answers between fallbacks is still flapping and stays in it.

State is process-local and resets on Reload. The log line is `alert pushed` /
`alert push failed`.

A streamed call has already sent its status line by the time a failure lands, so
it reports one as a terminal frame carrying `finish_reason: "error"` plus an
`error` object, followed by `[DONE]`.

A stream falls back only until a leg emits answer output. Once a leg has sent
answer text or a tool-call fragment, the stream is committed to it (smolllm-go
v0.4): if that leg then fails, the stream ends with the error frame above, after
that leg's partial deltas, and never carries another leg's answer. The message
ends with `(output already emitted, so the chain did not advance)`; a streaming
client should discard the partial turn and retry. Reasoning does not commit, so
reasoning from a failed leg can precede the next leg's answer. A caller that
needs fallback after partial output should not stream: the non-streaming path
emits nothing until the turn ends and returns only the winner's answer.

The log tells the two cases apart: `stream leg failed before output` (with the
leg's `disposition`: the chain retries or advances, or aborts on a rejected
request) and `stream leg failed after partial output; ending the stream with an
error`.

The Output budget may be sent as `max_tokens` or as OpenAI's newer
`max_completion_tokens`; both at different values is a 400. It reaches provider
`openai` as `max_completion_tokens` (its reasoning models refuse `max_tokens`)
and every other provider as `max_tokens`. On OpenAI it includes reasoning tokens,
so a small budget on a high-effort leg can fail that leg and advance the chain.

The optional `timeout` request field (seconds) now bounds the **whole call** —
every fallback leg, every retry, the backoff waits between them, and the
consumption of the stream — not one upstream request. Omit it (or send `0`)
and nothing bounds the call but the request context: the client's own deadline or
hang-up. There is no server-side default, so a client budget above 600s is honoured.

Usage follows the OpenAI shape: `prompt_tokens` counts the whole prompt, cached
or not, with the cached share repeated under `prompt_tokens_details.cached_tokens`
and reasoning tokens under `completion_tokens_details.reasoning_tokens`. The
details appear only when a provider reported them.

A stream carries usage only when the request sets
`stream_options: {"include_usage": true}`: then, as OpenAI does, one last frame
before `[DONE]` has empty `choices` and the `usage`. Each frame names the leg
behind it, so the finish frame and the usage frame name the leg that answered;
reasoning frames from a leg that failed before answering name that leg. A stream
that ends in the error frame carries no usage frame.

## Development

```bash
just test    # go test ./... -race
just vet
just build   # writes binary to ~/.local/bin/smolllm-server
```

The chat handler tests (`internal/server/chat_test.go`,
`internal/server/tool_calling_test.go`, `internal/server/failure_test.go`,
`internal/server/stream_test.go`) spin up an `httptest.Server` posing as an
OpenAI-style provider, point smolllm-go at it via `MOCK_BASE_URL` /
`MOCK_API_KEY`, and exercise streaming, non-streaming, tool calling and every
failure-to-status mapping end-to-end without touching the network.
