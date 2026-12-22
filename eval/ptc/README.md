# P09 paired investigation results

**Keep PTC opt-in.** The 56 model samples in this report and in `samples.jsonl` are historical measurements from pre-merge P08 `047faa53`. This local historical baseline is unavailable from the public remote. The committed samples support independent recomputation of the tables. Public commits alone cannot reconstruct the original model run. The release checks and worker probes below were rerun on merged master `c433b920e7bdd18a507cf7c3ecd37455576ddc40` plus the P09 tests. Current model quality, provider tokens and model latency remain unmeasured.

In this small controlled workload it preserved the expected evidence but required more turns, input, output and wall time. Keep native reads for small tasks. Next, try narrower calls that emit exact paths and line ranges and measure how often the model verifies them again. Expand the trial only after independently repeated, unguided reviews show lower cost without worse tail latency, recall or withdrawals. Default enablement needs a separate decision.

## Design

Run on 2026-12-22, Go 1.27.4, Windows amd64, P08 `047faa5381cef7d772b837cef5e1ebc599af0837` plus these evaluation files. Both arms include #310 `61410ff0503fecc2778c0a8aca6b608ef136b17c`. Same native scheduler, default output caps and pagination. [Ground truth](../cases/ptc/debits.jsonl) and `debitRepo` define one synthetic staged Git snapshot. The repository contains only synthetic source. No GitHub accounts or publishing steps are involved.

N uses native tools. P adds the production `ptc.md` and `run_code`, retaining native tools. Same single-agent task and JSON verdict instructions, `magpie/remote-magpie/group/deepseek-v4.1-flash` over OpenAI Chat, low effort, one sample at a time, 9 agent turns including seeded actions, 64,000 cumulative token threshold and 90 s per sample. The fixture supplies initial tool calls through the agent stream to control the investigation path. The real model sees their results, can make further calls and decides the verdict. Seed actions cost no generation tokens. This measures investigation and follow-up, not autonomous planning, script generation cost or full PR review quality. Recheck is one prior claim in the prompt. Resume stops at the first turn limit and reopens the disk checkpoint.

Two runs, each N cold, P cold, P warm, N warm per case. Cold means a new Margo read cache, warm reuses that arm's cache for that case. OS and provider caches were not flushed. A warm label does not guarantee a hit. Raw provider usage is recorded independently. All 56 model samples valid, 0 failed. A separate setup run failed before provider dispatch on all 28 attempts due to isolated test configuration and is excluded. A valid sample requires completed execution and a parseable verdict with a line number. Wrong answers stay in the denominator. Reproduction requires exact head path, line and source text. Each positive has one target. A wrong nonzero answer counts as a false positive and misses the target.

## Historical model results (047faa53)

Each entry is N / P, summed over four samples per arm except nearest-rank p95 in ms. With four observations the per-case p95 is the maximum. Input separates uncached and cache-read tokens. Reported cache writes were zero throughout. No pricing or monetary savings inferred.

| Case | Model turns | Uncached input | Cache read | Output | Total ms | p95 ms | Logical calls | Internal P bytes | Visible bytes |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| Single read | 4/4 | 1908/2200 | 3840/4608 | 123/201 | 5500/5855 | 1791/2069 | 4/4 | 0 | 292/292 |
| Three callers | 11/12 | 4847/9193 | 23552/21248 | 1004/1509 | 16048/19008 | 7986/5371 | 20/24 | 7772 | 10695/11471 |
| Grep hit 61 of 121 | 10/15 | 4893/9523 | 22528/32000 | 786/2039 | 15116/25301 | 4335/8576 | 19/25 | 40708 | 9204/12359 |
| Base vs head | 4/8 | 1964/2119 | 4224/13312 | 216/747 | 5629/12171 | 1748/3445 | 8/10 | 1500 | 812/2510 |
| Checkpoint | 4/5 | 800/1134 | 0/8192 | 283/300 | 5894/8014 | 1906/2982 | 4/9 | 704 | 304/1616 |
| Recheck | 4/4 | 856/892 | 4992/6016 | 134/153 | 5679/5689 | 1677/1576 | 4/4 | 0 | 336/336 |
| Script fault | 9/6 | 3032/1433 | 15232/9472 | 749/556 | 11760/8335 | 5360/2826 | 13/11 | 0 | 4504/693 |
| All | 46/54 | 18300/26494 | 74368/94848 | 3295/5505 | 65626/84373 | 5360/6238 | 72/87 | 50684 | 26147/29277 |

