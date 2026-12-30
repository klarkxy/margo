# Models, Model Pools, and Credentials

## Model Reference Syntax
- Concrete models use `provider/model` (e.g. `gateway/model-a`); pools use `@<pool>` (e.g. `@daily`).
- In `models` overrides, a bare model ID applies across providers unless a more specific `provider/model` entry exists.

## Model Pools (`pools`)
- Combines ordered `provider/model` entries under `@pool`.
- `strategy`: `failover` (default, tries in order) or `round_robin` (distributes new attempts).
- One attempt pins a single pool member across all sub-agents to preserve L0-L2 prompt cache hits, uses per-endpoint circuit breakers, and reuses saved stage checkpoints when failing over.
- `overflow: true`: lets a reviewer or recheck sub-agent start on a later pool member if the pinned member hits its per-model `max_concurrency` while global workers remain free (survey and planner stay on the pinned model).
- Pool `effort` and `idle_timeout` serve as defaults for runs using that pool.
- Deleting a pool (`delete_pool`) is rejected while referenced by global `model`, `repos[]`, `routes[]`, or `people[]`, and always requires confirmation.

## Per-Model Overrides (`models`)
- Supports `max_concurrency` (`0` = unlimited), `effort` (`low`/`medium`/`high`), `idle_timeout`, and `protocol` (`openai-chat`, `openai-responses`, `anthropic`).
- Clearing `max_concurrency` to `0` on a provider-qualified key is blocked if a fallback bare-model key in `models` would still cap that model.

## Credentials Boundary
- Provider API keys, base URLs, key env vars, and GitHub tokens live in Settings and the OS credential store, never in assistant chat or tool payloads. Never ask users to paste keys or tokens.
