# P09 paired investigation results

**Keep PTC opt-in (default off).** All 128 committed live model samples ([seeded `samples.jsonl`](samples.jsonl), 56 samples; [autonomous `samples_autonomous.jsonl`](samples_autonomous.jsonl), 64 samples; [autonomous `grok-4.7` spot-check `samples_autonomous_grok_spotcheck.jsonl`](samples_autonomous_grok_spotcheck.jsonl), 8 samples), the offline evidence matrix, and the Windows and WSL Linux worker probes below were run on public `origin/master` commit `d458402b1948e88d0a2ce6685959a5d04de5e6e8` plus these evaluation updates.

In controlled seeded investigations where `run_code` executes multi-step scripts, PTC preserved defect recall and evidence reproducibility (`24/24` found and reproduced, `4/4` false claims withdrawn, `0` false positives) and filtered `50,684` internal host bytes inside the worker, yet used slightly more model turns (`57` vs `56`), uncached input tokens (`46,963` vs `40,835`, `+15.0%`), output tokens (`6,745` vs `6,183`, `+9.1%`), model-visible bytes (`33,609` vs `31,991`, `+5.1%`), total time (`169.4 s` vs `165.8 s`), and p95 latency (`13,568 ms` vs `12,939 ms`). Post-script native verification reads occurred in `16/20` script samples (`42` native read-back calls), offsetting worker filtering. In autonomous unseeded runs on the same repository under the production `prompts/ptc.md` instructions, `magpie/remote-magpie/group/deepseek-v4.1-flash` invoked `run_code` `0/32` times (and a 2-case `magpie/auto/grok-4.7` spot-check on `callers` and `middle` invoked `run_code` `0/4` times), preserving quality (`28/28` recall, `0` false positives, `0/4` false withdrawals on `recheck_valid`) while paying isolation probe overhead (`69-698 ms` in-test) without autonomous script execution. Keep native tools as the default path, retain `--ptc=false --fresh` for immediate rollback, and revisit default enablement only after larger unguided multi-file PR reviews show genuine autonomous `run_code` adoption, net token and tail-latency savings, and zero recall or withdrawal regressions.

## Design

Run on 2026-12-23, Go 1.27.4, Windows 10.0.26200 amd64 (and WSL Ubuntu Linux 6.6.114.1 amd64 for offline release checks), baseline `d458402b1948e88d0a2ce6685959a5d04de5e6e8` plus these P09 harness updates. Both arms include #310 (`61410ff0503fecc2778c0a8aca6b608ef136b17c`) with the same native scheduler, default output caps, and `read_result` pagination. Ground truth files ([`debits.jsonl`](../cases/ptc/debits.jsonl) for 7 seeded cases, [`debits_autonomous.jsonl`](../cases/ptc/debits_autonomous.jsonl) adding `recheck_valid` for 8 autonomous cases) and `debitRepo` define one synthetic staged Git snapshot. The repository contains only synthetic JavaScript source; no GitHub accounts or live PR writes are involved.

- **Arms**: `N` uses native tools only. `P` appends production `prompts/ptc.md` and `run_code` while keeping all native tools available.
- **Fixed parameters**: Same single-agent task prompt and JSON verdict instructions, `magpie/remote-magpie/group/deepseek-v4.1-flash` over OpenAI Chat, `effort: "low"`, serial execution (one sample at a time), 9 agent turns max, 64,000 cumulative token threshold, and 90 s timeout per sample.
- **Seeded protocol (`TestDebitInvestigation`)**: Supplies deterministic initial tool calls through the agent stream (native calls for `N`, `run_code` scripts for multi-step `P` cases, plus an injected `run_code` error and native fallback on `fallback`). Seeded calls consume no model generation tokens; the live model sees tool results, chooses follow-up calls, and emits the JSON verdict. `resume` stops at turn 1 (`MaxTurns=1`) and reopens the disk checkpoint.
- **Autonomous protocol (`TestDebitAutonomous`)**: Supplies zero seeded calls (`seeded=0`); the live model chooses every tool call from turn 1 (`native` vs `run_code`), paying full planning and generation cost. `resume` cancels after turn 1's checkpoint (including any PTC `store()` state) is persisted, reopens the disk checkpoint, and sums turn-1 plus resumed token usage. `recheck_valid` (`valid.js`, `charge(-4);`) adds a still-valid prior claim so answering `{"line":0}` is recorded explicitly as `FalseWithdrawal`.
- **Cache states and validity**: Two complete runs per protocol, each executing `N cold, P cold, P warm, N warm` per case (4 samples per case per arm). `Cold` uses a fresh Margo read cache; `warm` reuses that arm's read cache for that case. OS and provider prompt caches are not flushed, so a warm label does not guarantee a provider cache hit; raw provider usage (`uncached_input`, `cache_read`, `cache_write`, `output`) is recorded per sample. A valid sample completes without error and returns parseable JSON with a non-nil `line`. Reproduction requires exact head path, line number, and source line text. Wrong answers remain in the denominator.

