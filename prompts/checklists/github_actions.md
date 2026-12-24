# GitHub Actions security and reliability checklist

Focus on workflow privilege escalation, injection, secret exposure, and deployment hazards:

- **Script injection**: Flag untrusted event contexts (`github.event.issue.title`, `body`, `pull_request.title`, `head.ref`, `comment.body`, `commits.*.message`, `head_commit.message`, `workflow_run.head_branch`) interpolated directly via `${{ ... }}` inside `run:` shell commands or `actions/github-script`; pass them through `env:` variables and quote them in shell.
- **Privileged trigger boundaries**: Scrutinize `pull_request_target` and `workflow_run` workflows—checking out and executing untrusted PR head code (`actions/checkout` with `ref: ${{ github.event.pull_request.head.sha }}`) alongside secrets or write permissions allows arbitrary code execution with privileged credentials.
- **Least-privilege permissions and secrets**: Check for missing explicit `permissions:` blocks (which may inherit broad write defaults), overly broad `write-all` / `contents: write` / `id-token: write`, secrets echoed to logs or artifacts, and secrets passed into untrusted actions or fork PR steps.
- **Supply-chain integrity**: Watch for third-party actions referenced by mutable branch/tag names instead of commit SHAs in privileged workflows, unverified `curl | sh` downloads, and cache poisoning where untrusted PR jobs share cache keys with release/main jobs.
- **Execution and concurrency bugs**: Flag `concurrency.cancel-in-progress: true` on deploy/publish/migration workflows (risks partial deploys), `if: always()` running after cancellation when `!cancelled()` was intended, and missing `timeout-minutes` on long-running jobs.
