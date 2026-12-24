# Margo

<p align="center">
  <img src="assets/margo.png" alt="蜡笔画风格的 Margo：戴着缀花棋盘格礼帽的紫瞳少女，戴手套的双手托着下巴微笑" width="360">
</p>

<p align="center"><em>Margo has notes.</em></p>

[English](../README.md) | [文档索引](README.md)

Margo 是一个本地优先的 git diff 与 GitHub PR 代码审查 agent。它通过只读工具检查仓库改动，输出终端文本、JSON、Markdown 或本地 GitHub review 草稿，在有证据支撑的行内缺陷审查之外提供具体的核验摘要与架构级 `## 方向评估`（`approved`、`needs-decision` 或 `changes-requested`）。未验证的假设仅作为 `investigate` 保留在本地，不会发布到 GitHub。

## 安装

环境要求：

- `PATH` 中已安装 `git`
- 匹配 `go.mod` 的 Go 工具链（不需要 C 编译器）
- 支持 `openai-chat`、`openai-responses` 或 `anthropic` 协议的模型 API 密钥

安装 CLI：

```sh
go install github.com/klarkxy/margo/cmd/margo@latest
```

可选桌面托盘（`margo-tray` 会自行拉起并连接后台服务，请与 CLI 从同一版本构建）：

```sh
# Windows
go install -ldflags=-H=windowsgui github.com/klarkxy/margo/cmd/margo-tray@latest

# macOS 与 Linux
go install github.com/klarkxy/margo/cmd/margo-tray@latest
```

在本地源码目录执行 `go build ./cmd/margo` 与 `go build ./cmd/margo-tray`（Windows 加 `-ldflags -H=windowsgui`）可构建相同程序。Linux 下运行 `margo-tray` 需要 GTK 3 与图形会话，显示托盘图标还需 `libayatana-appindicator3-1`。图形启动器不会继承终端环境变量，可通过系统凭据库（`margo providers` 或 `margo-tray`）保存密钥、设置用户级环境变量，或从已配置变量的终端启动 `margo-tray`。

### Agent Skill（无托盘 CLI）

如果不想安装 `margo-tray`，可以直接让 Agent 读取 [skills/margo-cli/SKILL.md](../skills/margo-cli/SKILL.md)（或通过 `npx skills add klarkxy/margo@margo-cli` 安装），由 Agent 引导完成 `margo` CLI 安装、模型与供应商配置、本地 diff/PR 审查以及无托盘 `margo serve` PR 监听服务配置。

## 配置

通过 CLI 内置预设（`openai`、`anthropic`、`deepseek`、`gemini`、`openrouter`、`magpie`）或自定义网关地址即可接入模型供应商。Margo 不会把 API 密钥写入 `config.json`；可通过 `--key-stdin`（或 `margo-tray`）存入系统凭据库，或通过 `--key-env` 引用环境变量：

```sh
# 使用预设添加供应商并将密钥存入系统凭据库
printf '%s\n' "$DEEPSEEK_API_KEY" | margo providers add --preset deepseek --key-stdin --model deepseek-chat

# 添加多协议聚合网关（支持按模型家族自动推断协议）
printf '%s\n' "$GATEWAY_KEY" | margo providers add upstream --url https://gateway.example.com/v1 --key-stdin

# 检索模型、配置单仓库/单作者模型，或为特定模型指定协议覆盖
margo models --filter claude
margo models --set upstream/claude-sonnet-4-5 --protocol anthropic
margo models --set upstream/deepseek-chat --repo owner/repo
margo models --set upstream/deepseek-chat --author dependabot[bot]

# 快速连通性探测（跳过 260 行提示词缓存双轮探测）或完整 doctor 检查
margo doctor --quick
margo doctor
margo config validate
```

非回环地址供应商必须使用 `https://`。运行 `margo config path` 可查看 `config.json` 路径。

### 模型池与声明式路由

