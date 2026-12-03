# Margo: instructions for coding agents

- Design: `docs/design.md` is authoritative. Read it before changing behavior.
- Go: `go.mod` pins `toolchain go1.27.4`; with `GOTOOLCHAIN=auto` an older local Go downloads it automatically. Use well-maintained third-party libraries where they fit instead of reimplementing them. Licenses must be permissive (MIT, BSD, Apache-2.0 or similar; no GPL or AGPL) to stay compatible with Margo's Apache-2.0 license, and pinned versions must have been published at least 7 days earlier.
- Checks: `gofmt -l cmd internal prompts`, `go vet ./...`, `go test ./...`.
- Prompts live in `prompts/*.md` and are embedded; templates are rendered single-pass. Keep L0 (tools + `system.md`), L1 (`context-repo.md`) and L2 (`context-change.md`) byte-identical across all agents of one review; role differences go only in the task templates. See design section 7.0.
- Eval: `go run ./cmd/margo-eval run eval/cases/<case>.json --model <id>`. Cases clone into the user cache dir and run their `setup` commands there. Auto-matching is only a hint; findings are judged manually.
- Real model calls during development: use low-cost, tool-capable models only (configured via `config.json` or a local `magpie` gateway if available).
- Never post to GitHub from development or eval runs, with one exception: end-to-end tests gated by `MARGO_E2E_REPO=<owner/test-repo>` may write to that designated test repository only, and in that mode `internal/gh` must reject write requests to any other repository. Unit tests for GitHub API code use httptest servers only and must not make write requests to real GitHub. See design section 12.1.
- Executables: `cmd/margo` (console; CLI and the headless `margo serve`) and `cmd/margo-tray` (MyGo, built with `-ldflags -H=windowsgui`, plus a hidden `margo-tray serve` subcommand). MyGo may be imported only from `cmd/margo-tray` and `internal/tray`. The tray talks to the service only through its local API (design section 11.5).
- Windows resources: regenerate with `(cd cmd/margo-tray && go run github.com/tc-hib/go-winres@v0.3.3 make --arch amd64,arm64)` and `(cd cmd/margo && go run github.com/tc-hib/go-winres@v0.3.3 make --arch amd64,arm64)`; do not add go-winres to `go.mod`.
- Files use LF line endings; no emojis in code or docs, except the severity-light emojis used in GitHub review comments (and the tests and docs that describe them).
