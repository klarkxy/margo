# Margo

<p align="center">
  <img src="assets/margo.png" alt="蜡笔画风格的 Margo：戴着缀花棋盘格礼帽的紫瞳少女，戴手套的双手托着下巴微笑" width="360">
</p>

<p align="center"><em>Margo has notes.</em></p>

[English](../README.md)

Margo 是一个本地优先的 diff 代码审查 agent。它通过只读仓库工具审查未提交改动、已提交区间或 GitHub pull request，直接报告发现而不做误报过滤，支持输出终端文本、JSON、Markdown 或本地 GitHub review 草稿。

当前状态：早期开发。本地审查、GitHub PR 草稿与确认发布、后台服务（队列、PR 轮询、重试）、增量复审和原生桌面托盘均已实现；托盘界面尚未在真实桌面上完成手动验收。

## 安装

```sh
go install github.com/klarkxy/margo/cmd/margo@latest
```

运行 Margo 需要 `PATH` 中已安装 `git`。

## 使用

审查当前仓库的未提交改动：

```sh
margo review
```

不带子命令直接运行 `margo` 等同于 `margo review`。

按 merge base 审查两个提交之间的改动：

```sh
margo review --base <revision> [--head <revision>]
```

指定输出格式与运行参数：

```sh
margo review --json
margo review --md
margo review -v --model deepseek/deepseek-flash --effort low --plan survey --timeout 45m
```

`--plan` 支持 `survey`（默认：先调研改动，再按方向分叉审查）和 `groups`（按文件分组审查）。Margo 不设验证过滤阶段，是否属于误报由读者或调用 Margo 的 agent 自行判断。

列出已配置供应商下支持工具调用的模型，或非交互式保存默认模型：

```sh
margo models
margo models --set deepseek/deepseek-flash
margo models --set openai/gpt-6.2-astra --repo owner/repo
margo models --repo .
```

`--set` 只接受工具调用模型列表中的 ID。`--repo` 用于更新指定仓库的配置而非全局默认值：传入 `owner/repo` 时按条目 `name` 忽略大小写匹配，不存在则新建；传入 `.` 或其他本地路径时解析到 git 根目录并按 `path` 匹配，不存在则新建，并优先取第一个 GitHub remote 作为 `name`。交互式选择会保存到同一目标。

检测指定模型最适合的流式协议：

```sh
margo doctor [model]
```

## 模型配置

在 `os.UserConfigDir()/margo/config.json` 中配置模型供应商。Margo 支持 `openai-chat`、`openai-responses` 和 `anthropic` 三种流式协议；API key 仅从 `api_key_env` 指定的环境变量读取，不会以明文保存。

```json
{
  "providers": [
    {
      "name": "deepseek",
      "protocol": "openai-chat",
      "base_url": "https://api.deepseek.com/v1",
      "api_key_env": "DEEPSEEK_API_KEY"
    }
  ]
}
```

如果未显式配置供应商，Margo 会自动探测 `127.0.0.1` 上的本地 `magpie` 网关（默认端口 `3425`，或从 magpie 设置文件只读读取的 `port`）。检测到后使用网关 key `magpie-margo`，并可通过 `margo models` 列出可用模型。

供应商配置中显式写了 `protocol` 时直接使用，不做检测。否则，对于在 magpie 中宣告 `native_endpoints` 的模型，Margo 按这些端点直接选择协议，不运行 doctor；其余模型如果没有缓存的协议检测结果，会在开始审查前自动运行 `doctor` 检测。如果 magpie 的模型列表本身在重试后仍拉取失败，未配置 `protocol` 时审查直接报错，不退回 doctor；已配置时审查继续，但上下文窗口未知并输出警告。

## 审查配置

`--timeout` 是整次审查的 wall-clock 超时上限；`idle_timeout` 是模型流的无数据空闲上限，SSE 注释 keepalive 会重置空闲计时。模型、推理强度和超时配置均保存在 `os.UserConfigDir()/margo/config.json`：

```json
{
  "model": "deepseek/deepseek-flash",
  "effort": "high",
  "idle_timeout": "2m",
  "timeout": "45m",
  "models": {
    "anthropic/claude-sonnet-5-5": { "effort": "high", "idle_timeout": "5m" }
  },
  "github": { "user": "margorita114514" },
  "watch": { "auto_post": false, "owners": ["klarkxy"] },
  "labels": {
    "approved": "review/approved",
    "changes_requested": "review/changes-requested",
    "needs_decision": "review/needs-decision",
    "re_review": "review/re-review",
    "reviewer": "reviewed-by/other"
  },
  "repos": [
    {
      "name": "owner/repo",
      "path": "/path/to/local/clone",
      "model": "openai/gpt-6.2-astra",
      "effort": "low"
    }
  ]
}
```

