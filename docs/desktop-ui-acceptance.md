# 桌面 UI 改版验收记录（T16）

> [!NOTE]
> 本文记录的桌面界面已在后续重写中整体替换，文中的页面结构、测试用例与截图命令不再适用于当前 `internal/tray`。当前界面的截图命令见仓库根目录 `AGENTS.md` 的 Tray UI checks。

本记录为桌面 UI 改版系列 T00 至 T16 的历史交付验收快照，汇总交付索引及跨页回归、三语、主题、截图和验证命令的实际结果。设计基线为 [489bf5c](https://github.com/klarkxy/margo/commit/489bf5cfbef2cfce1f199a8df777a112296bf1ef)。

按 T00–T16 当期事项约定，#226（用有序审查规则替代分散的 PR 筛选）未纳入该系列交付范围；与其耦合的 A08、A10 脚本按当期已合入的仓库发现与路由范围行为核验。

## 任务索引

| 任务 | Issue | PR | 合并提交 | 主要验证 |
| --- | --- | --- | --- | --- |
| T00 视觉基线 | #213 | #232 | `bf781e99` | `TestUIBaselineFixtures`、`TestWorkbenchShots`、`TestZZShots` |
| T01 行、表单与状态组件 | #214 | #245 | `2d8b5be8` | `TestUIPrimitivesLongText`、`TestCfgFieldKeepsAccessibleLabel`、`TestAttemptPublicationVisibleMatchesRenderedLines` |
| T02 窗口、导航、状态与警告 | #215 | #249 | `533672eb` | `TestSectionNavigationRestoresTabsAndHonorsShortcuts`、`TestUIShellSingleNavigation`、`TestUIShellStatusWarningsAndServiceActions` |
| T03 待处理与全部 PR | #216 | #253 | `a1d61ff2` | `TestUIInboxListAndFilters`、`TestUIInboxMixedStates`、`TestAttentionItemsPrecedenceAndOrdering` |
| T04 PR 详情与意见层级 | #217 | #251 | `005458ba` | `TestUIFindingsVerdictAndScope`、`TestNarrowFindingKeepsLongPathAndActionWithinCard` |
| T05 发布预览、回执、丢弃与通知 | #218 | #250 | `ef9e3388` | `TestUIPublishDialogIdentityReconcileAndPosting`、`TestPublishPreviewActionsFitAtWideAndScaledCompactSizes`、`TestDraftDiscardUIRequiresSeparateConfirmation` |
| T06 运行队列、详情与手动审查 | #219 | #259 | `4538e6e1` | `TestUIRunsAndManualIsolation`、`TestJobDetailShowsDraftFindingsAndUsage`、`TestJobsClickAttemptOpensJobDetailCompact` |
| T07 首次启动与空状态 | #220 | #258 | `5a24578d` | `TestUIOnboardingSingleSurface`、`TestGuideSkipEachAndResumeWithoutWritingSettings`、`TestHeroAndSidebarDoNotDuplicateEmptyTitles` |
| T08 配置草稿与跨页操作栏 | #221 | #248 | `13f57dbc` | `TestUIConfigAcrossPages`、`TestUIConfigActionBarDoesNotCoverLastItem`、`TestConfigDraftRejectsStaleApplyAndRetainsInput` |
| T09 仓库清单与单仓编辑器 | #222 | #254 | `0e405982` | `TestUIInventoryNineRows`、`TestUIInventoryDeniedNoZero`、`TestUIInventoryNoticesAndEditorRoundTrip` |
| T10 自动发现、添加仓库与范围确认 | #223 | #257 | `6d84455b` | `TestUIRulesFieldOrigins`、`TestUIDiscoveryScopeAndRepair`、`TestDiscovery_T06ChooseEachField` |
| T11 默认模型与供应商连接 | #224 | #261 | `7996f127` | `TestUIModelsSingleEditor`、`TestModelSettingsProviderPaneRespondsToWindowWidth`、`TestProviderOnboardingRetryOnlyKey` |
| T12 模型池与路由规则 | #225 | #247 | `0057c508` | `TestModelPoolsUICreateReorderDefaultSetupAndInUseGuard`、`TestRouteBuilderOrderPreviewUsesSameSample`、`TestRunPreviewKeyboardAndLocales` |
| T13 审查默认值、调度额度与 PR 预览 | #227 | #260 | `6965bc5e` | `TestPRPreviewLiveSelectionAndLateRefresh`、`TestUIDefaultsPreviewOptIn`、`TestReviewLimitsAcrossTray` |
| T14 发布身份、自动发布与通用偏好 | #228 | #252 | `1a1ae34c` | `TestStopAutoPostReenableRequiresFreshConfirmation`、`TestUIAccountTruthfulStop`、`TestPrefsLoadSaveRoundTripAndDefaultSystem` |
| T15 用量概览与本机资源 | #229 | #255 | `b2aac884` | `TestUIUsageCoverageAndJump`、`TestTelemetryUsageScopeMixedOutcomes`、`TestTelemetryFreshnessStaleAndRecovery` |
| T16 跨页回归、三语与最终交付 | #230 | #262 | 本 PR 头提交 | `TestUIEndToEndNavigation`、`TestUIEndToEndAcceptance`、`TestUIEndToEndLocalesAndThemes`、`TestUIEndToEndNoSecretInLocalizedText` |

## 跨页验收脚本结果

18 条脚本均已有自动化断言覆盖，并随 `go test -count=1 ./internal/tray ./cmd/margo-tray` 通过。T16 新增的 `TestUIEndToEnd*` 用例补上设置、模型、仓库、PR 预览和返回的整链回归。

| 编号 | 观察重点 | 自动化用例 |
| --- | --- | --- |
| A01 | 跳过模型、保留草稿、重启重开引导且不写服务配置 | `TestGuideSkipEachAndResumeWithoutWritingSettings`、`TestGuideEscapingFreshInstallDoesNotCreatePrefs`、`TestUIOnboardingSingleSurface` |
| A02 | 同一 PR 只计一次且核对优先，权限告警直达目标仓库 | `TestAttentionItemsPrecedenceAndOrdering`、`TestAttentionAccessActionOpensFilteredRepositories`、`TestNavWorkbenchBadgeCountsOnlyActionableWork` |
| A03 | 示例 PR #154 取消一条、切换运行历史、返回与切换 PR 后保持 1/2 和 3 条总数 | `TestUIEndToEndAcceptance`、`TestReviewHistoryKeepsSelectionAndHidesDraftActions` |
| A04 | A 预览未返回时打开 B，确认只作用于当前草稿 | `TestPRPreviewLiveSelectionAndLateRefresh`、`TestTrayConfirmationStaysBoundToItsPreview`、`TestPublishUsesRenderedSnapshotAfterPreviewReplacement` |
| A05 | 回执与告警归原 PR，重启后核对意图不变成再次发布 | `TestPostWarningsBoundToPRAndClearedByNewPreview`、`TestPreviousReceiptStaysWithOriginalPR`、`TestPendingDraftReceiptIsVisibleAfterTrayRestart` |
| A06 | 关闭或过期 PR 的旧失败不进入待处理或批量重试 | `TestClosedPRSuppressesErrorBadgeRetryAllAndRerunButton`、`TestClosedReceiptReturnsToInboxWhenClosureNoLongerApplies`、`TestOldErrorOutOfScopeAndQueuedBadge` |
| A07 | 手填编号在源中断与候选反转时目标不漂移 | `TestManualNumberNeverRetargetAfterOutage`、`TestManualNumberRecoversSameAutoTargetAfterOutage`、`TestManualRepositorySelectionUsesOnlyDistinctNamedRepos` |
| A08 | 发现筛选、Fork 排除原因与覆盖撤回不留下空壳配置 | `TestDiscoveryStagedFilterAndKnownTotal`、`TestReposPageShowsEffectiveDiscoveredStateAndMaterializesExclude`、`TestMaxLinesUndoOnDiscoveredRepoDropsEmptyShell` |
| A09 | 全部被拒、部分成功与恢复后的提示清理 | `TestUIInventoryDeniedNoZero`、`TestDiscoveryIssuesDistinguishPendingScans`、`TestInitialDiscoveryErrorRemainsVisibleUntilRecovery` |
| A10 | 身份或清单版本变化后原范围确认失效 | `TestAutoPostConfirmation`、`TestRepoAutoPostConfirmationDialogAndScopeDetails`、`TestStopAutoPostRejectsChangedPolicyAndStaleActiveRevision` |
| A11 | 供应商切换与延迟响应不覆盖新选择，密钥失败只重试密钥 | `TestEnsureProviderModelsIgnoresStaleResponse`、`TestProviderOnboardingRetryOnlyKey`、`TestAddProviderWithKeySavesBeforeStoringKeyAndNeverRendersKey` |
| A12 | 嵌套斜杠模型 ID 精确回读，在用模型池保留删除约束 | `TestModelPickerWritesProviderQualifiedSlashModelID`、`TestModelPoolsUICreateReorderDefaultSetupAndInUseGuard`、`TestPoolsPageShowsInvalidDefaultModel` |
| A13 | 路由顺序调整后同一样例逐字段更新，角色未知不推断 | `TestRouteBuilderOrderPreviewUsesSameSample`、`TestRouteBuilderBotOrderPreview`、`TestRunPreviewRoleOnlyModelDoesNotInventFallback`、`TestRunPreviewMissingContextMasksOnlyAffectedFields` |
| A14 | 无效上限切页定位后单点聚焦，配置冲突保留输入 | `TestEditableLimitErrorsBlockApply`、`TestChangeBarLegacyLimitUndoAndLocateRole`、`TestConfigDraftRejectsStaleApplyAndRetainsInput` |
| A15 | 立即停止失败时不出现虚假“已停止”，再次开启重新确认 | `TestStopAutoPostDisablesRepoOptInsAndPreservesOptOuts`、`TestStopAutoPostFailureAndRetry`、`TestStopAutoPostIgnoresDelayedRead`、`TestStopAutoPostReenableRequiresFreshConfirmation` |
| A16 | 用量筛选回到普通入口，隐藏窗口不增加高频请求 | `TestHiddenRefreshSkipsMetricsAndConfigWhileWindowHidden`、`TestUIUsageCoverageAndJump`、`TestTelemetryFreshnessStaleAndRecovery` |
| A17 | 通知打开运行后列表移除该运行，缩放返回仍保留对象 | `TestJobDetailKeepsRunThatLeftAttemptsSnapshot`、`TestNotificationDeepLinksToExactObject`、`TestLeavingNotificationFocusRetainsPR` |
| A18 | 服务状态转换时动作不重复，底栏与真实状态一致 | `TestUIShellStatusWarningsAndServiceActions`、`TestDaemonHealthStatusState`、`TestViewFourStagePagesSubpagesAndThemes`、`TestProviderStatusRecoversAfterOfflineTransition`、`TestServiceVersionWarningDistinguishesLegacyAndUnreportedBuilds` |

## 三语、主题、焦点与安全核对

- 翻译 key：`TestStringsNotificationsAndIcon` 在运行时校验 zh、ja、en 三张表 key 数量一致且没有空值；各页新增词条通过 `strings*.go` 与 `*_strings.go` 的 `init` 注册，随包测试一起加载。
- 三语 × 深浅主题：新增 `TestUIEndToEndLocalesAndThemes` 遍历审查、运行、仓库、模型、用量、设置六个目的地，在 zh、en、ja 与浅色、深色共 36 组组合下核对导航与页面入口文案可见，并断言浅深主题内容一致、调色不同。
- 主题调用：`internal/tray` 中的颜色字面量集中在 `theme.go` 的语义 `palette`，其余视图经 `pal()` 取色。
- 焦点顺序与导航：`TestUIShellSingleNavigation` 校验 779/780、959/960 断点下唯一活动导航与方向键；`TestModelSettingsProviderPaneRespondsToWindowWidth`、`TestRunPreviewKeyboardAndLocales`、`TestSectionNavigationRestoresTabsAndHonorsShortcuts` 覆盖键盘路径与子页记忆；`TestUIEndToEndNavigation` 覆盖整链导航记忆与显式跳转。
- 密钥与副作用：`TestUIEndToEndNoSecretInLocalizedText` 在供应商已保存密钥时遍历所有目的地，确认渲染文本不含密钥；`TestUIEndToEndNavigation` 与 `TestUIEndToEndAcceptance` 断言模拟客户端没有发布、保存、重试、取消、探测或写入密钥的调用。
- README 导航描述：`README.md` 与 `docs/README.zh-CN.md` 中的 **Settings -> Publishing** / **设置 -> 发布** 与当前 `subPublish` 文案一致，无需修改。

## 截图核对

按 issue 命令渲染的截图覆盖以下必需文件：`review.png`、`light.png`、`compact.png`、`list.png`、`jobsDetail.png`、`discovery-f58.png`、`discovery-en.png`、`discovery-ja.png`、`providers.png`、`params.png`、`poll.png`、`publish.png`、`usage.png`、`resources.png`、`start.png`。尺寸核对结果：

- 1180 × 760：`review.png`、`light.png`、`jobsDetail.png`、`discovery-f58.png`、`providers.png`、`params.png`、`poll.png`、`publish.png`、`usage.png`、`resources.png`、`start.png`
- 480 × 750：`compact.png`
- 360 × 550：`list.png`
- 1280 × 2600 长表样例：`discovery-en.png`、`discovery-ja.png`

人工抽查了 `review.png`、`list.png`、`compact.png`、`discovery-ja.png`、`inventory-narrow-360x550.png`、`publish.png`、`usage.png`、`start.png`：导航、操作按钮与底栏均在窗口内，日文和英文文案显示完整，窄窗没有横向截断。其余截图由基线用例的边界断言（`baselineNoOverflow`、各响应式测试）覆盖。

## 远端 Windows 失败复现与稳定化

首轮 PR 的 Windows CI 在 `internal/tray` 报出 3 个失败，均已在本地定向复现并修复：

- `TestUIEndToEndLocalesAndThemes/zh/usage`：用量页“更新于 %s”来自 `panelFreshness.lastSuccess` 的 `time.Now()`，浅色与深色两次独立渲染跨秒时文本不同。现在测试把指标与性能面板的刷新时间固定到确定值，并显式断言该本地化时间文本可见，保留时间内容断言而不依赖运行时刻。同时 `TestUIEndToEndNoSecretInLocalizedText` 在创建模型前预置模拟密钥，避免初始化后写入共享 map 的时序问题。
- `TestUIRulesInlineNoticesAndPeopleDraftPreservation`：夹具用空 `fakeClient` 手工注入配置并把状态语言设为英文，打开人员模型选择器会触发 `ensureProviderModels` 的异步 `Refresh`，把状态语言重置为空并排入默认配置，导致点击过程中页面文案与布局变化、`@heavy` 按钮点击落空。现在夹具的模拟客户端返回同一语言与配置，异步刷新保持幂等。修复前在 `GOMAXPROCS=1` 下重复 200 次可复现失败，修复后重复 250 次通过。
- `TestNavigatingAwayFromFocusedCfgFieldKeepsDraft`：测试点击应用后等待首个 Redraw，仓库页的 provider 状态加载也会触发 Redraw，可能在保存完成前提前唤醒，渲染时尚未显示“更改已应用”。现在等待 `configSaveInFlight` 结束且保存调用计数为 1 后再检查状态（沿用 `7709a99` 对修复保存用例的稳定化方式）。修复前在 `GOMAXPROCS=1` 下重复 400 次出现大量失败，修复后重复 250 次通过。
- `TestUIEndToEndNavigation` 中“全部 PR”倒序列表首行的注释已明确为目标 PR #13。

## 验证命令与结果

在 Windows 原生环境、当前分支基于 `ef9e3388` 执行：

| 命令 | 结果 |
| --- | --- |
| `go test -count=1 ./internal/tray -run '^(TestViewRenderStates|TestSectionNavigationRestoresTabsAndHonorsShortcuts|TestWorkbenchSidebarRestoresDraggedWidthAfterResize|TestPublishPreviewActionsFitAtWideAndScaledCompactSizes|TestModelSettingsProviderPaneRespondsToWindowWidth|TestRunPreviewKeyboardAndLocales|TestUIEndToEnd.*)$'` | 通过 |
| `go test -count=1 ./internal/tray -list 'TestUIEndToEnd'` | 输出 `TestUIEndToEndNavigation`、`TestUIEndToEndAcceptance`、`TestUIEndToEndLocalesAndThemes`、`TestUIEndToEndNoSecretInLocalizedText` |
| `go test -count=3 ./internal/tray` | 通过（53.5s） |
| `GOMAXPROCS=1 go test -count=250 ./internal/tray -run '^TestUIRulesInlineNoticesAndPeopleDraftPreservation$'` | 通过 |
| `GOMAXPROCS=1 go test -count=250 ./internal/tray -run '^TestNavigatingAwayFromFocusedCfgFieldKeepsDraft$'` | 通过 |
| `GOMAXPROCS=1 go test -count=10 ./internal/tray -run '^TestUIEndToEndLocalesAndThemes$'` | 通过 |
| `go test -count=1 ./...` | 除 `internal/tools` 一个权限用例外全部包通过，`internal/tray` 通过（26.7s）；`internal/tools` 的 `TestSecureJoinBlocksSymlinkUnderUnicodeLowByteDir` 因本机 Windows 无创建符号链接权限失败（`A required privilege is not held by the client`），与本次改动无关 |
| `go vet ./internal/... ./cmd/margo/...` | 通过 |
| `GOOS=windows GOARCH=amd64 go vet ./internal/source/... ./cmd/margo-tray/...` | 通过 |
| `gofmt -l internal cmd` | 无输出 |
| `git diff --check` | 通过 |
| `MARGO_WORKBENCH_SHOTS=... MARGO_SHOTS=... go test ./internal/tray -run 'TestWorkbenchShots|TestZZShots'`（含各专项截图用例） | 通过，生成 280 张截图 |

## 未覆盖项与环境差异

- 真实 Windows 系统级交互：100%、125%、150%、200% DPI 缩放，窗口拖动与 Snap、最小化、隐藏后重新打开、系统菜单、托盘图标与通知、系统凭据库读写均未在真实桌面上验证；本次证据来自原生 MyGo 渲染的离屏测试与截图，不能替代系统级验证。
- Linux GTK 托盘相关行为未在本机验证。
- `go test -race` 未在本机执行：当前 Windows 环境 `CGO_ENABLED=0` 且未安装 gcc，Go 报 `-race requires cgo`；本次改动只涉及测试文件，未改动并发实现。项目 CI 的 Linux `check` 作业会执行 `go test -race -count=1 -covermode=atomic -coverprofile=coverage.out ./...`。
- 本机完整 `go test -count=1 ./...` 的 `internal/tools` 符号链接用例受本机权限限制失败，需由远端 Windows CI 复核完整矩阵。
- 所有验证使用模拟客户端与模拟数据，未向真实 GitHub 发起审查或发布。