## Live seeded results (`d458402b`, `samples.jsonl`)

Model: `magpie/remote-magpie/group/deepseek-v4.1-flash`. All `56/56` samples valid (`28 N`, `28 P`), `0` failed. Each entry is `N / P`, summed over four samples per arm except nearest-rank p95 latency in ms (with four observations per case, per-case p95 is the maximum; `All` p95 is the 27th of 28 samples). Reported cache writes were zero throughout. No monetary pricing is inferred.

| Case | Model turns | Uncached input | Cache read | Output | Total ms | p95 ms | Logical / Exec | Internal P bytes | Visible bytes |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| Single read | 6/7 | 4829/5544 | 6016/10240 | 349/573 | 12434/16863 | 4916/9120 | 6(6)/8(8) | 0 | 1966/2131 |
| Three callers | 13/11 | 8120/10080 | 28672/20864 | 1445/1865 | 39039/32736 | 12939/10801 | 18(17)/24(24) | 7772 | 10626/11464 |
| Grep hit 61 of 121 | 11/14 | 8155/12152 | 25344/32128 | 1106/2332 | 31882/43039 | 10676/13632 | 22(22)/24(24) | 40708 | 9378/14160 |
| Base vs head | 4/8 | 4124/5578 | 3072/11776 | 290/635 | 12663/24110 | 3831/6444 | 8(8)/9(9) | 1500 | 812/2401 |
| Checkpoint | 4/4 | 800/4748 | 0/3584 | 239/263 | 10640/12806 | 2942/3673 | 4(4)/8(8) | 704 | 304/1540 |
| Recheck | 4/4 | 2248/2556 | 4608/5376 | 247/169 | 10869/11206 | 3241/3627 | 4(4)/4(4) | 0 | 336/336 |
| Script fault | 14/9 | 12559/6305 | 29696/13568 | 2507/908 | 48274/28654 | 24016/13568 | 33(32)/13(13) | 0 | 8569/1577 |
| All | 56/57 | 40835/46963 | 97408/97536 | 6183/6745 | 165801/169414 | 12939/13568 | 95(93)/90(90) | 50684 | 31991/33609 |

- **Cold vs warm split (14 samples per cell)**: `N cold` used 32 turns, 33,339 uncached, 50,816 cache-read, 3,986 output, 95,655 ms; `N warm` used 24 turns, 7,496 uncached, 46,592 cache-read, 2,197 output, 70,146 ms. `P cold` used 28 turns, 32,080 uncached, 37,376 cache-read, 2,790 output, 84,198 ms; `P warm` used 29 turns, 14,883 uncached, 60,160 cache-read, 3,955 output, 85,216 ms.
- **Quality**: Both arms found and exactly reproduced `4/4` on each positive case (`24/24` overall), withdrew the false claim `4/4` on `recheck`, and had `0` false positives.
- **Tool calls, internal vs visible bytes, and read-back rate**: All 56 samples carry full execution and read-back counters. `N` made `95` logical calls (`93` executed; two invalid native calls failed schema validation before tool execution). `P` made `90` logical calls (`90` executed), including `24` scripts and `36` nested structured host calls (`12` callers, `12` grep, `8` delta, `4` resume) reading `50,684` internal JSON bytes before JS filtering. Exact repeated native calls or `read_result` (`Reread`) occurred in `0/28` samples per arm. Model-requested follow-up reads occurred in `11/28` `N` samples (`29` calls) vs `16/28` `P` samples (`40` calls). Among the `20` `P` samples that ran a script, `16/20` (`80%`) issued post-script native read-back calls (`42` calls total, including the `4` prescribed fallback reads), which accounts for why `P`'s total model-visible bytes (`33,609`) exceeded `N`'s (`31,991`) despite worker filtering.
- **Script errors and fallback**: All `4/24` script errors (`16.7%`) were injected in `fallback`, and `4/4` (`100%`) recovered via the prescribed native fallback (`4/28` `P` samples). Isolation probe overhead across the 28 `P` samples was `48,690` to `540,665` us (median `113,480` us).