配置优先级：

- `model`：`--model` > 匹配仓库条目的 `model` > 顶层 `model`
- `effort`：`--effort` > 匹配仓库条目的 `effort` > `models[model].effort` > 顶层 `effort`
- `idle_timeout`：`models[model].idle_timeout` > 顶层 `idle_timeout` > `2m`
- `timeout`：`--timeout` > 顶层 `timeout` > 无上限

`models` 下的键按最终选中的模型 ID 匹配，无论其来自命令行参数、仓库条目还是顶层配置。运行前，Margo 会在 stderr 输出 `model: <id> (<source>)`，其中 `<source>` 为 `flag`、`repo <name-or-path>` 或 `config`。

`watch.auto_post` 默认为 `false`。为 `true` 时，服务执行的任务（显式入队和轮询审查）在成功后按与人工发布相同的路径自动发布草稿，不做额外的内容过滤；直接执行的 `margo pr` 不受影响。自动发布失败时，草稿保持 `open` 以供人工发布，错误会写入服务日志。

上面 `labels` 中的取值是 DS-Bot 仓库的示例。该配置块为可选项，默认所有字段为空；全部为空时 Margo 不调用任何标签 API。发布成功后，Margo 会移除 PR 上已配置的 verdict 与重审标签（本次 verdict 对应的目标标签除外），再把仓库中已存在的目标标签和 reviewer 标签添加到 PR。Margo 绝不创建标签；标签 API 失败只会作为警告返回，不影响发布结果。

`watch.owners` 让服务按 owner 发现仓库：每个 owner 最多每小时列一次仓库，跳过 fork、archived、disabled 仓库，并与显式 `repos[]` 一起 watch；显式条目的 path/model/effort 优先。没有配置 path 的发现仓库只在任务需要时按需克隆到缓存 `repos/<owner>/<repo>`；`margo pr` 对 `watch.owners` 中的 owner 也使用同样的回退。

执行 `margo pr` 时，Margo 匹配 `name` 与 PR 所在 `owner/repo` 相同的仓库条目（忽略大小写）。执行 `margo review` 时，先将当前仓库的 git 根目录与条目的 `path` 匹配，未命中再通过 git remotes 匹配 `name`。Margo 绝不从被审查仓库本身读取模型、推理强度或超时设置，仓库路径和 remote 仅用于定位 `config.json` 中的对应条目。

## GitHub pull request 审查

为处于 open 状态的 pull request 生成本地审查草稿：

```sh
margo pr owner/repo#123 --model deepseek/deepseek-flash
margo pr owner/repo#123 --full
```

参数也可以直接传 PR URL。Margo 会先在 `os.UserConfigDir()/margo/config.json` 的 `repos` 中查找 `name` 匹配 `owner/repo` 的条目（忽略大小写）：

```json
{
  "repos": [
    { "name": "owner/repo", "path": "/path/to/local/clone" }
  ]
}
```

如果未找到匹配条目且当前目录的某个 git remote 指向该 GitHub 仓库，Margo 会直接使用当前目录作为本地 clone。命令会将 `refs/pull/<number>/head` 拉取到 `refs/margo/pull/<number>/head`，在临时 worktree 中审查 merge-base 区间，并将草稿保存到 SQLite 数据库 `os.UserCacheDir()/margo/state/margo.db`，直接执行时不会自动发布。旧版本的 `drafts/*.json` 草稿会在首次使用时自动导入并迁移至 `drafts.migrated/`。保存新草稿时，同一 PR 尚未发布的旧草稿会被标记为 `stale`。

当某个 PR 已经发布过审查后，后续再对其运行 `margo pr` 时，只要新 head 是上次已审查 head 的线性后代，Margo 会自动执行增量复审：审查者仅查看新增提交，但文件清单与行号定位仍覆盖整个 PR。已发布过的发现不会重复报告；Margo 会复查尚未关闭的发现，并在确认修复后回复原讨论线程。若发生 force push、存在合并提交、merge-base 变化或指定了 `--full`，则会强制完整复审。存在增量信息时，JSON 输出会包含 `since` 和 `rechecks`。

每次 `margo pr` 运行都会记录为一个任务，并在 stderr 输出 `Job: <id>`。指定 `--json` 时，stdout 输出 `draft_id`、`job_id`、`findings` 以及与 `margo review --json` 相同的 `metadata`。

查看草稿、预览完整发布内容以及管理任务记录：

```sh
margo drafts [--json]
margo drafts <draft-id> [--json]
margo jobs [job-id] [--json]
margo jobs wait <job-id> [--json]
margo jobs retry <job-id>
margo jobs discard <job-id>
```