可将跨供应商的多个模型组合为 `@<池名称>` 模型池，支持主备容灾（`failover`）与均衡轮询（`round_robin`）。单轮审查内部固定使用同一个池成员以保持 L0-L2 提示词缓存命中；当上游报错或触发按端点隔离的熔断器时，会自动切换到健康备选模型，并从检查点直接复用已完成的审查阶段：

```sh
margo pools add daily upstream/deepseek-chat deepseek/deepseek-chat --strategy failover --set-default
margo pools add heavy upstream/claude-opus-4-1 --strategy failover --effort high
margo doctor --quick @daily
```

`concurrency` 限制最多同时进行的 PR 审查数（默认 2），`worker_concurrency` 限制全局最多同时运行的 Worker 数（默认 8，与模型无关）。待审查的 PR 只有在 PR 名额与 Worker 池均有空位时才会启动，池满时不会强行启动新 PR；只要空出 1–2 个 Worker，下一 PR 即可提前启动 survey 与 planner 阶段以降低等待时间。本机直接手动发布的审查（`margo pr`、`margo jobs retry`、托盘手动提交/单条重试及本地 `POST /api/reviews`，不含后台 `watch`、`batch_retry` 批量重试和 `/margo recheck`）享有插队优先级：当后台任务占满 `concurrency` 槽位且 Worker 池有空位时，本机直接任务可立即借用 1 个快车道槽位（`+1`）启动而不中断在途后台审查，并在 Worker 并发池与 GitHub 只读调度队列中优先于所有后台任务抢槽。单模型并发 `max_concurrency` 默认不限流，可按需在 `margo-tray`（模型池 / 默认模型 / 供应商详情）或通过 `margo models --model <provider/model> --max-concurrency <N>` 单独设置，且不会覆盖默认 `@pool`。为模型池开启 `overflow`（`margo pools add --overflow`）后，当本轮审查的模型触发单模型并发上限且全局 Worker 仍有空位时，reviewer 与 recheck 会改在池里靠后的成员上启动；该 Agent 全程留在这个成员上并从 survey 摘要开始，survey 与 planner 始终留在本轮审查的模型上：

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

针对多组织、多仓库与不同类型提交者的分流需求，`config.json` 中的 `routes`（也可在 `margo-tray` 可视化编辑）按从上到下顺序逐字段叠加匹配（`repos` 通配与 `!` 排除 x `authors` `@login*` 通配或 `OWNER`、`MEMBER`、`COLLABORATOR`、`CONTRIBUTOR`、`FIRST_TIME_CONTRIBUTOR` 等 GitHub 角色），优先级高于传统的 `repos[]` 与 `people[]`：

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

### 仓库级审查配置与每日 Token 预算

可在 `repos[]` 或通过 `margo repos` CLI 为单个仓库配置覆盖项（`model`、`effort`、`intensity`、`plan`、`timeout`、`idle_timeout`、`language`、`tokens_per_day`、`max_lines`、`inline_min_severity`、`auto_post`、`generated_globs`）。命中 `routes` 规则时以 `routes` 优先，`repos[]` 覆盖全局默认项：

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

`max_lines` 按变更行数限制审查范围。可在 `config.json` 中全局设置，也可在 `repos[]` 为单个仓库覆盖；仓库级覆盖全局。两层的 `0` 含义不同：全局 `0` 或不填表示不限；仓库级 `0`、`default`、`unlimited` 表示清除单仓覆盖、跟随全局。负数在任一层都会被判为非法配置。该上限只作用于自动轮询审查，托盘或 CLI 手动触发的审查不受限制。行数只统计 Margo 实际会审查的 diff（新增 + 删除行），lockfile、生成文件、二进制等已排除的文件不计入。超限的 PR 在调用模型之前就被跳过并记为 `too_large`，同一 head 不再重试，PR 有新提交后重新判断：

```sh
# 自动审查跳过变更超过 5000 行的 PR
margo repos set my-org/service --max-lines 5000

# 清除单仓覆盖，重新跟随全局上限
margo repos set my-org/service --max-lines unlimited
margo config explain --repo my-org/service
```

