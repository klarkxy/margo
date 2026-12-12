# Margo: agent judgment rules

- **Dependencies**: Prefer well-maintained third-party packages with permissive licenses (MIT, BSD, Apache-2.0; no GPL/AGPL) published at least 7 days earlier.
- **Prompt cache prefixes**: Keep L0 (tools + `prompts/system.md`), L1 (`prompts/context-repo.md`), and L2 (`prompts/context-change.md`) byte-identical across all agents in one review; put role differences only in task templates.
- **GitHub write safety**: Never post to real GitHub from dev or eval runs (except E2E tests gated by `MARGO_E2E_REPO=<owner/test-repo>`). Use low-cost, tool-capable models during development.
- **Tray boundary**: `margo-tray` talks to the service only via its local API. Regenerate Windows resources with `go run github.com/tc-hib/go-winres@v0.3.3 make --arch amd64,arm64` inside `cmd/margo` and `cmd/margo-tray`.
- **Tray UI checks**: Render tray screenshots with `MARGO_WORKBENCH_SHOTS=<dir> MARGO_SHOTS=<dir> go test ./internal/tray -run 'TestWorkbenchShots|TestZZShots' -count=1` and inspect them after visual changes; colors come only from the semantic `palette` in `internal/tray/theme.go`.
- **Style**: No emojis in code or docs, except the severity-light emojis used in GitHub review comments (and their tests/docs).
