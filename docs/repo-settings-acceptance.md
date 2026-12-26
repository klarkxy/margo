# 仓库配置验收索引

> [!NOTE]
> 文中涉及托盘界面的操作步骤、`internal/tray` 测试用例与截图命令对应已被重写替换的旧版桌面界面，仅作历史记录；服务端行为部分仍然有效。

本文档汇总仓库设置系列 R01–R11 的交付索引、手动操作样例与离线复现步骤。

## 操作示例：在托盘中单独监控一个外部仓库

1. 打开 **仓库 > 自动发现**，查看来源名单。假设登录账号是 `reviewer`，来源是 `team`，保留这份名单即可，无需添加 `outside`。
2. 打开 **仓库列表 > 添加仓库**，输入 `outside/project`，选择 **始终监控**。在仓库详情里选择 **仅存本地草稿**，再应用更改。以后切换全局自动发布或恢复审查参数，都会保留该仓库的发布选择。
3. 试着改选 **跟随自动发现**，查看选项下方的说明。该仓库会退出监控。在应用前撤回这项修改，即可保留 **始终监控**。

在 **自动审查范围** 中，PR 需同时满足账号关系和作者角色两个条件。即使选择 **不限关系**，角色为 `CONTRIBUTOR` 的外部贡献者仍在默认角色名单之外。扩大角色名单会影响所有监控仓库。在 **高级 · 例外规则** 中试算模型只会展示参数，不改变初筛资格。

预览中的开放 PR 总数包含可能未通过初筛的 PR，不能直接当作待审数；写权限未知时，能否发布仍待确认；部分来源不可用时，预览可能只涵盖部分影响。

### Walkthrough (English): Watch one external repository in the tray

1. In **Repositories > Discovery**, check the owners you follow. If you sign in as `reviewer` and follow `team`, leave `outside` off the list.
2. Open **Repository list > Add repository**. Enter `outside/project` and choose **Always watch**. In the repository details, select **Local draft only** before you apply changes. This choice survives changes to global auto-post and resets of review parameters.
3. To check the effect of **Follow discovery**, select it and read the explanation below the selector. This repository would leave monitoring. Undo the pending edit before applying to keep **Always watch**.

Under **Auto-review scope**, a PR must match both the account relationship and the author role. Even with **Any relationship**, the default roles exclude an external author with the `CONTRIBUTOR` role. Expanding the role list affects all watched repositories. A model preview in **Advanced · Exceptions** leaves screening rules unchanged.

An open PR count in previews includes PRs that may fail screening, unknown write access leaves publishing unconfirmed, and if a source is unavailable the preview may cover only part of the change.

## 任务索引