`--max-lines unlimited`、`--max-lines default` 与 `--max-lines 0` 都是清除单仓覆盖、让该仓库跟随全局 `max_lines`，都不是让该仓库豁免全局上限。全局为 100、单仓覆盖为 5000 时，清除覆盖后该仓库回到 100，`margo config explain --repo` 显示 `source=config`。

`inline_min_severity` 设置仍会发行内评论的最低严重程度，取值为 `critical`、`error`、`warning` 或 `info`，默认 `warning`：低于门槛的 `info` 意见不再产生行内评论和通知，而是统一放进评审总结里的 `<details>` 折叠区块；设为 `info` 可恢复所有意见都发行内评论的行为。可在 `config.json` 中全局设置，也可在 `repos[]` 为单个仓库覆盖，仓库级覆盖全局，`margo config explain --repo` 会显示生效值及其来源。评审结论仍会计入全部意见；本地草稿、托盘详情和 `margo drafts preview` 会标明哪些意见将放入折叠区块。已发布的审查会保留发布当时生效的门槛，之后修改配置不会改变历史记录的展示与对账预览。托盘的 **设置 -> 发布** 提供全局选择框，单仓编辑器提供按仓库覆盖的选择框。从已有仓库复制审查设置时，`inline_min_severity` 会与其他审查覆盖项一并复制，`auto_post` 则恢复为跟随全局；裁决重复的 `repos[]` 条目时，待应用结果摘要会列出该门槛及其来源；暂存的全局门槛变更在待应用更改中归入 **发布**。

```sh
# 对噪音较多的仓库，把 warning 与 info 意见都收入折叠区块
margo repos set my-org/service --inline-min-severity error

# 清除单仓覆盖，重新跟随全局值
margo repos set my-org/service --inline-min-severity default
margo config explain --repo my-org/service
```

只有 `margo pr` 与 `margo post` 必需预置 GitHub 凭据；`margo serve` 与 `margo-tray` 支持无凭据启动，启动后可在 `margo-tray`（**设置 -> 发布**）或 CLI（`margo github login --web`、`margo github import [login]`、`printf '%s\n' "$TOKEN" | margo github login --token-stdin`）中登录或直接从默认 `gh` 导入专属账号。专属凭据保存在 Margo 独立的系统凭据库命名空间中，不会修改终端默认 `gh` 的当前账号，通过托盘或 `margo github use` 切换账号会实时热生效，无需重启 `margo serve`。未设置 `github.user` 时按 `GH_TOKEN`、`GITHUB_TOKEN`、`gh auth token` 顺序读取；设置 `github.user` 且未写入 Margo 凭据库时回退到 `gh auth token --hostname github.com --user <user>`。

自动初筛中，省略 `watch.authors` 或设为 `null` 时，默认允许 `OWNER`、`MEMBER` 和 `COLLABORATOR`。`CONTRIBUTOR` 是合法角色，但并非默认值。显式空列表不匹配任何人。角色未知或首尾带空白时，自动初筛暂停，直至修正并确认；托盘不会静默丢弃角色。

### 行内复核命令与需求讨论上下文

当 `margo serve` 在受监控的开放 PR 上发布了行内审查意见后，有权限的协作者可以在原行内线程中要求 Margo 在当前提交上单独复核这一条意见，无需推送空提交。在原行内评论下回复，单独一行写 `/margo recheck`，可在下一行附上反证说明或代码位置：

```text
/margo recheck
上游调用方在调用 writeLocked 前已经持有 s.mu.Lock()。
```