启动本地后台服务以轮询关注的仓库并执行队列任务，或通过 `--queue` 将 PR 审查交由后台服务处理：

```sh
margo serve
margo pr owner/repo#123 --queue [--json]
```

检查预览无误后发布草稿：

```sh
margo post <draft-id>
margo post <draft-id> --drop <finding-id>[,<finding-id>...]
margo post <draft-id> --yes
margo post <draft-id> --yes --json
```

标准输入为终端时，`margo post` 会提示人工确认；非交互环境下必须显式传入 `--yes`。使用 `--json` 时同样需要 `--yes`，并输出 `review_id` 和 `html_url`。同一份草稿同一时间只允许一个进程发布。以下情况会拒绝发布：草稿已发布、状态不为 `open`、对应 PR 已关闭或 head SHA 已变更（后两种情况会将草稿标为 `stale`）。发布成功后会创建一条 `event` 固定为 `COMMENT` 的 GitHub review：可锚定到改动行的发现作为行内评论，其余发现写入 review 正文。即使剔除后没有可发布发现、也没有已解决复查，草稿仍会发布为只有正文的 review，并作为下一轮增量审查的基线。

review 正文以 Margo 的隐藏 head 元数据开始，随后是 `Review: <verdict>` 和 ``Reviewer: [Margo](https://github.com/klarkxy/margo) (<model>, effort <level>) @ `<sha7>` ``。该行中的 Margo 是指向 https://github.com/klarkxy/margo 的 Markdown 链接；括号内以逗号分隔去掉提供商前缀（最后一个 `/` 之后的部分）的模型名和 `effort <level>` 形式的推理强度，未记录的项省略，两者都未记录时省略整个括号。这两行固定为英文；其余各节使用配置语言。任一实际发布的新发现为 critical 或 high，或任一 critical/high 发现的复查结果仍为 `open` 时 verdict 是 `changes-requested`；否则存在未完整审查方向、文件因大小限制或 agent 失败而未审查，或任一 critical/high 发现的复查结果为 `unclear` 时是 `needs-decision`；其余情况是 `approved`。`resolved` 复查和 medium 及以下发现的 `open` / `unclear` 复查不影响 verdict。medium 及以下新发现仍会发布，零新发现本身不妨碍 `approved`。

只有 `bug` 和 `security` 类型的发现会被发布。旧草稿中的 `investigate` 发现永不发布，仅在本地预览中标注为不发布。

丢弃草稿（记录会保留，状态记为 `discarded`）：

```sh
margo discard <draft-id>
```

退出码：

- `0`：成功（不论是否有发现）
- `1`：运行失败
- `2`：参数或配置错误
- `3`：被拒绝或已取消（例如草稿已过期或已发布、取消确认或按下 Ctrl-C）

## 桌面托盘

`margo-tray` 是可选的原生桌面托盘应用。`margo-tray.exe` 可独立使用：双击后会通过隐藏的 `margo-tray serve` 子命令在独立进程中启动自己的后台服务，托盘用途无需 `margo.exe`。托盘 UI 仅通过本地服务 API 通信，通过系统通知提醒待发布草稿和失败任务，并支持检查、剔除、发布、重试或手动触发审查。关闭窗口只会将其隐藏，如需退出托盘请使用托盘菜单中的退出项；托盘退出后后台服务仍会继续运行。命令行使用仍需要 `margo.exe`。

在 Windows 上构建为 GUI 可执行文件：

```sh
go build -ldflags -H=windowsgui -o margo-tray.exe ./cmd/margo-tray
```

在其他桌面平台上构建：

```sh
go build ./cmd/margo-tray
```

## GitHub 认证

未配置 `github.user` 时，GitHub token 按以下顺序解析：`GH_TOKEN`、`GITHUB_TOKEN`、`gh auth token`。配置 `github.user` 后，token 只来自 `gh auth token --hostname github.com --user <user>`；首次写请求前 Margo 会用 `GET /user` 验证登录名，不匹配时拒绝写入，因此不会用错误账号发布 review。`margo pr` 用它读取 PR 元数据，`margo post` 用它发布 review。token 仅在 GitHub 客户端内部与缓存克隆 git 进程的注入环境中使用，绝不会写入提示词、草稿、日志、命令行参数、`.git/config` 或错误信息。`github.user` 只在服务启动时读取，修改后需重启服务生效。注意 `watch.who` 的比较基准是 token 对应的账号：配置 `github.user` 后默认值 `mine` 匹配的是 bot 账号而非用户本人，应把 `who` 设为 `requested` 或 `all`（服务启动时检测到这种组合会打印警告）。

## 许可证

Copyright 2026 klarkxy。Margo 基于 Apache License 2.0 发布，详见 [LICENSE](../LICENSE)。
