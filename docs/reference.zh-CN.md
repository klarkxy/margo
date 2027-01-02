# 高级参考

[快速开始](README.zh-CN.md) · [使用指南](guide.zh-CN.md) · [English](reference.md) · [日本語](reference.ja.md)

这里介绍审查配置、路由、资源限额、后台行为与文件系统后端。安装、供应商配置和日常审查操作见[使用指南](guide.zh-CN.md)。

## 配置文件与升级

`margo config path` 显示配置文件路径。新文件使用 `"config_version": 1`。手写时显式填写 `routes`，省略规则或写入空数组都不会自动添加审查规则。全新安装的默认规则仅匹配自己的 PR，自动发布默认关闭。旧文件继续按原来的规则读取。

`margo config validate`、`margo config explain` 和 `margo config migrate` 都不会改写文件。迁移预览会显示生效的规则、模型、排除项和备份路径。核对后用 `margo config migrate --apply --revision <预览中的修订号>` 应用。首次从界面或命令行保存旧配置也会先在同目录备份原始文件。回退旧程序前，请恢复对应备份。

## 供应商与模型覆盖

当前预设及协议见[连接模型](guide.zh-CN.md#connect-a-model)。下列命令用于检索模型、覆盖单个模型的协议，或为仓库、作者指定模型：

```sh
margo models --filter claude
margo models --set upstream/claude-sonnet-4-5 --protocol anthropic
margo models --set upstream/deepseek-chat --repo owner/repo
margo models --set upstream/deepseek-chat --author 'dependabot[bot]'
```

将示例供应商和模型 ID 换成实际值。这些命令可在 PowerShell 和 POSIX Shell 中使用。

## 模型池与声明式路由

可将跨供应商的多个模型组合为 `@<池名称>` 模型池，支持主备容灾（`failover`）与均衡轮询（`round_robin`）。单轮审查内部固定使用同一个池成员以保持 L0-L2 提示词缓存命中；当上游报错或触发按端点隔离的熔断器时，会自动切换到健康备选模型，并从检查点直接复用已完成的审查阶段：

```sh
margo pools add daily upstream/deepseek-chat deepseek/deepseek-chat --strategy failover --set-default
margo pools add heavy upstream/claude-opus-4-1 --strategy failover --effort high
margo doctor --quick @daily
```

`concurrency` 限制最多同时进行的 PR 审查数（默认 2），`worker_concurrency` 限制全局最多同时运行的 Worker 数（默认 8，与模型无关）。待审查的 PR 只有在 PR 名额与 Worker 池均有空位时才会启动，池满时不会强行启动新 PR；只要空出 1–2 个 Worker，下一 PR 即可提前启动 survey 与 planner 阶段以降低等待时间。本机直接手动发布的审查（`margo pr`、`margo jobs retry`、托盘手动提交/单条重试及本地 `POST /api/reviews`，不含后台 `watch`、`batch_retry` 批量重试和 `/margo recheck`）享有插队优先级：当后台任务占满 `concurrency` 槽位且 Worker 池有空位时，本机直接任务可立即借用 1 个快车道槽位（`+1`）启动而不中断在途后台审查，并在 Worker 并发池与 GitHub 只读调度队列中优先于所有后台任务抢槽。单模型并发 `max_concurrency` 默认不限流，可在 **全局设置 → 模型与服务商 → 单模型设置** 中调整。也可用 `margo models --model <provider/model> --max-concurrency <N>` 单独设置，且不会覆盖默认 `@pool`。为模型池开启 `overflow`（`margo pools add --overflow`）后，当本轮审查的模型触发单模型并发上限且全局 Worker 仍有空位时，reviewer 与 recheck 会改在池里靠后的成员上启动；该 Agent 全程留在这个成员上并从 survey 摘要开始，survey 与 planner 始终留在本轮审查的模型上：

```json
{
  "models": {
    "upstream/deepseek-chat": { "max_concurrency": 4 }
  },
  "pools": {
    "daily": { "models": ["upstream/deepseek-chat", "deepseek/deepseek-chat"], "overflow": true }
  }
}
```

针对多组织、多仓库与不同类型提交者的分流需求，`config.json` 中的 `routes`（也可在 `margo-tray` 可视化编辑）按从上到下顺序逐字段叠加匹配（`repos` 通配与 `!` 排除 x `authors` `@login*` 通配或 `OWNER`、`MEMBER`、`COLLABORATOR`、`CONTRIBUTOR`、`FIRST_TIME_CONTRIBUTOR` 等 GitHub 角色），优先级高于`repos[]`、`owners[]` 与 `people[]`：

```json
{
  "model": "@daily",
  "pools": {
    "daily": {
      "strategy": "failover",
      "models": ["upstream/deepseek-chat", "deepseek/deepseek-chat"]
    },
    "heavy": {
      "strategy": "failover",
      "models": ["upstream/claude-opus-4-1"],
      "effort": "high"
    }
  },
  "routes": [
    {
      "name": "bots-fast",
      "authors": ["@*bot*"],
      "model": "deepseek/deepseek-chat",
      "intensity": "light",
      "effort": "low"
    },
    {
      "name": "external-contributors",
      "authors": ["CONTRIBUTOR", "FIRST_TIME_CONTRIBUTOR"],
      "intensity": "heavy",
      "effort": "high"
    },
    {
      "name": "core-org",
      "repos": ["my-org/*", "!my-org/legacy-*"],
      "model": "@heavy"
    }
  ]
}
```

可通过 `margo config explain` 追踪任意仓库、作者与角色组合下的最终生效参数及规则来源：

```sh
margo config explain --repo my-org/service --author guest-dev --role CONTRIBUTOR
```

## 用户或组织、仓库设置与每日 Token 预算

在 **仓库** 中选择用户、组织或仓库。顶层 `owners[]` 为该 GitHub 用户或组织名下的仓库设置默认值，今后新增的仓库也适用。`people[]` 按 PR 作者匹配。`watch.owners` 决定自动发现哪些账号的仓库。设置或清除 `owners[]` 不会改变监控名单或单仓配置。`owners[].include_forks` 可覆盖自动发现时的 `watch.include_forks`。

用 **仓库 → 添加监控** 自动发现某个用户或组织的仓库，或只监控单个仓库。在 **审查规则 → 规则列表** 调整顺序，在 **审查规则 → PR 作者** 设置作者默认值。开启监控前，可在 **审查规则 → 规则试算** 指定仓库和作者进行检查。需要帮助时从侧栏进入 **助手**。

**发布方式** 中的开关只改 `watch.auto_post`，无论开启还是关闭，都保留 `repos[].auto_post`、`owners[].auto_post` 和 `routes[].auto_post` 的明确设置。**立即全部停用** 会关闭默认自动发布，清除所有允许自动发布的例外，保留明确要求只生成草稿的设置。扩大自动发布范围需要核实 GitHub 身份并确认范围。

各字段优先采用单次运行参数，然后按顺序取首条为该字段赋值的匹配规则，再依次查找 `repos[]`、`owners[]`、作者设置（仅模型和推理强度）和全局默认值。`owners set` 和 `repos set` 均可设置 `model`、`effort`、`intensity`、`plan`、`timeout`、`idle_timeout`、`language`、`max_lines`、`inline_min_severity`、`tokens_per_day`、`auto_review` 和 `auto_post`。`generated_globs` 在 JSON 中配置，三层排除模式合并生效。

明确规则未决定是否审查时，`auto_review` 决定自动审查或跳过。`auto_post` 单独控制发布。两个开关和 `--include-forks` 都接受 `on`/`true`、`off`/`false`，用 `inherit`/`default` 恢复继承。显式指定的值不会随上层变化。用户或组织的每日 Token 预算由名下所有仓库共享，全局和单仓预算同时有效。

```sh
margo owners set acme --include-forks off --auto-review off --auto-post off --tokens-per-day 2M
margo owners list --json
margo repos set acme/app --auto-review on
margo config explain --repo acme/app --author reviewer --requested=false --json
margo repos set acme/app --auto-review inherit
```

下例为 acme 默认关闭自动审查，单独为 acme/app 开启。对比 `repo.auto_review` 和 `review.decision`，从 `source` 查看最终生效的规则或设置。`owners list` 只列出显式配置。执行 `margo owners clear acme` 可清除该用户或组织的全部覆盖项。

```sh
# 为单个仓库配置模型、审查参数、每日 token 预算与自动发布策略
margo repos set my-org/service --model @heavy --effort high --timeout 20m --idle-timeout 3m --language en --tokens-per-day 2M --auto-post false

# 查看已配置仓库、用 default/unlimited 清除单个字段，或清空全部审查覆盖项
margo repos list
margo repos set my-org/service --tokens-per-day unlimited --auto-post default
margo repos clear my-org/service
```

全局自动轮询限额（`watch.limits.per_hour`、`watch.limits.per_day` 与 `watch.limits.tokens_per_day`）可通过 `margo config limits` 查看或修改。每日 token 预算支持 `k`、`M`、`B` 简写及 `unlimited`/`0`，按本地自然日作用于自动轮询审查（手动审查不受限制），可通过 `margo serve status` 查看当日用量与各仓库明细：

```sh
margo config limits --per-hour 5 --per-day 30 --tokens-per-day 10M
margo config limits --tokens-per-day unlimited
margo config explain --repo my-org/service
margo serve status
```

`max_lines` 按变更行数限制审查范围。全局 `0` 或不填表示不限。用户、组织或仓库级的 `0`、`default`、`unlimited` 表示恢复继承。任何层级均不接受负数。自动轮询审查、托盘单次重试、批量重试和 `margo jobs retry` 都遵守该上限。通过托盘新建手动审查或执行 `margo pr` 时不受该上限限制。行数只统计 Margo 实际会审查的 diff（新增 + 删除行），lockfile、生成文件、二进制等已排除的文件不计入。超限的 PR 在调用模型之前就被跳过并记为 `too_large`，同一 head 不再重试，PR 有新提交后重新判断：

```sh
# 自动审查跳过变更超过 5000 行的 PR
margo repos set my-org/service --max-lines 5000

# 恢复该仓库的继承设置
margo repos set my-org/service --max-lines unlimited
margo config explain --repo my-org/service
```

即使 PR 有了新提交或行数上限已调整，`margo jobs retry` 仍拒绝原来标记为 `too_large` 的执行 ID。自动监视会重新判断新提交。若要明确跳过行数上限审查当前提交，可用 `margo pr` 新建手动审查。

例如全局上限为 100 行，组织为 500 行，仓库为 5000 行。清除单仓覆盖后回到 500 行，再清除组织上限后回到 100 行。

GitHub 展示五种标题，自动化仍使用三种判定。`approved` 显示「建议合入」，本轮发布了非阻塞意见时显示「建议合入，附有意见」。`needs-decision` 显示「合入前需确认」，审查不完整时显示「暂无法判断」。`changes-requested` 始终显示「建议修改后再合入」，审查未完成时另附说明。

正文前两行保留 `Review:` 和 `Reviewer:`，供自动化读取判定、审查者、模型和提交号。合入建议紧随其后。每条意见只在行内讨论或总评中展示一次，说明触发条件、实际表现和复现方式。合入建议下方始终显示 AI 审查免责声明。摘要和分级统计直接展示，复现方式和历史记录可单独展开。已在原讨论中回复的解决记录计入总数。

将 `inline_min_severity` 设为 `none` 时，每次审查只发布一条总结，包含严重问题在内的所有可发布意见都会收入正文。由于没有新建行内线程，这些意见无法通过 `/margo recheck` 单独复核。

同一门槛也控制审查正文的展示。低于门槛的意见和待处理复核默认折叠，Error 也不例外。设为 `none` 时全部折叠。合入建议、AI 免责声明、PR 简介和统计仍然可见。仅当最终建议需要人工确认时，才直接展示决策问题。

`inline_min_severity` 设置仍会发行内评论的最低严重程度，取值为 `critical`、`error`、`warning`、`info` 或 `none`，默认 `warning`：低于门槛的 `info` 意见不再产生行内评论和通知，而是统一放进评审总结里的 `<details>` 折叠区块；设为 `info` 可恢复所有意见都发行内评论的行为。按仓库、用户或组织、全局的顺序取值，`margo config explain --repo` 会显示生效值及其来源。评审结论仍会计入全部意见；本地草稿、托盘详情和 `margo drafts preview` 会标明哪些意见将放入折叠区块。已发布的审查会保留发布当时生效的门槛，之后修改配置不会改变历史记录的展示与对账预览。

在 **全局设置 → 发布方式** 设置 **行内评论最低级别**。如需单独设置，在 **仓库** 选择用户、组织或仓库，展开 **模型与审查方式**。

```sh
# 对噪音较多的仓库，把 warning 与 info 意见都收入折叠区块
margo repos set my-org/service --inline-min-severity error

margo repos set my-org/service --inline-min-severity none

# 恢复该仓库的继承设置
margo repos set my-org/service --inline-min-severity default
margo config explain --repo my-org/service
```

`conservative_filter` 控制去重后的轻量级保守二次校验，统一评估 `bug`、`security` 与 `investigate` 意见，默认开启（`true`）。当不存在任何候选意见时不消耗额外模型调用，默认将推理档位限制在 `low`，出错时 fail-open 保留原结果，对核心安全/兼容性类别保留删除否决权；对完全缺乏仓库内矛盾依据的纯外部依赖/二进制产物猜测会直接移除（同时硬性禁止对有仓库内矛盾依据的问题执行外部依赖删除或降级），并可将部分依赖外部环境核实或仅涉及未改动旧代码的意见降级为 `investigate`。可在 `config.json` 中设为 `"conservative_filter": false` 关闭（可通过 `margo config explain` 查看）。

只有 `margo pr` 与 `margo post` 必需预置 GitHub 凭据；`margo serve` 与 `margo-tray` 支持无凭据启动，启动后可在 `margo-tray` 的 **设置** 中展开 **GitHub 连接**，登录或从 `gh` 导入专属账号。也可使用 CLI（`margo github login --web`、`margo github import [login]`、`printf '%s\n' "$TOKEN" | margo github login --token-stdin`）。专属凭据保存在 Margo 独立的系统凭据库命名空间中，不会修改终端默认 `gh` 的当前账号，通过托盘或 `margo github use` 切换账号会实时热生效，无需重启 `margo serve`。未设置 `github.user` 时按 `GH_TOKEN`、`GITHUB_TOKEN`、`gh auth token` 顺序读取；设置 `github.user` 且未写入 Margo 凭据库时回退到 `gh auth token --hostname github.com --user <user>`。

自动初筛中，省略 `watch.authors` 或设为 `null` 时，默认允许 `OWNER`、`MEMBER` 和 `COLLABORATOR`。`CONTRIBUTOR` 是合法角色，但并非默认值。显式空列表不匹配任何人。角色未知或首尾带空白时，自动初筛暂停，直至修正并确认；托盘不会静默丢弃角色。

审查大型改动时，若规划只用一轮且输入缓存命中率达到 80%，压缩调查记录又节省不了多少内容，同一端点上的审查方向可以沿用原始记录。每个方向仍受上下文上限约束，其他端点继续使用压缩记录。

### 查看提示缓存

在 `metrics.json` 中，每个智能体的 `prompt_reuse` 统计已完成且有输入用量的轮次，各项都记录输入量 `input`（含缓存写入）和缓存读取量 `cache_read`。`first` 表示首轮。相邻两轮都有计量时，`prior_sized` 取两轮输入量的较小值，`growth` 表示增加的部分，缓存读取优先计入前者。长度相同无法证明内容相同。`unpaired` 表示从中途续跑或缺少前一轮计量。包含失败请求的总用量以 `usage.json` 为准。

规划阶段的 `agents[].planner_outputs` 按顺序记录每次无工具回答是否通过、是否经过本地格式修正，或未通过的字段路径和错误类别。该字段不保存回答正文。正常工具调用不计入重答。

规划和方向任务可以引用已继承的调研提示中的变更线索和检查清单。内容或适用范围不同、缺少历史时，仍会附上完整说明。

## 审查范围与规划

Margo 将新增行和删除行相加，单个文件的变更超过 3,000 行时将其排除。其余文件的变更合计超过 20,000 行时，优先保留实现代码，再考虑测试、文档、数据和大批量删除。仍保留的实现文件只有在删除超过 400 行且每删除十行至多新增一行时，才按大批量删除处理。手动和自动审查都受这些限制。`max_lines` 另行控制自动初筛。

变基后，若新增了因大小超限而排除的文件，或这类文件的补丁发生变化，Margo 不会按无变化跳过审查。已排除文件的补丁完全相同时，单凭该文件不会触发审查。无论普通推送还是变基，只要上次已发布审查因大小超限而排除的文件重新进入审查范围，Margo 就会执行全量审查。增量审查可以覆盖一次小改动，而完整 PR 补丁仍然超限。Margo 在已发布的草稿中单独记录这些待审补丁，并跟踪 Git 识别出的改名。即使文件暂时被标记为生成文件，重新符合条件时也会审查完整补丁。如果旧版草稿缺少可靠的覆盖记录，Margo 会全量审查该 PR 以确认覆盖范围。发布这次审查后即可恢复增量审查。

调查轮次全部留空或为 0 时，Margo 按变更规模提醒收尾和提交无工具总结。小型变更在第 2、5 轮后提醒，中型为第 4、8 轮，大型为第 6、11 轮，超大型为第 10、15 轮。默认上限为 20 轮，包含回答和补全。任一调查轮次设为正数后，所有变更使用同一组固定设置。可在托盘的 **设置** 中展开 **高级** 修改，也可在配置文件顶层设置 `"survey_turns": {"first_reminder": 10, "second_reminder": 15, "max": 20}`。留空或填 0 使用默认值。单独修改上限时，两次提醒按上限的一半和四分之三安排。首次提醒须早于二次提醒，二次提醒至少比上限早 3 轮，上限最小为 5。最后两轮保留给无工具回答。时间和上下文限制仍可提前结束调查。

每个方向独立计数。Reviewer 默认在第 10 轮后首次提醒，此后每 5 轮提醒一次。提醒只要求核对进度和集中验证关键证据，不限制轮数或禁用工具。可在 **设置** 中展开 **高级** 修改，也可在配置文件顶层设置 `"reviewer_turns": {"first_reminder": 10, "interval": 5}`。省略或填 0 使用默认值。断点续跑沿用已完成轮数，审查时限、上下文和取消机制仍生效。

调研结尾的 **Open questions** 章节为空或正文疑似截断时，Margo 会在剩余轮次和上下文容量内尝试一次禁用工具的补全。最后一个同名章节必须有正文，明确写出 `N/A` 也算完整。补全时会按供应商实际采用的输出上限预留空间，包括必需的推理预算。若剩余容量不足或补全后仍不完整，审查会在规划前返回可重试错误。

规划器的默认推理档位为 `medium`，可由显式配置调整。规划器先列方向，再给出评估，并按改动涉及的子系统、入口与独立故障模式自由拆分方向，不设审查方向数量上限。每个方向应聚焦一种风险，最多提出三个具体问题。

纳入审查的变更超过 1,200 行或 25 个文件时，计划至少需要两个不同的方向。空白或重复的任务不计入方向数。只要显式指定的 `files` 列表中有一项能匹配，问题中提到的其他文件就不会扩大该方向的范围。同一文件的唯一文件名、改名前路径和完整路径对应同一范围。若恢复已保存的计划需要删除方向或重新编号，Margo 会重新规划。只有小型和中型变更在规划输出格式无效时才可回退到单方向的 **Full Change Review**。取消、超时和上游错误均不会触发此回退。

## 行内复核命令与需求讨论上下文

当 `margo serve` 在受监控的开放 PR 上发布了行内审查意见后，有权限的协作者可以在原行内线程中要求 Margo 在当前提交上单独复核这一条意见，无需推送空提交。在原行内评论下回复，单独一行写 `/margo recheck`，可在下一行附上反证说明或代码位置：

```text
/margo recheck
上游调用方在调用 writeLocked 前已经持有 s.mu.Lock()。
```

- **命令与归属范围**：仅追踪本机 Margo 在当前 GitHub 账号下、针对受监控开放 PR 发布的行内根评论。普通讨论回复、单纯 `@` 提及、Markdown 引用、代码块或行内代码、其他机器人或实例的评论，以及 PR 总评论区留言均不会触发复核。
- **授权范围**：仅允许人工 GitHub 账号（`type == "User"`）中的当前 PR 作者，或经核实拥有仓库 `maintain` / `admin` 权限的协作者触发 `/margo recheck`。机器人账号、Margo 自身回执、未授权用户及权限无法核实的请求都会被忽略。回复正文仅作为不可信调查线索，不会改变权限或发布设置。
- **轮询、预算与关闭开关**：回复发现仅针对存在活跃本地行内线程的受监控仓库，每 5 分钟通过仓库级增量接口（`GET /repos/{owner}/{repo}/pulls/comments`，空窗口复用条件请求 `ETag`）在低优先级读取队列中轮询，不挤占正常审查读取并在暂停时停止。普通回复不触发任何模型调用。明确的 `/margo recheck` 请求仅运行目标单条 `Recheck` 阶段（不重跑 Survey、Planner 或全量 Reviewer），会合并短时间内的同线程请求并忽略已处理命令的编辑，且与自动审查共享并发、每小时/每日次数上限（`watch.limits.per_hour`、`watch.limits.per_day`）及每日 token 预算（`watch.limits.tokens_per_day`、`owners[].tokens_per_day`、`repos[].tokens_per_day`）。在 `config.json` 中设置 `{"watch":{"followup":false}}`（可通过 `margo config explain` 查看）即可关闭跟进轮询与命令触发，同时完整保留原有新提交审查与本地历史。
- **发布行为**：单条复核只更新目标意见（带核验提交短 SHA 与代码/测试证据的 `rebutted`、`resolved`、`open` 或 `unclear`），保留其他阻塞项与整单审查基线不变。回复沿用当前生效的自动发布策略（匹配的 `routes[].auto_post`，其次是 `repos[].auto_post`、`owners[].auto_post`，最后是全局 `watch.auto_post`）、发布身份和审查语言，并在执行前与发布前复核 PR 状态、`HEAD`、身份、权限和线程是否关闭。关闭自动发布或原线程已被人工关闭时，结果保留为本地待确认回复草稿（支持 `margo drafts preview`、`margo post`、`margo discard`），Margo 不会自动关闭或重开 GitHub 线程。复用发布意图与标记在超时或重启后先对账再决定，确保每次请求至多发出一条回复。
- **需求讨论上下文**：PR 审查会合并 GitHub 正式关联的关闭 Issue 与 PR 描述中的同仓库引用，生成有界需求目录，并通过只读工具 `read_discussion` 按需分页检索授权范围内的关联 Issue 与当前 PR 讨论。正文预算为 8,000 个字符，优先用于关闭关联和需求引用，余量由普通提及的 Issue 共享。相关 PR 正文仍按需读取。目录省略正文不代表读取失败。

## 审查时限与重试

服务按 `watch.job_timeout` 限制单次任务的总时长，默认 45 分钟。如果命令行、路由、仓库和全局配置均未设置 `timeout`，活动审查可用时间为准备结束后剩余时间的 80%。显式设置 `0s` 可关闭活动审查计时器。等待工作槽时仍计入任务总时长。

新增的文本、推理和工具调用输出会重置空闲计时器（`idle_timeout`，默认两分钟）。心跳和用量更新不会重置计时器。只要持续输出，模型就可以在审查和任务的时间预算内继续运行，单轮没有额外时限。前两次请求均失败，且请求耗时合计达到一个空闲间隔时，当前端点停止重放这一轮。

同一 PR 提交的自动尝试共享相当于单次任务时限 1.5 倍的总预算，仅扣除失败、超时和中断的执行时间。主动交接造成的中断不扣减重试时长或次数，已消耗的 token 仍计入用量。新的手动请求有独立预算。单次失败耗时达到 30 分钟后，重试至少等待该耗时的六分之一，最长 15 分钟。端点反复返回 HTTP 401 时，冷却时间依次为 2、4、8 和 16 分钟。请求成功后重新计数。

## CLI 命令示例

```sh
# 本地 diff 审查（传入 --fresh 可忽略已有检查点从头运行）
margo
# 工作区（已暂存、未暂存、未跟踪）对比 merge-base(main, HEAD)
margo review --base main
margo review --base main --fresh
# 只审查已提交内容：merge-base(main, HEAD)..HEAD
margo review --base main --head HEAD

# GitHub PR 草稿流程
margo pr 'owner/repo#123'
margo pr 'owner/repo#123' --fresh
margo drafts
margo drafts preview <draft-id>
margo post <draft-id>
margo discard <draft-id>

# 后台服务与审查记录
margo serve
margo serve status
margo jobs
margo pr 'owner/repo#123' --queue --json
margo jobs <request-id> --json
margo jobs wait <request-id> --timeout 2h --json
margo jobs retry <attempt-id>
```

新提交的 `margo pr --queue` 保留手动插队优先级，在监控范围内按当前自动发布规则处理。只要本地草稿时使用 `--queue --draft-only`。前台审查、手动重试、旧请求和已有草稿不会因此自动发布。CLI 和服务均需更新。

即使排队时 `attempt_id` 为空，`pr --queue --json` 和 `jobs retry --json` 也会返回 `request_id`。用 `jobs` 查询排队状态，或用 `jobs wait` 跟踪同一请求的自动重试。同参数重复提交可能复用待处理请求，此时按 Ctrl-C 只会停止等待。连接旧服务时，CLI 只能跟踪服务明确返回的执行 ID。

服务重启时，`margo pr` 和 `margo jobs wait <request-id>` 最多用一分钟重新连接，核对原请求的 PR 和账号，不会重新提交审查。服务确认请求仍在排队后，客户端继续正常等待。`jobs wait` 的 `--timeout` 仍按原截止时间计算。按执行 ID 查询只返回该次执行，包括交接时记录的中断。

命令列表见 `margo --help`，具体参数及示例可用 `margo help <command> [<subcommand>]` 查看，当前生效默认值与覆盖来源见 `margo config explain`。

关键行为约定：

- **统一审查流水线**：审查统一执行 `Survey -> Planner -> 并行方向 Reviewer -> Recheck`。同一次审查内全部 Agent 共享字节完全一致的 L0-L2 提示词缓存前缀（`prompts/system.md` 与工具定义、`prompts/context-repo.md`、`prompts/context-change.md`），内部推理与中间交接默认使用英文，面向用户的最终意见与评估按配置的语言输出（`zh`/`en`/`ja`）。逼近模型上下文窗口上限时由确定性安全熔断裁剪超长工具输出并限制收尾输出上限。常规完整审查会落盘结构化的 `metrics.json`、`usage.json` 与 `manifest.json`；`margo-tray` 通过本地 API 展示实时 Worker 流式输出与按时间范围切片的用量统计。
- **可续接检查点**：审查过程按输入指纹持久化双层检查点（包含 `survey`、`planner`、各方向 `reviewer` 与 `recheck` 阶段结果，以及同一模型端点下的多轮工具调用进度）。任务中断、瞬时报错重试、`margo serve` 重启或 `@pool` 跨模型容灾切换时会自动断点续接；在 `margo review`、`margo pr` 或 `margo jobs retry` 中传入 `--fresh` 可强制从头重跑，代码 diff 一旦变化也会自动使旧检查点失效。历史配置中的 `plan: "groups"` 与 `intensity` 仍保持兼容并统一走当前审查流水线。
- 启用 `watch.wait_for_checks` 后，自动审查会区分「确认没有 CI」和「无法读取 CI」（含 403/404）。CI 失败或无法读取时不会放行。服务运行期间，同一提交从轮询间隔开始按倍数退避重查，间隔最长一小时，最多重查 24 小时；若配置的间隔或限流等待时间更长，则以更长者为准。暂停时停止重查。重查结束后，可手动发起审查或推送新提交。已确认仍在运行的 CI 则沿用原有规则，自首次发现提交起最多等 30 分钟。
- `watch.who: requested` 只识别对个人的审查请求，不推断团队成员身份。自动发布前若不再符合条件，草稿会保留在本地；重新请求审查不会自动补发已有草稿。
- 手动 PR 审查的草稿保留在本地。后台监控与批量重试依次按匹配的 `routes[].auto_post`、`repos[].auto_post`、`owners[].auto_post` 和全局 `watch.auto_post` 决定是否自动发布。符合条件的后台任务可复用检查点中的已完成工作，最多重试 `watch.max_retries` 次（默认 3 次）。
- 模型服务拒绝请求、流空闲超时（`StreamIdle`）等上游故障会使本次尝试失败，不生成草稿。活动审查时间耗尽时，若没有方向完成，本次尝试失败。已有方向完成时，时间或轮次限制可能使已完成的发现仅保留在本地草稿中。失败或截断的复查不能将问题标记为已解决。不完整草稿不会自动发布。即使手动发布，`partial` 或 `failed` 审查也不会给出 `approved` 结论。
- 发布中断后若草稿标记为待核对，运行 `margo post <draft-id> --reconcile` 核对原审查结果，不会重复提交。
- 兼容升级时，使用新安装的 CLI 执行 `margo serve restart`。新进程会检查配置，等待进行中的写入结束，在旧服务关闭日志后接管。排队请求和暂停发现的设置都会保留。运行中的尝试会标为中断，随后从兼容的检查点恢复。尚未完成的模型调用可能会重跑。命令会等待新服务就绪，可用 `margo serve status` 核对运行版本。
- 本地 API 4 要求同时升级 `margo serve` 后台服务和 `margo-tray` 托盘，两者须使用同一版本。从旧版 API 升级时，先等审查结束，退出托盘，用 `margo serve stop` 停止服务并备份状态目录。替换两个程序后，运行 `margo gui`，再用 `margo serve status` 核对运行版本。旧客户端保存配置时可能丢失用户或组织设置和自动审查选项。
- 兼容更新后如需加载界面改动，请单独重开托盘。首次从不支持断点切换的旧服务升级，或 API、状态格式发生变化时，请等任务结束，停止服务和托盘，备份状态目录再升级。

## 文件系统后端与 LayerFS

Git 仍是唯一必需的外部运行时。可在 `config.json` 顶层的 `fs` 区块中配置文件系统后端：

PR 和提交区间默认使用 `git-tree` 直接读取固定提交，准备失败时回退到 `local`。本地修改直接读取当前工作区，只有显式指定 `margo review --fs layerfs` 等快照参数时才冻结。

审查已提交版本时，`local` 独占一份托管的分离式工作树。后续审查复用干净目录，并发审查使用不同目录。空闲工作树在私有缓存中保留源码，归还或清理时每仓保留一份，全局最多 16 份、5 GiB，空闲 24 小时后过期。 以上为回收目标。跳过正在使用或无法验证归属的槽位。回收失败时记录警告，在后续清理时重试。若所有槽位均不安全，改用独立的临时工作树。

启用 `layerfs` 后，准备阶段依次尝试 LayerFS、Git 对象和托管工作树。单次导入有至少 128 个待写入的常见资源路径时直接使用 Git。导入失败后最多冷却 30 分钟，严格模式不受此限制。

```json
{
  "fs": {
    "backend": "layerfs",
    "layerfs": {
      "command": "docker",
      "args": ["exec", "-i", "margo-layerfs", "layerfs"],
      "root": "/data/layerfs",
      "sync_timeout": "60s",
      "call_timeout": "15s"
    }
  }
}
```

在 `margo review` 和 `margo pr` 中可用 `--fs` 覆盖配置（支持 `local`、`git-tree`、`layerfs` 及仅命令行支持的 `layerfs-strict`）。`layerfs-strict` 在后端出错时直接失败而不回退；严格模式的 PR 审查在前台运行并直接输出结果，不写入服务历史或持久草稿，服务 API 和 `--queue` 均拒绝严格模式。依赖检索优先使用固定提交，来自本地安装目录的补充文件会标明来源。长行截断后，只有 LayerFS 返回连续字节偏移及对应证明时才能安全续读。启用后可用 `margo doctor` 检查安装与配置状态。

从源码构建 [LayerFS v2.0.0](https://github.com/Ephemeral-AI-Lab/layerfs/tree/1a8d46c24de70d217fa95e510c85beb2575ecfc6)。Margo 直连 2.x JSON CLI，无需 MCP 或 FUSE。`fs.layerfs.command` 可指定可执行文件路径（或搭配 `fs.layerfs.args` 使用如 `docker` 等桥接命令；设置 `args` 时必须同时配置 `command`），留空时 Linux/macOS 从 `PATH` 查找，Windows 通过 WSL2 运行，可用 `fs.layerfs.wsl_distro` 指定发行版。`fs.layerfs.root` 用于指定 LayerFS 存储根目录；WSL 的存储应放在 Linux 原生目录（如 `$HOME/.cache/margo/layerfs`），避开 `/mnt`。使用 `docker exec` 或 `podman exec`（`args[0] == "exec"`）时，Margo 会自动在 `exec` 后注入 `-e LAYERFS_CALLER=margo` 与 `-e LAYERFS_ROOT=<root>`（若参数中已通过 `-e`/`--env` 显式传入 `LAYERFS_ROOT` 则不重复注入），并在容器内通过 `/bin/sh` + `mktemp -d` 初始化新项目。使用 `ssh` 时，Margo 会自动以 POSIX 单引号安全转义参数并转发 `LAYERFS_CALLER=margo` 与 `LAYERFS_ROOT=<root>`（若远程命令前缀已显式设置则不重复注入）；使用其他自定义远程包装命令时，如需指定 `LAYERFS_ROOT`，请在远程命令或远程环境中显式设置（远程项目自动初始化支持 WSL2、`docker`/`podman exec` 和 `ssh`）。托管缓存 `margo/layerfs` 含受跟踪文件内容，应限制访问权限。SQLite WAL 的 NORMAL 模式无法保证断电持久性，缓存可从 Git 重建。

外部项目示例为 `margo review --layerfs-root /home/me/layers --layerfs-project shop/api --layerfs-branch feature`。默认从分叉点比较，可用 `--base` 指定基线。也可将分支选项换成 `--base A --head B` 比较两个明确的引用。只审查已提交内容，外部项目没有 Git 兜底。外部检索会跳过二进制文件，上游省略的大补丁会标记为超出大小限制。托管快照跳过大于 8 MiB 的文件，检索可能遗漏这些文件。需要完整 Git 检索范围时使用 `--fs local` 或 `--fs git-tree`。

## 许可证

Copyright 2026 klarkxy。基于 Apache License 2.0 发布，详见 [LICENSE](../LICENSE)。