- **命令与归属范围**：仅追踪本机 Margo 在当前 GitHub 账号下、针对受监控开放 PR 发布的行内根评论。普通讨论回复、单纯 `@` 提及、Markdown 引用、代码块或行内代码、其他机器人或实例的评论，以及 PR 总评论区留言均不会触发复核。
- **授权范围**：仅允许人工 GitHub 账号（`type == "User"`）中的当前 PR 作者，或经核实拥有仓库 `maintain` / `admin` 权限的协作者触发 `/margo recheck`。机器人账号、Margo 自身回执、未授权用户及权限无法核实的请求都会被忽略。回复正文仅作为不可信调查线索，不会改变权限或发布设置。
- **轮询、预算与关闭开关**：回复发现仅针对存在活跃本地行内线程的受监控仓库，每 5 分钟通过仓库级增量接口（`GET /repos/{owner}/{repo}/pulls/comments`，空窗口复用条件请求 `ETag`）在低优先级读取队列中轮询，不挤占正常审查读取并在暂停时停止。普通回复不触发任何模型调用。明确的 `/margo recheck` 请求仅运行目标单条 `Recheck` 阶段（不重跑 Survey、Planner 或全量 Reviewer），会合并短时间内的同线程请求并忽略已处理命令的编辑，且与自动审查共享并发、每小时/每日次数上限（`watch.limits.per_hour`、`watch.limits.per_day`）及每日 token 预算（`watch.limits.tokens_per_day`、`repos[].tokens_per_day`）。在 `config.json` 中设置 `{"watch":{"followup":false}}`（可通过 `margo config explain` 查看）即可关闭跟进轮询与命令触发，同时完整保留原有新提交审查与本地历史。
- **发布行为**：单条复核只更新目标意见（带核验提交短 SHA 与代码/测试证据的 `rebutted`、`resolved`、`open` 或 `unclear`），保留其他阻塞项与整单审查基线不变。回复沿用当前生效的自动发布策略（`watch.auto_post` / `repos[].auto_post`）、发布身份和审查语言，并在执行前与发布前复核 PR 状态、`HEAD`、身份、权限和线程是否关闭。关闭自动发布或原线程已被人工关闭时，结果保留为本地待确认回复草稿（支持 `margo drafts preview`、`margo post`、`margo discard`），Margo 不会自动关闭或重开 GitHub 线程。复用发布意图与标记在超时或重启后先对账再决定，确保每次请求至多发出一条回复。
- **需求讨论上下文**：PR 审查会合并 GitHub 正式关联的关闭 Issue 与 PR 描述中的同仓库引用，生成有界需求目录，并通过只读工具 `read_discussion` 按需分页检索授权范围内的关联 Issue 与当前 PR 讨论。

## 使用

```sh
# 本地 diff 审查（传入 --fresh 可忽略已有检查点从头运行）
margo
# 工作区（已暂存、未暂存、未跟踪）对比 merge-base(main, HEAD)
margo review --base main
margo review --base main --fresh
# 只审查已提交内容：merge-base(main, HEAD)..HEAD
margo review --base main --head HEAD

# GitHub PR 草稿流程
margo pr owner/repo#123
margo pr owner/repo#123 --fresh
margo drafts
margo drafts preview <draft-id>
margo post <draft-id>
margo discard <draft-id>

# 后台服务与审查记录
margo serve
margo serve status
margo jobs
margo jobs retry <attempt-id>
```

完整子命令与参数见 `margo --help`，当前生效默认值与覆盖来源见 `margo config explain`。

关键行为约定：