## Live autonomous unseeded results (`d458402b`, `samples_autonomous.jsonl`)

Model: `magpie/remote-magpie/group/deepseek-v4.1-flash`. All `64/64` samples valid (`32 N`, `32 P`), `0` failed. Each entry is `N / P`, summed over four samples per arm except nearest-rank p95 latency in ms (`All` p95 is the 31st of 32 samples).

| Case | Model turns | Uncached input | Cache read | Output | Total ms | p95 ms | Logical / Exec | Scripts | Visible bytes |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| Single read | 13/13 | 3869/5401 | 20608/27264 | 954/1495 | 27431/30033 | 7606/10137 | 13(13)/20(20) | 0 | 3855/8001 |
| Three callers | 12/11 | 9018/5928 | 20480/23040 | 2913/1587 | 52493/29176 | 19282/9275 | 34(34)/18(18) | 0 | 10905/9934 |
| Grep hit 61 of 121 | 14/16 | 12429/8876 | 27648/39936 | 1642/2619 | 40126/50739 | 11205/14096 | 18(18)/24(24) | 0 | 22721/14076 |
| Base vs head | 12/9 | 5135/3404 | 16896/16384 | 1420/1155 | 37583/27088 | 12092/9881 | 15(15)/10(10) | 0 | 1842/2446 |
| Checkpoint | 18/14 | 13519/5993 | 33792/27136 | 2829/2092 | 58885/51809 | 28183/19131 | 38(37)/21(21) | 0 | 8479/5380 |
| Recheck (withdraw) | 10/8 | 3033/2615 | 14848/13312 | 1256/751 | 30995/23068 | 10613/6334 | 10(10)/6(6) | 0 | 589/494 |
| Recheck (keep valid) | 10/8 | 3242/6939 | 14848/8960 | 1701/861 | 36891/24429 | 11426/7015 | 12(12)/6(6) | 0 | 751/376 |
| Script fault | 15/15 | 11450/7905 | 26240/24832 | 3063/2020 | 51066/93778 | 17403/58190 | 39(38)/18(18) | 0 | 8339/4185 |
| All | 104/94 | 61695/47061 | 175360/180864 | 15778/12580 | 335470/330120 | 19282/19131 | 179(177)/123(123) | 0 | 57481/44892 |

- **Zero autonomous `run_code` adoption**: Under the production `prompts/ptc.md` guidance, `deepseek-v4.1-flash` chose native tools in `32/32` `P` samples (`0` scripts, `0` host calls, `0` internal bytes, `0` script errors, `0` fallbacks). A supplementary 2-case autonomous spot-check with `magpie/auto/grok-4.7` on the two largest filtering cases (`callers` and `middle`; 8 committed samples in [`samples_autonomous_grok_spotcheck.jsonl`](samples_autonomous_grok_spotcheck.jsonl): 4 `N`, 4 `P`, all `8/8` valid and `8/8` reproduced) likewise recorded `0/4` `run_code` calls. Because `scripts=0`, the lower turn/token totals on `P` in the autonomous table reflect stochastic model sampling variance and prompt wording rather than JavaScript worker execution and must not be attributed to PTC execution savings.
- **Cold vs warm split (16 samples per cell)**: `N cold` used 47 turns, 26,674 uncached, 72,192 cache-read, 6,220 output, 149,104 ms; `N warm` used 57 turns, 35,021 uncached, 103,168 cache-read, 9,558 output, 186,366 ms. `P cold` used 47 turns, 21,650 uncached, 89,088 cache-read, 6,176 output, 141,344 ms; `P warm` used 47 turns, 25,411 uncached, 91,776 cache-read, 6,404 output, 188,776 ms.
- **Quality and false-withdrawal risk**: Both arms found and reproduced `4/4` on all seven positive cases (`28/28` overall), withdrew the false claim `4/4` on `recheck`, retained the valid claim `4/4` on `recheck_valid` (`0/4` false withdrawals per arm), and produced `0` false positives. Exact repeated native calls or `read_result` occurred in `0/32` `N` samples and `1/32` `P` samples (`fallback` cold run 2). Later-turn native follow-up reads occurred in `24/32` `N` samples (`80` calls) and `18/32` `P` samples (`41` calls). Isolation probe overhead across the 32 `P` samples was `69,340` to `697,775` us (median `175,693` us).

## Delivery decision and unmeasured gaps

