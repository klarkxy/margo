# Margo: instructions for coding agents

- Design: `docs/design.md` is authoritative. Read it before changing behavior.
- Go: `go.mod` pins `toolchain go1.27.4`; with `GOTOOLCHAIN=auto` an older local Go downloads it automatically. Use well-maintained third-party libraries where they fit instead of reimplementing them. Licenses must be permissive (MIT, BSD, Apache-2.0 or similar; no GPL or AGPL) to stay compatible with SATA, and pinned versions must have been published at least 7 days earlier.
- Checks: `gofmt -l cmd internal prompts`, `go vet ./...`, `go test ./...`.
- Prompts live in `prompts/*.md` and are embedded; templates are rendered single-pass. Keep L0 (tools + `system.md`), L1 (`context-repo.md`) and L2 (`context-change.md`) byte-identical across all agents of one review; role differences go only in the task templates. See design section 7.0.
- Eval: `go run ./cmd/margo-eval run eval/cases/<case>.json --model <id>`. Cases clone into the user cache dir and run their `setup` commands there. Auto-matching is only a hint; findings are judged manually.
- Real model calls during development: local magpie gateway (`127.0.0.1:3425`) with cheap models only (`klarkxy/deepseek-v4.1-flash`, `klarkxy/glm-5.3-flash`, `minimax-code/MiniMax-M3.1-Flash`, `klarkxy/swe-2.1`). The local magpie has request redaction enabled, so models may see masked secrets.
- Never post to GitHub from development or eval runs. Tests for GitHub API code use httptest servers only; they must not make write requests to real GitHub. Files use LF line endings; no emojis in code or docs.