| 任务 | Issue | PR |
| --- | --- | --- |
| R01 仓库设置四个页签 | [#263](https://github.com/klarkxy/margo/issues/263) | [#287](https://github.com/klarkxy/margo/pull/287) |
| R02 仓库列表与详情 | [#264](https://github.com/klarkxy/margo/issues/264) | [#291](https://github.com/klarkxy/margo/pull/291) |
| R03 添加仓库与监控三态 | [#265](https://github.com/klarkxy/margo/issues/265) | [#290](https://github.com/klarkxy/margo/pull/290) |
| R04 登录账号与发现来源 | [#266](https://github.com/klarkxy/margo/issues/266) | [#289](https://github.com/klarkxy/margo/pull/289) |
| R05 账号关系与作者角色 | [#267](https://github.com/klarkxy/margo/issues/267) | [#288](https://github.com/klarkxy/margo/pull/288) |
| R06 发布去向与权限 | [#268](https://github.com/klarkxy/margo/issues/268) | [#296](https://github.com/klarkxy/margo/pull/296) |
| R07 高级参数、来源与预算 | [#269](https://github.com/klarkxy/margo/issues/269) | [#297](https://github.com/klarkxy/margo/pull/297) |
| R08 恢复默认、停止监控与移除配置 | [#270](https://github.com/klarkxy/margo/issues/270) | [#303](https://github.com/klarkxy/margo/pull/303) |
| R09 例外规则试算 | [#271](https://github.com/klarkxy/margo/issues/271) | [#298](https://github.com/klarkxy/margo/pull/298) |
| R10 应用前的影响预览 | [#272](https://github.com/klarkxy/margo/issues/272) | [#301](https://github.com/klarkxy/margo/pull/301) |
| R11 跨页回归与新手操作 | [#273](https://github.com/klarkxy/margo/issues/273) | [#311](https://github.com/klarkxy/margo/pull/311) |

## 复现步骤

在仓库根目录使用 Bash。测试使用虚构账号和本地 API 替身，截图写入临时目录。

```sh
shots=$(mktemp -d)
go test ./internal/tray -run '^TestRepoSettingsEndToEnd$' -count=1 -v
MARGO_REPO_SETTINGS_SHOTS="$shots" go test ./internal/tray -run '^TestRepoSettingsEndToEnd$' -count=1
MARGO_WORKBENCH_SHOTS="$shots" MARGO_SHOTS="$shots" go test ./internal/tray -run 'TestWorkbenchShots|TestZZShots' -count=1
go test ./internal/tray -count=1
go vet ./internal/tray
go test ./...
go test -race ./internal/tray
```

按 [R11 验收用例](https://github.com/klarkxy/margo/issues/273) 检查中、英、日三语和浅色、深色主题。对照 1164 × 751、1180 × 760、480 × 750 和 360 × 550 的截图，检查长仓库名、窄窗返回和底栏遮挡。另用键盘检查焦点顺序。在 PR 中附上截图、测试结果和未验证的平台。

## 截图与操作检查

| 窗口 | 单仓详情 | 应用确认框（左为 0554d27，右为 R11） |
| --- | --- | --- |
| 1164 × 751 | [写权限未知](assets/repo-settings/detail-1164x751.png) | [前后对照](assets/repo-settings/compare-1164x751.png) |
| 480 × 750 | [写权限未知](assets/repo-settings/detail-480x750.png) | [前后对照](assets/repo-settings/compare-480x750.png) |

- A · 输入 `outside/project` 后点击“始终监控”，只添加单仓。点击底栏的应用按钮，检查此时尚未保存。点击弹窗中的确认按钮后只写入一次。改选跟随，丢弃修改并重载，核对服务端更新的预算。再次改选跟随，从变更列表撤回。
- B · 选择仅存本地草稿，恢复审查参数并应用。全局发布初始关闭。到“设置 > 发布”点击“自动发布到 GitHub”，确认前检查设置仍未改变，确认后核对该仓库仍仅存草稿、其他仓库保留各自选择，再紧急停用自动发布。
- C · 从 `outside/project` 查看例外规则。在作者框输入 `guest`，仅命中 `external`，模型为 `p/review`。选择外部贡献者（`CONTRIBUTOR`）后，`depth` 将思考深度设为高。返回原仓查看初筛范围，即使不限账号关系，默认三类角色仍排除这位非草稿 PR 的作者。选中全部角色后取消确认，保留草稿。
- D · 区分开放数、读取受阻、写入未知和写入被拒。暂停后检查状态提示。在“自动发现”中输入 `team, TEAM,  missing` 并点击应用。预览请求应去重并去掉空格，依次提交 `team` 和 `missing`。已知仓库显示新增 0、移除 0，范围未知的账号警告列出 `missing`。取消后输入保留，服务端仍只保存 `team`。

并发检查在角色预览后由另一写入者更新模型并推进配置版本。确认时托盘仍提交预览时的版本，服务端拒绝旧版本，保留新模型和本地角色草稿。另测预览后切换账号，确认请求应在写入前停止。

`MARGO_REPO_SETTINGS_SHOTS` 每种窗口组合输出 11 张图，共 264 张。`*-preview.png` 展示两条例外各自提供的值和来源，`*-scope.png` 展示默认初筛范围。
