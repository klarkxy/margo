# GitHub 故障恢复与 PR 调度验收文档（G01-G12）

> [!NOTE]
> 文中涉及 `internal/tray` 的测试用例与截图命令对应已被重写替换的旧版桌面界面，仅作历史记录；服务端行为部分仍然有效。

本文档汇总 GitHub 故障恢复系列（[#274](https://github.com/klarkxy/margo/issues/274) 至 [#285](https://github.com/klarkxy/margo/issues/285)）的处理顺序、状态归属、重启恢复、发布差异、退避参数、任务索引与离线实测结果。

上游仓库设置与条件解释（#263-#273）见[仓库配置验收索引](repo-settings-acceptance.md)。本系列聚焦运行期行为：沿用既有筛选语义，不依赖规则引擎改造；发现与核验不生成审查尝试记录；发布回执未知时沿用独立的核对（reconcile）流程。

## 一条 PR 的处理顺序

| 步骤 | 要回答的问题 | 失败或暂时无法回答时 | 主要模块 |
| --- | --- | --- | --- |
| 来源与仓库 | 这次应该读哪些仓库？ | 保留来源、身份、权限与最近有效快照，无法确认的范围暂缓 | `internal/watch/discovery.go`, `internal/watch/access.go` |
| PR 列表 | 哪些 PR 已出现或更新？ | 页不完整就顺延该仓库，禁止推断 PR 已关闭 | `internal/watch/pulls.go`, `internal/gh/pulls.go` |
| 单条核验 | 之前的 PR 是否真的关闭或换了提交？ | 用少量只读探测确认，未知仍待核验 | `internal/engine/poll.go`, `internal/watch/pulls.go` (`ProbePRs`) |
| 本地筛选 | 作者、请求关系、草稿及已有结果是否符合？ | 显示原因，配置或 PR 变化后重判 | `internal/policy/policy.go` (`Decide`) |
| 按需准备 | 即将轮到谁，需要补哪些 CI 或详情信息？ | 依据空闲槽和请求额度取少量候选，等待不记执行失败 | `internal/engine/check_window.go`, `internal/engine/read_plan.go`, `internal/engine/preflight.go` |
| 执行与恢复 | 当前 head 何时能真正开工？ | 共享故障顺延，真实尝试独立退避，恢复先试探再逐步放行 | `internal/engine/decide.go`, `internal/engine/attempt.go`, `internal/policy/github_read.go` |
| 批量重试 | 旧失败里哪些还需要重试？ | 只接受最新有效项，其余说明跳过原因；开启 `AutoPost` 时完成后可自动发布 | `internal/engine/batch.go`, `internal/engine/batch_preview.go`, `internal/engine/batch_queue.go`, `internal/engine/batch_schedule.go` |

## 状态归属

所有后台 GitHub 读取共享同一套节奏与准入控制，每个 PR 在任意时刻只有一个有效下一动作，未触发开工的等待不写入失败历史：

- **读取分类与节奏队列（`internal/gh`）**
  - `read_failure.go`：将读取错误归类为 `server`、`rate_limit`、`timeout`、`transport`、`permission`、`canceled`、`other`，提取最早可重试时间 `RetryAt`（尊重响应时间戳锚定的 `Retry-After` 与 `X-RateLimit-Reset`）。
  - `scheduler.go`（`ReadScheduler`）：按 `(host, identity)` 维护后台只读队列，默认串行（在途上限 1、相邻启动间隔 1s）。`ReadInteractive` 优先于常规轮转队列（`ReadPoll`、`ReadPrepare`、`ReadCI`），连续授予 4 次后向非空常规队列让出 1 次以防饥饿；`ReadFollowup` 仅在所有更高队列为空时运行。保留 `X-RateLimit-Remaining <= 10` 的主限流缓冲，并将二级限流冷却跨资源生效。
- **冷却与恢复探测（`internal/policy`）**
  - `github_read.go`（`GitHubReadGate`）：按 `(host, identity, repo, operation)` 维护仓库级冷却与跨仓共享冷却。1 分钟内连续 3 次跨至少 2 个仓库的 5xx 自动升级为共享冷却；到期后仅发放单一排他探测租约（`Probe`），需连续两次成功确认才解除冷却。`WithDiscoveryReads` 允许发现轮次借用同一排他槽位寻找新候选；只有与原故障相同操作的成功探测（`canConfirm`，或限流类冷却）才能确认恢复，身份验证或仓库枚举等其他读取不能替 `list_pulls` 解除共享冷却。
- **发现、扫描与单条核验（`internal/watch`）**
  - `discovery.go` / `discovery_state.go` / `pulls.go`：拆分 owner 仓库发现与开放 PR 列表扫描；`FetchAllPulls` 按 `(lastRound, LastAttemptAt, repo)` 公平轮转，并在挂载 `GitHubReadGate` 时串行派发；页不完整时保留先前可信 ETag 缓存，标记 `partial_*` 错误码与 `AutoHoldReason`（`scan_unverified`），禁止推断关闭；`ProbePRs` 单批上限 16，仅对缺失或存疑 PR 发起直读核验。
- **调度核心与持久化状态（`internal/engine` / `internal/state`）**
  - `engine.go` / `decide.go` / `read_plan.go`：单一事件循环（actor）持有内存态 PR 视图（`prs`）、统一决策（`policy.Decide` + `nextAction`）、单一定时器唤醒（`watchRead`）、受限 CI 预取窗口（`checkWindow`）与启动前详情预检（`preparing`）。
  - `current.go`（`RunStatus`）：独立于分页历史计算每个 PR 的当前运行态（`running`、`github`、`ci`、`verify`、`retry`、`candidate`、`done`、`failed`、`publish`、`filtered`、`unknown`）与 `NextAt`。
  - `state.Store` / `state.Book`：持久化追加日志（`EvStarted`、`EvFinished`、`EvPreflightFailed`、`EvPublished`）、每 PR 文档（手工/批量请求、草稿、取消 head、发布意图与未确认结束记录）及原子批量重试文件（`retry-<previewID>.json`）。
- **本地 API 与桌面端（`internal/api` / `internal/tray`）**
  - `internal/api/batch_retry.go` 与 `/api/status`、`/api/attempts` 提供分页历史、服务端批量预览/幂等提交/进度/停止与运行状态快照。
  - `margo-tray` 仅通过本地 API 读写服务状态，不直接访问 GitHub 或引擎内部状态。

## 重启恢复

1. **尝试日志重放**：`Engine.recoverStartup` 扫描追加日志，先重放 `Book.PendingAttemptFinishes()` 中已落盘的结束交接，再将仍未结束的 `EvStarted` 标记为 `interrupted`。未落盘或冲突的日志会进入 `recovery_failed` 只读保护，避免重复派发。
2. **中断续跑与启动节流**：`recoveredDecision` 保留被中断尝试的原 `Retry` 序号（仅真实完成的瞬时失败才消耗重试额度）；所有启动期恢复候选共享单一 `recoveryPlan`（间隔 1s 放行），防止重启瞬间形成突发流量；新提交的 head 或新请求不受历史积压拖累。
3. **预检失败与待核验恢复**：`EvPreflightFailed` 持久化单条失败事件以维持重试计数，但不伪造运行中记录、不消耗 watch 配额；重启前因 `pr_unverified` 或关闭拒绝导致的失败在恢复时自动标记 `verification_pending`，先核验再决策。
4. **批量重试与发布核对**：`restoreBatches` 恢复未完成的 `retry-<previewID>.json`，对已停止批次继续清理残留请求，对已有 `pendingReceipts` 仅刷盘不重复写 `SetRequest`；`Book.PendingIntents()` 经 `resumeReconciles` 接入读门控与 `5s / 15s / 30s` 退避核对远端状态，不盲目重发；延迟发布（`restoreDeferredPublications`）仅在原登录账号下恢复，切账号后拒绝跨账号发布。

## 手动与自动触发的发布差异

| 触发来源 | `policy.ShouldAutoPost` | 默认产物 | 远端写入行为 | 异常与中断处理 |
| --- | --- | --- | --- | --- |
| 自动巡检（`watch`） | 仓库有效 `AutoPost` 开启、非未核验/暂停/受阻/取消且无挂起复查时为 `true` | 草稿 + 自动发布 | 派发前通过本地状态与读门控校验资格（`allow(nil)`），实际发布前再通过实时 `GetPR` 复核权限、状态与 head，确认一致后创建远端发布意图 | GitHub 读冷却/限流/关停时转入 `PublicationDeferred`，同账号恢复后重试；无权限或 head 变更记录 `skipped`；回执未知走 `reconcilePending` |
| 手动触发（`manual`） | 恒为 `false`（`ReasonManualRequest`） | 仅本地草稿 | 不自动写入远端，需用户在托盘或 CLI 显式发布 | 取消/新 head 中止当前尝试；重启后由 `Book.Request` 恢复并受启动节流 |
| 批量重试（`batch_retry`） | 与 `watch` 一致（遵循有效 `AutoPost` 开关） | 草稿 + 自动发布（开启 `AutoPost` 时） | 有效 `AutoPost` 开启时自动发布，关闭时保留本地草稿 | 强制关闭 `Params.Fresh`；受 watch 配额、读冷却与 5s 节流约束；若目标 head 变更、已关闭、已成功、已取消或切账号则跳过并清理请求 |
| 显式复查（`recheck`） | 复用 `ShouldAutoPost(..., TriggerWatch)` | 单条回复草稿 | 仅满足自动发布条件且原线程未关闭、未被整篇审查接管时在原线程回复一次 | 线程关闭或被接管时标记 `skipped` |

## 退避参数与调优依据

| 参数 | 位置 | 默认值 / 曲线 | 调优依据 |
| --- | --- | --- | --- |
| 后台读取并发与间隔 | `internal/gh/scheduler.go` | 并发 `1`，最小启动间隔 `1s` | 在 20 仓高负载下把后台读取速率稳定在 <= 1 req/s，避免触发 GitHub 二级限流，同时不影响 3 个本地模型槽并行执行 |
| 主限流预留 | `internal/gh/scheduler.go`, `internal/watch/pulls.go` | `X-RateLimit-Remaining <= 10` 时停止新开后台读取直至 `Reset` | 保留余量给用户交互与发布核对，且仅在剩余额度真正见底或明确返回限流时触发，不在 503 期间误报主限流 |
| 二级限流兜底退避 | `internal/gh/scheduler.go` | 优先遵循 `Retry-After`；缺失时 `1m -> 2m -> 4m -> 8m -> 15m` 上限 | 遵守服务端窗口并跨 REST/GraphQL 共享阻塞，防止并发探测延长封禁 |
| 5xx 冷却与共享升级 | `internal/policy/github_read.go` | `1m -> 2m -> 4m -> 8m -> 15m`（最多 +20% 抖动）；1m 内跨 >= 2 仓连续 3 次 5xx 升级共享冷却；2 次探测成功解除；过期 1h 清理 | 18 仓连续 10 分钟 503 仅产生 3 次初始 + 3 次探测（共 6 次列表请求），避免按仓数或 248 积压放大失败风暴；双次确认防止半恢复抖动 |
| 轮询与分页超时 | `internal/watch/watch.go` | `roundBudget=90s`, `probeReserve=15s`, `pullTimeout=30s`, `readTimeout=15s`, `repoPageTimeout=30s`, `sourceRetryInterval=1m`, `blockedAccessInterval=1m` | 容纳首个列表页 21.8s 等慢仓正常完成，同时为访问检查与尾仓留出预算，慢页超时只顺延单仓 |
| 单条核验批量上限 | `internal/watch/pulls.go` | `maxPRProbeBatch=16` | 限制单轮缺失 PR 的直读探测上限，防止异常空列表或大批变更瞬时打满配额 |
| 审查与核验指数退避 | `internal/policy/policy.go` | `MaxRetries=3`，间隔 `1m -> 2m -> 4m` | 覆盖短时模型或 GitHub 抖动，3 次耗尽后转入终态失败交由批量重试或人工决策 |
| CI 预取窗口与重查 | `internal/engine/check_window.go`, `internal/policy/policy.go` | 新鲜槽 `freeSlots + 1` + 重查槽 `1`；失败/未知 CI 从 `CheckInterval` 倍增至 `1h`，24h 停止；`ChecksPendingLimit=30m` | 发现 248 候选后仅按可执行容量预取约 5 个 head 的 CI，避免集中请求；pending 超过 30m 放行以免永久卡死 |
| 批量重试节流与预览有效期 | `internal/engine/batch_schedule.go`, `internal/engine/batch.go` | 间隔 `batchStartInterval=5s`，预览有效期 `10m`，同时最多 1 个批量预检在途 | 327 条历史积压恢复按 5s 匀速派发并与正常巡检交替，不抢占在途审查，不触发远端限流 |
| 发布核对退避 | `internal/engine/run.go` | `5s -> 15s -> 30s`，遇 `ErrReadHeld` 或限流重入队 | 快速确认短时网络断开后的远端回执，受读门控保护不与故障恢复争抢配额 |

## 任务索引（G01-G12）

| 编号 | Issue | 内容摘要 | 实现 PR | 验证状态 |
| --- | --- | --- | --- | --- |
| G01 | [#274](https://github.com/klarkxy/margo/issues/274) | 区分 GitHub 暂时不可用、限流与单次读取超时，传递最早重试时间 | [#286](https://github.com/klarkxy/margo/pull/286) | 已合入，离线单测通过 |
| G02 | [#275](https://github.com/klarkxy/margo/issues/275) | 后台 GitHub 读取共用低速队列，默认串行并遵守主次限流 | [#295](https://github.com/klarkxy/margo/pull/295) | 已合入，离线单测通过 |
| G03 | [#276](https://github.com/klarkxy/margo/issues/276) | GitHub 5xx 仓库级与跨仓退避及单次恢复探测 | [#294](https://github.com/klarkxy/margo/pull/294) | 已合入，离线单测通过 |
| G04 | [#277](https://github.com/klarkxy/margo/issues/277) | 统一 PR 发现、再探测、排队与重试的调度决策与唤醒 | [#300](https://github.com/klarkxy/margo/pull/300) | 已合入，离线单测通过 |
| G05 | [#278](https://github.com/klarkxy/margo/issues/278) | 分开仓库发现与开放 PR 扫描，慢页和失败仓库单独顺延 | [#308](https://github.com/klarkxy/margo/pull/308), [#348](https://github.com/klarkxy/margo/pull/348) | 已合入，含 `synctest` 慢页回归 |
| G06 | [#279](https://github.com/klarkxy/margo/issues/279) | PR 再探测只核实缺失或存疑状态，失败退避且不触发整仓补查 | [#309](https://github.com/klarkxy/margo/pull/309) | 已合入，离线单测通过 |
| G07 | [#280](https://github.com/klarkxy/margo/issues/280) | 按空闲审查槽和少量候选预取 CI，避免集中请求 | [#307](https://github.com/klarkxy/margo/pull/307) | 已合入，离线单测通过 |
| G08 | [#281](https://github.com/klarkxy/margo/issues/281) | 审查启动前拦住 GitHub 故障，原任务顺延并自动恢复 | [#306](https://github.com/klarkxy/margo/pull/306), [#349](https://github.com/klarkxy/margo/pull/349) | 已合入，含切账号恢复保护 |
| G09 | [#282](https://github.com/klarkxy/margo/issues/282) | 批量重试服务端筛选、预览、幂等提交与限速执行 | [#346](https://github.com/klarkxy/margo/pull/346) | 已合入，API/引擎离线单测通过 |
| G10 | [#283](https://github.com/klarkxy/margo/issues/283) | 运行页多选与按条件批量重试，统一全部重试入口 | [#353](https://github.com/klarkxy/margo/pull/353) | 已合入，含三语、选择/回执单测与截图回归 |
| G11 | [#284](https://github.com/klarkxy/margo/issues/284) | 运行页区分发现、待核验、等待重试与最终失败，展示下一步与时间 | [#347](https://github.com/klarkxy/margo/pull/347) | 已合入，含三语与截图回归 |
| G12 | [#285](https://github.com/klarkxy/margo/issues/285) | PR 发现、再探测与重试全流程离线验收及开发文档 | 本 PR | `TestPRDiscoveryProbeAndRetryLifecycle` 全量通过 |

## 基线对照与实测指标

对照代码基线 `334c409`（缺少共享只读队列、5xx 冷却门控、受限 CI 预取、启动前预检与服务端幂等批量重试）与 G12 合入后在 `TestPRDiscoveryProbeAndRetryLifecycle`（虚拟时钟 `testing/synctest`、脚本化内存 GitHub 传输层、每个 PR 占用审查槽 10 分钟虚拟时间）下的同一工作负载对比：

| 验收场景 | 基线 `334c409` 行为特征 | G12 实测指标（`TestPRDiscoveryProbeAndRetryLifecycle`） |
| --- | --- | --- |
| 1. 正常高负载（20 仓、321 开放 PR、248 候选、3 槽） | 列表扫描最多 8 并发无节流；发现 248 候选后可能集中查询大量 CI；大仓易压制小仓 | `peak_in_flight=1`，`min_spacing=1s`，`peak_slots=3`；首波 CI 仅预取 `5` 个 head（3 轮后累计 `14` 个，远低于 248）；3 轮完成 `9` 份草稿覆盖 `9` 个不同仓库无饥饿；失败历史 `0` 条；远端写入 `0` 次 |
| 2a. 列表 503 故障（18 仓连续 10 分钟 503，余量 4990） | 每轮向 18 个仓库发请求并记录大量重复错误，无跨仓共享冷却 | 仅发 `3` 次初始失败即升级共享冷却，10 分钟内共 `6` 次 `list_pulls`（3 初始 + 3 受控单次探测）；尝试失败历史 `0` 条；不误报主限流；恢复后 18 仓全量 `success` 并自动开跑 |
| 2b. 仅详情 503（248 积压 + 1 健康仓，10 分钟） | 直接启动审查并批量在准备阶段写入失败历史，按积压长度增长 | `o/bad` 10 分钟内仅 `5` 次 `get_pr`（含健康仓 1 次）、`1` 条预检失败记录，健康仓正常产出草稿；跨仓 6 仓详情 503 在 3 次失败后升级共享冷却并在恢复后全部 `6/6` 完成 |
| 3. 慢页与恢复（21.8s 首页、中间页 503、未知 PR、单仓 403、二级限流、重启/取消/旧 head/切账号） | 慢页易拖垮整轮或反复重扫；缺失 PR 易误判关闭；无二级限流跨资源冷却与切账号丢弃保护 | 21.8s 首页成功完成（`Queue=3s, HTTP=21.8s, Pages=4`）；中间页 503 仅 `partial_http_503` 顺延单仓不误关 PR；未知 PR 3 次直读探测（退避后确认关闭、0 审查记录）；单仓 403 仅阻断本仓；二级限流严格等待 `Retry-After=120s` 后自动恢复；重启恢复 `2` 条 `interrupted`、取消 PR 不重放、旧 head 与旧账号在途读取均被丢弃 |
| 4. 批量恢复（327 条混合历史跨 7 页、二次确认、在途保护） | 仅能逐条或整页盲目重试，无跨页去重、幂等提交、在途保护与远端零写入保障 | 跨 7 页预览命中 `322` 条失败/发布失败归并 `32` 个 PR（`12` 可重试、`3` 待核验、`17` 跳过）；二次确认幂等返回同一 `RequestID` 且冲突返回 `ErrBatchConflict`；动态头变更与关闭项自动跳过；精准执行 `12` 个存活项；原运行中 PR #32 未被抢占并正常完成；`writes=0`, `publishes=0`（即便开启 `AutoPost`） |

## 复现与验证命令

在仓库根目录执行（全部使用离线样例、可控虚拟时钟与内存/本地 HTTP 替身，不向真实 GitHub 发送请求）：

```sh
go test ./internal/engine -run '^TestPRDiscoveryProbeAndRetryLifecycle$' -count=1 -v
go test -race ./internal/engine ./internal/watch ./internal/gh ./internal/policy ./internal/api ./internal/tray -count=1
go test ./...
shots=$(mktemp -d)
MARGO_WORKBENCH_SHOTS="$shots" MARGO_SHOTS="$shots" go test ./internal/tray -run 'TestWorkbenchShots|TestZZShots|TestBatchRetryShots' -count=1
```

## 平台覆盖与未覆盖项说明

- 本机 Windows 环境无 CGO/GCC 工具链，无法本地执行 `go test -race`，由仓库 GitHub Actions Linux CI（`Go checks` 任务：`go test -race -count=1 ./...`）覆盖全部竞态检测。
- 本机 Windows 非提权会话无符号链接创建权限，全量 `go test ./...` 中无关用例 `internal/tools.TestSecureJoinBlocksSymlinkUnderUnicodeLowByteDir` 因 `A required privilege is not held by the client` 失败，其余所有包（含 `internal/engine`、`internal/watch`、`internal/gh`、`internal/policy`、`internal/api`、`internal/tray`、`cmd/...`）全部通过；该用例在 GitHub Actions `Go checks`（Linux）与 `Go tests (Windows)` CI 中验证。
- 桌面端 1164 x 751 与 480 x 750 原生截图（`TestWorkbenchShots`、`TestZZShots`、`TestBatchRetryShots`）已在 Windows 环境实测渲染并核对，运行页状态区分（等待 GitHub 恢复 / 等待 CI / 待核验 / 等待任务重试 / 候选 / 已完成）与批量重试预览/回执页排版无截断或遮挡；macOS / Linux 桌面 GUI 渲染未在本机实测。