- **Decision**: Keep `ptc` off by default (opt-in experimental feature). Do not change default enablement.
- **Why**:
  1. When scripts actually run (seeded protocol), worker filtering does not yet translate into net turn, token, visible-byte, or latency savings because post-script native read-back (`16/20` script samples, `42` calls) and prompt/probe overhead exceed the bytes filtered on small-to-medium files.
  2. When left unguided (autonomous protocol), both tested models (`deepseek-v4.1-flash` and `grok-4.7` spot-check) relied exclusively on #310's native parallel reads and pagination (`0` `run_code` calls), so enabling PTC by default would add isolation-probe overhead and tool-catalog bytes without delivering autonomous script savings.
  3. Quality stayed clean across all 128 samples (`0` missed targets, `0` false positives, `0` false withdrawals), and offline isolation, cancellation, budget, and rollback checks pass on both Windows and Linux. Treat any future recall drop or false withdrawal as an independent blocker even if average cost decreases; keep `--ptc=false --fresh` for immediate rollback.
- **Explicitly unmeasured gaps (no estimates reported)**:
  - **Spontaneous script-generation cost, spontaneous JS error rate, and spontaneous error-recovery rate**: Unmeasured because autonomous models issued `0` `run_code` calls on this synthetic repository; measuring these requires a larger multi-file PR corpus where native reads hit pagination/context pressure enough to motivate autonomous scripting.
  - **Full multi-agent live PR review quality**: End-to-end multi-finding recall, precision, and false-withdrawal rates on real multi-file PRs remain unmeasured.
  - **Per-investigation worker memory under multi-call IPC and OS OOM stress**: Worker startup and peak memory below cover isolated `minimal` (`emit(true)`) and `filter121` (121-item JSON filter) probes; per-investigation worker peaks during live multi-call host IPC, OS OOM stress, and legacy checkpoint migration remain unmeasured.

## Reproduce

From the repository root with Git and Go, run offline replay and aggregate both committed sample archives ([seeded `samples.jsonl`](samples.jsonl) and [autonomous `samples_autonomous.jsonl`](samples_autonomous.jsonl)) with Python 3. Use the isolation prerequisites in the [README](../../README.md). A skipped isolation test does not validate PTC.

```sh
go test ./cmd/margo-eval -run TestCommittedCases -count=1
go test ./internal/review -run '^(TestDebitInvestigation|TestDebitAutonomousHarness|TestDeltaEvidence|TestPTC)' -count=1 -v
python eval/ptc/summarize.py
python eval/ptc/summarize.py --cases eval/cases/ptc/debits_autonomous.jsonl eval/ptc/samples_autonomous.jsonl
python -B -m unittest discover -s eval/ptc
```

To rerun the live seeded Windows protocol on the checked-out revision with a configured tool-capable provider, run in a fresh PowerShell 7 session. Both runs finish before aggregation. Each log must contain a complete matrix. Empty, diagnostic-only, incomplete or duplicate inputs fail validation. Complete runs with invalid samples print counts and CHECK rows before returning failure. Any failed native command also fails the recipe, even with valid logs. Only the live blocks use model quota. The helper resolves normal Margo provider settings outside the test process. No API key goes into logs or fixtures.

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

To rerun the live autonomous unseeded protocol (8 cases including `recheck_valid`) with the built client, and optionally the 2-case `grok-4.7` spot-check (`samples_autonomous_grok_spotcheck.jsonl`):

```powershell
$ErrorActionPreference='Stop'
$PSNativeCommandUseErrorActionPreference=$false
$runStatus = @()
foreach ($n in 1,2) {
  go test ./internal/review -run '^TestDebitAutonomous$' -v -count=1 -timeout 50m > ".p09/auto$n.txt"
  $runStatus += $LASTEXITCODE
}
python eval/ptc/summarize.py --cases eval/cases/ptc/debits_autonomous.jsonl .p09/auto1.txt .p09/auto2.txt
$summaryStatus = $LASTEXITCODE
Write-Output "auto1=$($runStatus[0]) auto2=$($runStatus[1]) summary=$summaryStatus"
if ($summaryStatus -or ($runStatus -ne 0)) { throw "inspect .p09/auto*.txt" }
# Optional 2-case grok-4.7 spot-check (8 samples across callers and middle):
$env:MARGO_DEBIT_MODEL='magpie/auto/grok-4.7'
go test ./internal/review -run '^TestDebitAutonomous/(callers|middle)$' -v -count=1 -timeout 10m > ".p09/auto-grok-spotcheck.txt"
```

## Current offline replay (`d458402b`)

