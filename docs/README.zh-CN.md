# Margo

<p align="center">
  <img src="assets/margo.png" alt="蜡笔画的 Margo：戴着缀花棋盘格礼帽的紫瞳少女，双手戴着手套托着下巴微笑" width="360">
</p>

<p align="center"><em>Margo has notes.</em></p>

[English](../README.md)

Margo 是一个本地优先的 diff 代码审查 agent。它用只读仓库工具审查未提交改动、两个提交之间的区间或 GitHub pull request，报告的发现不经过误报过滤，并输出终端文本、JSON、Markdown 或 review 草稿。

状态：早期开发。本地审查、GitHub PR 草稿和确认后发布、后台服务（队列、PR 轮询、重试）、增量复审和托盘都已实现；托盘还没有在真实桌面上手动测试过。

## 安装

```sh
go install github.com/klarkxy/margo/cmd/margo@latest
```

Margo 需要 `PATH` 中有 `git`。

## 使用

审查当前仓库中的未提交改动：

```sh
margo review
```

按 merge base 审查两个已提交版本之间的改动：

```sh
margo review --base <revision> [--head <revision>]
```

选择输出和执行选项：

```sh
margo review --json
margo review --md
margo review -v --model klarkxy/deepseek-v4.1-flash --effort low --plan survey --timeout 45m
```

`--plan` 可填 `survey`（默认，先调研再按方向分叉审查）或 `groups`（按文件分组审查）。发现不经过验证过滤；是否误报由用户或替用户工作的 agent 判断。不写子命令时，`margo` 等同于 `margo review`。

列出本地模型供应商可见且支持工具调用的模型，或不经过交互直接保存选择：

```sh
margo models
margo models --set klarkxy/deepseek-v4.1-flash
margo models --set klarkxy/swe-2.1 --repo owner/repo
margo models --repo .
```

`--set` 只接受工具调用模型列表中列出的 ID。`--repo` 把目标改为某个仓库条目而不是全局默认值。`owner/repo` 按条目 name 大小写不敏感匹配，不存在时创建；`.` 或其他已存在的路径解析到 git top-level 后按 path 匹配，不存在时创建，并尽可能用第一个 GitHub remote 作为 name。交互选择保存到同一个目标。

检测某个模型适用哪种流式协议：

```sh
margo doctor [model]
```

## 审查配置

`--timeout` 是整次审查的 wall-clock 上限。`idle_timeout` 是模型流的无数据空闲上限；SSE 注释 keepalive 会重置这个空闲计时。模型、推理强度和超时配置位于 `os.UserConfigDir()/margo/config.json`：

```json
{
  "model": "klarkxy/deepseek-v4.1-flash",
  "effort": "high",
  "idle_timeout": "2m",
  "timeout": "45m",
  "models": {
    "klarkxy/grok-4.6": { "effort": "high", "idle_timeout": "5m" }
  },
  "repos": [
    { "name": "owner/repo", "path": "/path/to/local/clone", "model": "klarkxy/swe-2.1", "effort": "low" }
  ]
}
```

选择优先级：

- model：`--model` > 匹配仓库条目的 `model` > 顶层 `model`
- effort：`--effort` > 匹配仓库条目的 `effort` > `models[model].effort` > 顶层 `effort`
- idle timeout：`models[model].idle_timeout` > 顶层 `idle_timeout` > 2 分钟
- timeout：`--timeout` > 顶层 `timeout` > 无上限

`models` 的键使用最终选中模型的写法，无论它来自 flag、仓库条目还是顶层配置。运行前 Margo 会在 stderr 打印 `model: <id> (<source>)`，source 是 `flag`、`repo <name-or-path>` 或 `config`。

`margo pr` 使用 `name` 与 pull request 的 `owner/repo` 大小写不敏感相等的仓库条目。`margo review` 先把 git top-level 路径与仓库条目的 path 匹配，找不到时再用仓库的 git remotes 匹配条目的 name。模型、推理强度和超时设置都不会从被审查仓库读取；仓库路径和 remotes 只用于在 `config.json` 中找到对应条目。

## GitHub pull request 审查

为处于 open 状态的 pull request 创建本地草稿：

```sh
margo pr owner/repo#123 --model klarkxy/deepseek-v4.1-flash
margo pr owner/repo#123 --full
```

参数也可以是 pull request URL。Margo 先在 `os.UserConfigDir()/margo/config.json` 的 `repos` 中查找 `name` 等于 `owner/repo` 的条目（大小写不敏感）：

```json
{
  "repos": [
    { "name": "owner/repo", "path": "/path/to/local/clone" }
  ]
}
```