- **统一审查流水线**：所有非空改动统一走 `Survey -> Planner -> 并行方向 Reviewer -> Recheck` 流水线，确保先做客观代码调研再做缺陷判断。同一次审查内全部 Agent 共享字节完全一致的 L0-L2 提示词缓存前缀（`prompts/system.md` 与工具定义、`prompts/context-repo.md`、`prompts/context-change.md`），内部推理与中间交接默认使用英文，面向用户的最终意见与评估按配置的语言输出（`zh`/`en`/`ja`）。逼近模型上下文窗口上限时由确定性安全熔断裁剪超长工具输出并限制收尾输出上限。常规完整审查会落盘结构化的 `metrics.json`、`usage.json` 与 `manifest.json`；`margo-tray` 通过本地 API 展示实时 Worker 流式输出与按时间范围切片的用量统计。
- **可续接检查点**：审查过程按输入指纹持久化双层检查点（包含 `survey`、`planner`、各方向 `reviewer` 与 `recheck` 阶段结果，以及同一模型端点下的多轮工具调用进度）。任务中断、瞬时报错重试、`margo serve` 重启或 `@pool` 跨模型容灾切换时会自动断点续接；在 `margo review`、`margo pr` 或 `margo jobs retry` 中传入 `--fresh` 可强制从头重跑，代码 diff 一旦变化也会自动使旧检查点失效。历史配置中的 `plan: "groups"` 与 `intensity` 仍保持兼容并统一走当前审查流水线。
- 启用 `watch.wait_for_checks` 后，自动审查会区分「确认没有 CI」和「无法读取 CI」（含 403/404）。CI 失败或无法读取时不会放行。服务运行期间，同一提交从轮询间隔开始按倍数退避重查，间隔最长一小时，最多重查 24 小时；若配置的间隔或限流等待时间更长，则以更长者为准。暂停时停止重查。重查结束后，可手动发起审查或推送新提交。已确认仍在运行的 CI 则沿用原有规则，自首次发现提交起最多等 30 分钟。
- `watch.who: requested` 只识别对个人的审查请求，不推断团队成员身份。自动发布前若不再符合条件，草稿会保留在本地；重新请求审查不会自动补发已有草稿。
- 手动审查只生成本地草稿；只有当最终生效的自动发布已开启（全局 `watch.auto_post` 或通过 `repos[].auto_post` 按仓库覆盖）时，自动轮询审查才会自动发布。若重试耗尽后仍存在失败或超时的子 agent（不完整草稿），系统会自动跳过自动发布并将草稿保留为本地 `open` 状态供人工核查。
- 发布中断后若草稿标记为待核对，运行 `margo post <draft-id> --reconcile` 核对原审查结果，不会重复提交。
- 升级前先停止 `margo serve` 与 `margo-tray` 并备份状态目录，重启后用 `margo serve status` 核对运行版本。

### 文件系统后端与 LayerFS

Git 仍是唯一必需的外部运行时。可在 `config.json` 顶层的 `fs` 区块中配置文件系统后端：

- `local`（默认值与最终兜底后端）：跳过 LayerFS 探测。本地工作区审查直接读取磁盘，提交区间、PR 和服务审查使用分离式 Git Worktree。
- `git-tree`：零落盘的 Git 对象库后端，直接从 Git 对象读取已提交文件树，不在磁盘创建分离式 Worktree（适用于提交区间、PR 和服务审查）。
- `layerfs`：使用 LayerFS v2 快照进行提交区间、PR 和服务审查，并支持将本地工作区改动投影到冻结的 LayerFS 快照中，避免审查中途磁盘修改造成漂移。探测或同步失败时，Margo 会输出警告并回退到 `local`（提交审查使用分离式 Git Worktree，工作区审查使用当前工作目录）；快照就绪后的运行时读取失败，已提交 LayerFS 审查会回退到同一固定提交上的 `git-tree`，工作区 LayerFS 审查会回退到 `local` 本地磁盘。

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

## 文档与开发测试

参见[文档索引与架构总览](README.md)，包含：

- [离线评测与实验开关](../eval/EXPERIMENTS.md)
- [GitHub 故障恢复与 PR 调度验收文档](github-recovery-acceptance.md)
- [仓库配置任务索引与测试命令](repo-settings-acceptance.md)
- [桌面 UI 改版验收记录](desktop-ui-acceptance.md)

```sh
gofmt -l cmd internal prompts
go vet ./...
go test ./...
```

本地运行评测用例：

```sh
go run ./cmd/margo-eval run eval/cases/<case>.json --model <id>
```

## 许可证

Copyright 2026 klarkxy。基于 Apache License 2.0 发布，详见 [LICENSE](../LICENSE)。