Each platform (Windows amd64 and WSL Ubuntu Linux amd64) ran 28 cells (seven seeded cases, two arms, cold and warm) with a scripted terminal response, plus `TestDebitAutonomousHarness` (verifying autonomous checkpoint resume token summation, PTC state persistence, and `recheck_valid` false-withdrawal detection). All passed. The values below are per cell and matched across both platforms and cache states. The native arm has no structured host calls.

| Case | Top-level executions N/P | P host calls | P internal bytes | Visible bytes N/P |
|---|---:|---:|---:|---:|
| Single | 1/1 | 0 | 0 | 73/73 |
| Callers | 1/1 | 3 | 1943 | 2401/256 |
| Middle | 3/1 | 3 | 10177 | 2154/191 |
| Delta | 2/1 | 2 | 375 | 203/479 |
| Resume | 1/2 | 1 | 176 | 76/385 |
| Recheck | 1/1 | 0 | 0 | 84/84 |
| Fallback | 1/2 | 0 | 0 | 75/197 |

## Offline release checks and worker probes (`d458402b`)

Windows 10.0.26200 amd64 and WSL Ubuntu Linux 6.6.114.1 amd64 both passed `TestP09` and `TestReleaseWorker` against current `d458402b` and the #310 rollback binary `61410ff0503fecc2778c0a8aca6b608ef136b17c`. `TestP09` fetches two PRs from loopback GitHub fixtures with `gh.Client`, runs both `review --base ... --head ...` processes in parallel against a loopback model, verifies `run_code` delivery and disabled catalogs, then runs the #310 binary on the same first repository and configuration with `--fresh`. The isolated worker tests exercise two concurrent reviews, a busy third, cancellation during a host call, sibling success, script error, 300,000-byte output and infinite-loop limits, post-error recovery, and incompatible wire exit 1. Linux also passed automatic native fallback without `MARGO_PTC_CGROUP`.

Three separate runs per probe per platform (`minimal`: `emit(true)`; `filter121`: 121-item ledger JSON filter in `inputs`). Start includes isolation setup through process creation/resume; round trip ends at process exit. Windows uses Job Object peak process commit; Linux uses cgroup v2 `memory.peak` on native ext4 (`/tmp`; executing the same Linux binary from WSL DrvFs `/mnt/h` adds 9P filesystem overhead: `5.8-17.4 ms` start, `365-1292 ms` round trip, `19.4-20.4 MB` peak).

| Platform | Probe | Start us | Round trip us | Peak bytes |
|---|---|---|---|---|
| Windows | minimal | 19811, 20568, 19628 | 35602, 38881, 36803 | 50552832, 50548736, 50683904 |
| Windows | filter121 | 21137, 20531, 21453 | 38923, 41608, 39552 | 50692096, 50860032, 50819072 |
| Linux (ext4) | minimal | 703, 725, 719 | 9109, 7961, 8091 | 4165632, 4194304, 4509696 |
| Linux (ext4) | filter121 | 742, 935, 820 | 8919, 9750, 11742 | 4358144, 4718592, 4599808 |

PowerShell 7 from a clean checkout with #310 history, WSL, and systemd user delegation. Use a fresh shell separate from the live run. Check each native exit code. The transient service enables memory accounting only inside its own delegated subtree.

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
Remove-Item Env:GOOS
$wslRepo = (wsl wslpath -a ((Get-Location).Path -replace '\\','/')).Trim()
wsl -e systemd-run --user --wait --pipe --collect --working-directory="$wslRepo" -p Delegate=memory -p DelegateSubgroup=host sh -ec '
  d=/sys/fs/cgroup$(cut -d: -f3 /proc/self/cgroup)/..
  echo +memory > "$d/cgroup.subtree_control"
  tmp=$(mktemp -d /tmp/margo-p09-XXXXXX)
  trap "rm -rf \"$tmp\"" EXIT
  cp .p09/margo .p09/worker.test "$tmp/"
  chmod +x "$tmp/margo" "$tmp/worker.test"
  export MARGO_PTC_CGROUP=$d MARGO_PTC_BINARY="$tmp/margo" MARGO_PTC_OLD=$PWD/.p09/old-linux
  "$tmp/worker.test" -test.run "^(TestP09|TestReleaseWorker)$" -test.v
  (cd internal/review && ../../.p09/review.test -test.run "^(TestDebitInvestigation|TestDebitAutonomousHarness|TestDeltaEvidence|TestPTC)" -test.v)
  unset MARGO_PTC_CGROUP
  "$tmp/worker.test" -test.run "^TestP09$/fallback" -test.v'
```