如果没有匹配条目，Margo 会检查当前目录的 git remotes；其中一个指向该 GitHub 仓库时，就把当前目录作为本地 clone。命令会把 `refs/pull/<number>/head` 拉取到 `refs/margo/pull/<number>/head`，在临时 worktree 中按 merge-base 区间审查，并把草稿保存到 SQLite 数据库 `os.UserCacheDir()/margo/state/margo.db`。它不会直接发布 review。旧版本存在 `drafts/*.json` 中的草稿会在首次使用时导入，并移动到 `drafts.migrated/`。保存新草稿时，同一 pull request 尚未发布的旧草稿会被标为 `stale`。

某个 pull request 的审查发布后，之后对同一 PR 运行 `margo pr` 时，如果新 head 是上次已审查 head 的线性后代，Margo 会做增量复审：审查者只看到新增提交，但文件清单和行定位仍覆盖整个 PR。已发布过的发现不会重复报告；Margo 会复查尚未关闭的发现，并在确认修复后回复原讨论线程。force push、合并提交、merge-base 变化或传入 `--full` 时会强制完整复审。存在增量信息时，JSON 输出包含 `since` 和 `rechecks`。

每次运行 `margo pr` 都会记录为一个任务，stderr 中打印 `Job: <id>`。加 `--json` 时，stdout 输出 `draft_id`、`job_id`、`findings`，以及与 `margo review --json` 相同的 `metadata`。

列出草稿或查看一个草稿的完整发布预览，以及列出已记录的任务：

```sh
margo drafts [--json]
margo drafts <draft-id> [--json]
margo jobs [job-id] [--json]
margo jobs wait <job-id> [--json]
margo jobs retry <job-id>
margo jobs discard <job-id>
```

运行本机服务以轮询启用 watch 的仓库并执行队列中的审查；`--queue` 会把 pull request 交给服务，而不是在前台审查：

```sh
margo serve
margo pr owner/repo#123 --queue [--json]
```

检查预览后发布草稿：

```sh
margo post <draft-id>
margo post <draft-id> --drop <finding-id>[,<finding-id>...]
margo post <draft-id> --yes
margo post <draft-id> --yes --json
```

标准输入是终端时，`margo post` 会询问确认；不是终端时必须传 `--yes`。`--json` 同样要求 `--yes`，输出 `review_id` 和 `html_url`。同一份草稿同一时间只能由一个进程发布。以下草稿会被拒绝发布：已经发布过的、不处于 open 状态的、drop 后没有可发布发现的、所属 pull request 已关闭的、head SHA 已经变化的；后两种情况会把草稿标为 `stale`。发布成功时会创建一个 `event` 固定为 `COMMENT` 的 GitHub review：可挂到改动行上的发现成为行内评论，其他发布的发现进入 review 正文。

只有 `bug` 和 `security` 发现会被发布。`investigate` 发现永不发布，只在本地预览中显示为 not posted。

丢弃草稿（草稿会保留，状态记为 `discarded`）：

```sh
margo discard <draft-id>
```

退出码：`0` 表示成功，不论有没有发现；`1` 表示运行失败；`2` 表示参数或配置错误；`3` 表示被拒绝或已取消，例如草稿已过期或已发布、确认时选择了不发布，或按了 Ctrl-C。

## 托盘应用

`margo-tray` 是可选的原生桌面托盘界面。它只通过本机 `margo serve` API 工作；服务未运行时会自动启动服务，用通知提示待发布草稿和失败任务，并可以检查、丢弃、发布、重试或手动触发审查。关闭窗口只会隐藏窗口；退出托盘请使用托盘菜单中的退出项。托盘退出后服务仍继续运行。

在 Windows 上构建为 GUI 可执行文件：

```sh
go build -ldflags -H=windowsgui -o margo-tray.exe ./cmd/margo-tray
```

在其他桌面平台上不使用 Windows 专用参数构建：

```sh
go build ./cmd/margo-tray
```

## GitHub 认证

GitHub token 按以下顺序解析：`GH_TOKEN`、`GITHUB_TOKEN`、`gh auth token`。`margo pr` 用 token 读取 pull request 元数据，`margo post` 用它创建 review。token 只在 GitHub 客户端内部使用，不会写入提示词、草稿、日志或错误信息。

## 模型配置

Margo 会先探测 `127.0.0.1` 上的本地 magpie 网关（默认端口 `3425`，或 magpie settings 中只读读取的 `port`）。检测到后使用网关 key `magpie-margo`，并可通过 `margo models` 列出网关模型。

也可以在 `os.UserConfigDir()/margo/config.json` 中配置供应商；API key 只从 `api_key_env` 命名的环境变量读取，程序本身不保存明文密钥。

如果某个模型还没有 doctor 检测结果，Margo 会在开始审查前自动运行协议检测。

## 许可证

Copyright 2026 klarkxy。Margo 按 Apache License 2.0 发布，见 [LICENSE](../LICENSE)。