- Both arms found and reproduced 4/4 on each positive case, 24/24 overall. Both withdrew the false claim 4/4. Zero false positives or missed targets. No erroneous withdrawal observed. There was no separate still-valid prior finding to estimate false withdrawal risk. Treat any future critical miss or erroneous withdrawal as a separate blocker even if average cost falls. Disable with `--ptc=false --fresh`.
- Logical calls count native and script requests, including seeds. P made 24 script calls and 36 actual structured host calls (12 callers, 12 grep, 8 delta, 4 resume). Internal bytes count only those JSON replies, before filtering. Visible bytes count tool results once, including native verification, metadata and errors. Neither measures disk traffic or repeated prompt transmission.
- Run 2 added `perf.Job` and follow-up counters. Top-level executions were 36/38 for 36/38 logical requests, plus 0/18 nested host calls. Model-requested follow-up file or result reads occurred in 6/14 and 7/14 samples (11/15 calls). Run 1 lacks these two counters. Exact repeated native arguments or `read_result` occurred in 0/28 samples per arm across both runs. A narrower verification can count as a follow-up without repeating identical arguments.
- All 4/24 script errors were injected. All 4/4 had a prescribed native fallback (4/28 P samples). N has no script denominator. This tests recoverability, not spontaneous error or recovery probability. The fault case's shorter P time includes variable follow-up decisions in N.
- Most added time came from grep and delta. Filtering reduced what crossed from the worker relative to its internal reads, yet the model-visible total increased. Additional verification turns and the larger tool catalog are plausible contributors. Total time includes probing, helper launches and network latency, excludes repository setup. The model alias and provider caching may vary between runs.

## Reproduce

From the repository root with Git and Go, run offline replay and aggregate the [recorded samples](samples.jsonl) with Python 3. Use the isolation prerequisites in the [README](../../README.md). A skipped isolation test does not validate PTC.

```sh
go test ./cmd/margo-eval -run TestCommittedCases -count=1
go test ./internal/review -run '^(TestDebitInvestigation|TestPTC)' -count=1 -v
python eval/ptc/summarize.py
python -B -m unittest discover -s eval/ptc
```

To run the same live Windows protocol on the checked-out revision with a configured tool-capable provider, run in a fresh PowerShell 7 session. Both runs finish before aggregation. Each log must contain a complete matrix. Empty, diagnostic-only, incomplete or duplicate inputs fail validation. Complete runs with invalid samples print counts and CHECK rows before returning failure. Any failed native command also fails the recipe, even with valid logs. Only this block uses model quota. The helper resolves normal Margo provider settings outside the test process. No API key goes into logs or fixtures.

```powershell
$ErrorActionPreference='Stop'
$PSNativeCommandUseErrorActionPreference=$false
go build -o .p09/client.exe ./eval/ptc
if ($LASTEXITCODE) { throw "client build failed ($LASTEXITCODE)" }
$env:MARGO_DEBIT_CLIENT=(Resolve-Path .p09/client.exe).Path
$env:MARGO_DEBIT_APPDATA=$env:APPDATA
$env:MARGO_DEBIT_MODEL='magpie/remote-magpie/group/deepseek-v4.1-flash'
$runStatus = @()
foreach ($n in 1,2) {
  go test ./internal/review -run '^TestDebitInvestigation$' -v -count=1 -timeout 50m > ".p09/run$n.txt"
  $runStatus += $LASTEXITCODE
}
python eval/ptc/summarize.py .p09/run1.txt .p09/run2.txt
$summaryStatus = $LASTEXITCODE
Write-Output "run1=$($runStatus[0]) run2=$($runStatus[1]) summary=$summaryStatus"
if ($summaryStatus -or ($runStatus -ne 0)) { throw "inspect .p09/run*.txt" }
```

## Current offline replay (c433b920)

Each platform ran 28 cells (seven cases, two arms, cold and warm) with a scripted terminal response. All passed the evidence and execution checks. These checks demonstrate delivery to the agent transcript. They do not grade a model. The values below are per cell and matched across both platforms and cache states. The native arm has no structured host calls. On this revision `perf.Job` counts native executions, so the harness also counts actual script executor entries, excluding the isolation probe. The scripted requests all executed once.

