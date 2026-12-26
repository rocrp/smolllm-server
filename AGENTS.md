# smolllm-server

OpenAI-compatible front door on `:11435`: named aliases, each an ordered chain of fallback legs. Go.

Read first: `CONTEXT.md` (glossary), then `README.md` (configuration, hot reload, upstream health).

## Rules

- Live config is `~/.config/smolllm-server/config.yaml`, not in git. Before an edit, copy it to
  `config.yaml.bak-<YYYYMMDD>-<why>`; aliases hot-reload (log line `config reloaded`).
- A superseded model leaves every alias. When smolayer's Catalog gains a newer model of a tier,
  move every leg on the older one to it in the same edit (sol -> sol, terra -> terra); a tier
  with no newer model stays. Find them: `rg -n 'gpt-|claude-|gemini-' ~/.config/smolllm-server/config.yaml`.
  Missed once: `rclv-agent` kept `gpt-6.1-sol` after the 2026-11-18 move to 6.2.
  After the edit run `smolllm-server check` (README, Checking the aliases) and fix every problem. It
  finds a model that is gone, not one that is merely superseded and still listed.
- A leg whose upstream lists no models is removed, not left to fail first in its chain.
