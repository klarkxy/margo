# PTC worker resource limits

Experimental `run_code` defaults to off. Set `"ptc": true` in the global configuration or pass `--ptc` to `margo review` or `margo pr`. Use `--ptc=false` for a native-only run. Remove the setting or save it as false before rolling back. Each review records its requested and effective mode and any isolation failure in `ptc.json`. All agents and model retries share a single probe and worker budget. If the probe fails, the catalog stays native. A later isolation failure leaves the catalog intact and directs the model to native reads.

`Review.Run` returns a result only after a clean protocol end and process exit. `Review.Stats()` snapshots cumulative usage, successes, script failures, cancellations, exhausted budgets, host failures, unavailable isolation and capacity rejections. `LastError` is a category or budget reason. The returned error carries the platform detail.

## Admission and memory

Two worker slots cover the whole service process, including startup and cleanup. Admission is immediate. On `ErrBusy` or `ErrIsolation` keep native tools available and report the reason. There is no waiting queue or automatic retry. On `ErrBudget` stop this invocation and respect remaining review quotas. Parent cancellation ends the work.

Each disposable worker has 256 MiB for the Go runtime, VM, snapshots and transient allocations. Two simultaneous workers therefore have a combined 512 MiB limit on the memory charged by their respective OS mechanisms. This is a planning allowance for small JSON workloads, not a measured peak or a service RSS cap. Budget host memory separately for tool implementations, JSON copies, protocol buffers and OS overhead. Each frame body has the existing 1 MiB limit. Host implementations must bound data at source and honor context cancellation.

* Windows starts suspended, assigns a private Job with a single active process, a process commit limit and kill-on-close, then resumes. This requires permission to assign the child to a Job, compatible enclosing Jobs and access to the suspend/resume API. The private completion port reports rejected allocations. A missing notification can leave a crash classified as a host failure.
* Linux requires a trusted, delegated cgroup v2 directory in `MARGO_PTC_CGROUP`, the memory controller enabled for children, writable `memory.max`, `memory.swap.max` and `cgroup.kill`, and `clone3` with `CLONE_INTO_CGROUP` allowed. Each child starts directly in a fresh leaf after readback of the hard limit and zero swap. The supervisor checks write access to `cgroup.kill` on the empty leaf before launch, kills the entire group on escalation and repeats the kill after worker exit. It retries removal for up to one second while tasks exit. `memory.events` supplies OOM counts. A service manager can delegate an empty parent with the service in a sibling subgroup. Ordinary reviews need no privilege escalation. Missing delegation, incompatible kernels and other unsupported platforms keep PTC unavailable.

## Time and accounting

The earlier of the parent deadline and 20 seconds covers startup and all phases. The worker gets 3 seconds cumulative wall time including pipe transfers and exit. Validation and host calls share a separate 15 seconds to allow slower reads. This leaves 2 seconds of startup headroom. Cancellation signals the host context and attempts a cancel frame, then closes input. An independent watchdog kills a surviving process after 150 ms, including when a pipe blocks. Cleanup waits for process exit and can extend past the work deadline. Cancellation observed at reap discards even a completed reply. A panic in validation or execution becomes `ErrHostPanic` and increments `HostErrors` without exposing the panic payload. Go cannot forcibly stop a callback. Four process-wide callback permits allow one stalled pair and one active pair. An uncooperative callback retains only its callback permit until it exits. Further calls fall back when these permits run out.

| Charged quantity | Invocation | Shared review |
| --- | ---: | ---: |
| Tool requests | 16 | 64 |
| Input, tool arguments and replies | 4 MiB | 16 MiB |
| IPC including lengths, headers and tool names | 6 MiB | 24 MiB |
| Serialized `state` snapshots | 128 KiB | 512 KiB |
| `done` payloads | 256 KiB | 1 MiB |

The review allows four full investigations across all agents. The data allowance fits sixteen 256 KiB reads including arguments within that allowance. Extra IPC space covers ordinary framing, state and output. Each admitted invocation reserves one additional 23-byte cancel frame outside both IPC quotas. The watchdog bounds this single cleanup attempt. Snapshots are charged on every write including overwrites. P03 accounts for `state` and `script_error` frames in the supervisor only. The probe has no persistent state or script evaluator. Future adapters must send snapshots before committing them. Accepted work stays charged on failure to bound retries. Rejected charges are atomic and consume no partial quota. A fresh review starts at zero.

## Verification

Run `go test -count=1 ./internal/ptcworker` on Windows or with the delegated Linux parent above. Set `MARGO_PTC_BINARY` to the absolute path of a freshly built margo executable for the release probe. For Linux race coverage run `go test -race -count=1 ./internal/ptcworker` in the same delegated environment. Without delegation the Linux process tests skip and `TestUnavailable` checks native fallback. Memory pressure runs only in the constrained re-exec child.