| Case | Top-level executions N/P | P host calls | P internal bytes | Visible bytes N/P |
|---|---:|---:|---:|---:|
| Single | 1/1 | 0 | 0 | 73/73 |
| Callers | 1/1 | 3 | 1943 | 2401/256 |
| Middle | 3/1 | 3 | 10177 | 2154/191 |
| Delta | 2/1 | 2 | 375 | 203/479 |
| Resume | 1/2 | 1 | 176 | 76/385 |
| Recheck | 1/1 | 0 | 0 | 84/84 |
| Fallback | 1/2 | 0 | 0 | 75/197 |

The middle-page filter and caller filter reduced initial visible bytes. Base/head and checkpoint scripts increased them. A scripted fallback followed every injected error. These observations alone cannot predict how much evidence a model will request again.

## Offline release checks (c433b920)

Windows 10.0.26200 amd64 and WSL Ubuntu Linux 6.6.114.1 amd64 both passed. `TestP09` gets two PRs from loopback GitHub fixtures with `gh.Client`, runs both `review --base ... --head ...` processes in parallel against a loopback model, checks script delivery and disabled catalogs, then runs the #310 binary on the same first repository and configuration with `--fresh`. This covers snapshot review, not the remote PR queue. `MARGO_PTC_OLD` must be set for actual rollback. The isolated worker tests exercise two concurrent reviews, a busy third, cancellation during a host call, sibling success, script error, 300,000-byte output and infinite-loop limits, post-error recovery and incompatible wire exit 1. Linux also passed automatic native fallback with no delegation. No real PR was reviewed. No OS OOM stress or legacy checkpoint migration was measured.

Three separate `emit(true)` probes per platform. Start includes isolation setup through process creation/resume. Round trip ends at process exit. Windows uses Job Object peak process commit, Linux uses cgroup `memory.peak`. These are different accounting systems and probe-only measurements. Per-investigation worker peaks remain unmeasured.

| Platform | Start µs | Round trip µs | Peak bytes |
|---|---|---|---|
| Windows | 18885, 19575, 20678 | 47417, 44993, 48896 | 50544640, 50544640, 50536448 |
| Linux | 2377, 2158, 2052 | 85594, 80881, 84170 | 17276928, 17448960, 17596416 |

PowerShell 7 from a clean checkout with #310 history, WSL and systemd user delegation. Use a fresh shell separate from the live run. Check each native exit code. The transient service enables memory accounting only inside its own delegated subtree.

```powershell
$PSNativeCommandUseErrorActionPreference=$true
$ErrorActionPreference='Stop'
New-Item -ItemType Directory -Force .p09/old | Out-Null
git archive --format=tar -o .p09/old.tar 61410ff0503fecc2778c0a8aca6b608ef136b17c
tar -xf .p09/old.tar -C .p09/old
go build -o .p09/margo.exe ./cmd/margo
go build -C .p09/old -o ../old.exe ./cmd/margo
$env:MARGO_PTC_BINARY=(Resolve-Path .p09/margo.exe).Path
$env:MARGO_PTC_OLD=(Resolve-Path .p09/old.exe).Path
go test ./internal/ptcworker -run '^(TestP09|TestReleaseWorker)$' -count=1 -v
$env:GOOS='linux'
go build -o .p09/margo ./cmd/margo
go build -C .p09/old -o ../old-linux ./cmd/margo
go test -c -o .p09/worker.test ./internal/ptcworker
go test -c -o .p09/review.test ./internal/review
wsl -e systemd-run --user --wait --pipe --collect --working-directory="$(wsl wslpath -a .)" -p Delegate=memory -p DelegateSubgroup=host sh -ec '
  d=/sys/fs/cgroup$(cut -d: -f3 /proc/self/cgroup)/..
  echo +memory > "$d/cgroup.subtree_control"
  export MARGO_PTC_CGROUP=$d MARGO_PTC_BINARY=$PWD/.p09/margo MARGO_PTC_OLD=$PWD/.p09/old-linux
  .p09/worker.test -test.run "^(TestP09|TestReleaseWorker)$" -test.v
  (cd internal/review && ../../.p09/review.test -test.run "^(TestDebitInvestigation|TestPTC)" -test.v)
  unset MARGO_PTC_CGROUP
  .p09/worker.test -test.run "^TestP09$/fallback" -test.v'
```
