# Margo

<p align="center">
  <img src="assets/margo.png" alt="蜡笔画风格的 Margo：戴着缀花棋盘格礼帽的紫瞳少女，戴手套的双手托着下巴微笑" width="360">
</p>

<p align="center"><em>Margo has notes.</em></p>

[English](../README.md)

Margo 是一个本地优先的 git diff 与 GitHub PR 代码审查 agent。它通过只读仓库工具检查改动，并输出终端文本、JSON、Markdown 或本地 GitHub review 草稿。未验证的假设标记为 `investigate`，仅保留在本地结果中（可用 `margo drafts <draft-id> --json` 查看），不会发布到 GitHub。

## 核心特性

- **本地 diff 审查**：审查未提交改动或任意提交区间（`--base` / `--head`）。
- **GitHub PR 草稿与增量复审**：在临时 worktree 中审查 PR、将草稿存入 SQLite、预览确认后再发布，并在后续提交上自动执行增量复审。
- **后台服务与桌面托盘**：使用 `margo serve` 轮询仓库与处理队列，或通过可选原生托盘应用 `margo-tray` 管理草稿与任务。
- **多协议流式模型支持**：支持 `openai-chat`、`openai-responses`、`anthropic`，非回环端点默认强制 HTTPS（显式配置或授权后支持本地 `magpie` 网关）。

## 安装

目前没有预编译二进制，需要用 Go 从源码安装。前提条件：

- `PATH` 中已安装 `git`。
- Go 1.27.3 或更高版本。Go 1.21 及以上会自动下载匹配的工具链（设置了 `GOTOOLCHAIN=local` 时除外）。
- 一个支持 `openai-chat`、`openai-responses` 或 `anthropic` 协议的 provider 的 API 密钥。

不需要 C 编译器。

### 1. 安装 CLI

固定到一个已知提交，保证每台机器构建同一份代码。下面的提交是经过测试的 `master` 版本；升级时换成 `master` 上更新的提交即可（`@latest` 安装 `master` 的最新提交）：

```sh
go install github.com/klarkxy/margo/cmd/margo@e08ea908680dafe6fe9f9d5d22366780e2d8e2c0
```

### 2. 将 Go 的 bin 目录加入 `PATH`

设置了 `GOBIN` 时，`go install` 写入 `$(go env GOBIN)`；否则写入 `GOPATH` 第一项下的 `bin` 目录（默认 `~/go/bin`，Windows 为 `%USERPROFILE%\go\bin`）。

Linux 和 macOS（bash 或 zsh；zsh 请改用 `~/.zshrc`）：

```sh
gobin="$(go env GOBIN)"; [ -n "$gobin" ] || gobin="$(go env GOPATH | cut -d: -f1)/bin"
echo "export PATH=\"$gobin:\$PATH\"" >> ~/.bashrc
export PATH="$gobin:$PATH"
margo --help
```

Windows 上，Go 安装程序已把 `%USERPROFILE%\go\bin` 加入用户 `Path`。若改过 `GOBIN` 或 `GOPATH`，在 PowerShell 中把该目录加入用户 `Path` 和当前会话：

```powershell
$gobin = go env GOBIN; if (-not $gobin) { $gobin = (go env GOPATH).Split(';')[0] + '\bin' }
$userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
[Environment]::SetEnvironmentVariable('Path', ((@($userPath, $gobin) | Where-Object { $_ }) -join ';'), 'User')
$env:Path += ";$gobin"
margo --help
```

已在运行的程序（如 Windows Terminal 或资源管理器）打开的新终端可能仍沿用旧的 `Path`；若新终端仍找不到 `margo`，请注销后重新登录。

### 3. 配置 provider 与模型

在 Margo 配置目录（`os.UserConfigDir()/margo`）中创建 `config.json`：

| 系统 | 配置文件 |
| --- | --- |
| Linux | `~/.config/margo/config.json`（或 `$XDG_CONFIG_HOME/margo/config.json`） |
| macOS | `~/Library/Application Support/margo/config.json` |
| Windows | `%AppData%\margo\config.json`（PowerShell：`$env:APPDATA\margo\config.json`） |

写明 provider 名称、协议、HTTPS 基础地址，以及保存密钥的环境变量名。`model` 写成 `<provider 名称>/<模型 id>`：

```json
{
  "model": "deepseek/deepseek-flash",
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

Margo 不会保存密钥。在运行 Margo 的 shell 中设置密钥，然后探测模型：

```sh
export DEEPSEEK_API_KEY=...
margo doctor
```

Windows PowerShell：

```powershell
$env:DEEPSEEK_API_KEY = "..."
margo doctor
```

`margo doctor` 会依次尝试三种协议，每种协议输出一行，例如 `openai-chat: system=true tools=true cache=false`。检查失败时它也以 0 退出，所以请查看与所配 `protocol` 对应的那一行：`system=true tools=true` 表示流式响应和工具调用可用；密钥或模型 id 错误等问题会显示在该行括号中。

`margo models` 只查询第一个 provider 的 `/v1/models`，并列出标记了 `tool_call: true` 的模型（本地 `magpie` 网关会提供该字段）。多数其他 provider 不返回该字段，因此会显示 `no tool-capable models found`（或列表请求的错误）；此时请在 `config.json` 中写入 `model` 或传入 `--model`。全部设置见[配置](#配置)。

### 4. 运行第一次本地审查

在有未提交改动的 git 仓库中运行 `margo`：

```sh
cd /path/to/your/repo
margo
```

它会在 stderr 输出 `model: <id> (config)`，再提示正在审查实时工作树，最后输出审查发现或 `No findings.`。工作树没有改动时也会输出 `No findings.` 而不审查任何内容；改动只涉及 lockfile、二进制、生成文件、敏感路径或超限文件时同样如此，这些文件会列在 `Not reviewed:` 下。请先确认 `git status` 显示有源码改动。本地审查不需要 GitHub 凭据；`margo pr`、`margo post` 和 `margo serve` 需要（见[配置](#配置)中的 **GitHub 认证**）。

### 可选：桌面托盘

`margo-tray` 是独立程序，会启动并连接自己的后台服务。请从与 CLI 相同的提交安装，只运行对应平台的命令；Windows 上的 `-H=windowsgui` 会生成无控制台窗口的 GUI 程序。

Windows：

```sh
go install -ldflags=-H=windowsgui github.com/klarkxy/margo/cmd/margo-tray@e08ea908680dafe6fe9f9d5d22366780e2d8e2c0
```

macOS 和 Linux：

```sh
go install github.com/klarkxy/margo/cmd/margo-tray@e08ea908680dafe6fe9f9d5d22366780e2d8e2c0
```

在源码 checkout 中，`go build ./cmd/margo-tray`（Windows：`go build -ldflags -H=windowsgui -o margo-tray.exe ./cmd/margo-tray`）构建的是同一个程序。运行 `margo-tray` 启动。Linux 需要 GTK 3（Debian/Ubuntu 上为 `libgtk-3-0`）和图形会话；托盘图标还需要 `libayatana-appindicator3-1`，缺少时只显示窗口。

托盘的后台服务与 `margo serve` 一样会监视 GitHub，因此需要 **GitHub 认证**（见[配置](#配置)），否则托盘会显示“服务启动失败”。模型密钥只在审查调用模型时才读取，缺少密钥不会让服务停止，但它发起的审查会失败。从启动器、桌面快捷方式或双击启动的程序看不到终端中导出的变量：请在该终端中启动 `margo-tray`，或把 `DEEPSEEK_API_KEY` 设为用户环境变量。`gh auth login` 可以代替 `GH_TOKEN` 完成 GitHub 认证，但不能代替模型密钥。

### 升级与回退

1. 退出托盘并停止后台服务（前台运行的 `margo serve` 可按 Ctrl+C 停止，否则停止后台的 `margo serve` 或 `margo-tray serve` 进程）。仅退出托盘不会停止独立运行的后台服务。备份前也应结束其他 Margo 命令。
2. 停止后备份 Margo 缓存下的整个 `state` 目录，包括 `margo.db` 和存在的 `margo.db-wal` / `margo.db-shm` 文件。缓存位于 `os.UserCacheDir()/margo`（Linux 通常为 `~/.cache/margo`）。
3. 将 CLI 和已安装的托盘一同更新至同一发布版本或提交。用新版 `margo serve` 重启服务，或启动新版托盘。运行 `margo serve status` 或打开托盘设置页的「界面、语言与存储」，确认**正在运行的服务**的构建版本和数据库架构；服务在线不代表它已经更新。

持久状态现在存放在独立于缓存的持久状态目录中：Windows 上仍在缓存路径 `%LOCALAPPDATA%\margo\state`，macOS 上移到 `~/Library/Application Support/margo/state`，其他平台移到 `$XDG_DATA_HOME/margo/state`（或 `~/.local/share/margo/state`）。升级后首次运行时，只要旧位置没有服务正在运行，margo 会把 `margo.db`（连同 WAL/SHM 配套文件）、`doctor.json` 与 `serve.log` 从旧的缓存 `state` 目录移动到新位置，并在旧目录留下 `MOVED.txt` 标记；日志、工作树与克隆的仓库仍留在缓存目录中。如需回退：停止 margo，把数据库文件组复制回旧的缓存 `state` 目录，并删除 `MOVED.txt`。

新版第一次打开数据库时就可能迁移架构，`margo drafts` 或 `margo jobs` 等命令也会打开数据库。`margo serve status` 查询正在运行的服务，不会打开数据库。若数据库架构已经超出旧版支持范围，请再次停止 Margo，一并恢复升级前的数据库及其配套文件，再运行旧版程序。不要在恢复后的数据库旁保留新版的 WAL 或 SHM 文件。恢复备份会丢弃备份后写入数据库的变更。

## 快速开始

```sh
# 审查当前仓库未提交改动（等同于 `margo review`）
margo

# 按 merge base 审查已提交区间
margo review --base main

# 指定输出格式与模型/推理强度/计划模式
margo review --json
margo review --md
margo review -v --model deepseek/deepseek-flash --effort low --plan survey

# 查看/设置工具调用模型，或检测流式协议
margo models
margo models --set deepseek/deepseek-flash
margo doctor [model]
```

不带前缀的模型 ID 使用首个 provider。用 `provider/model-id` 显式指定 provider，例如 `magpie/auto/grok-4.7`。若模型 ID 本身包含斜杠，可用 `//model-id` 在首个 provider 上选择该 ID，例如 `//auto/grok-4.7`。`margo models --set` 保存选择时不会查询模型目录；可用 `margo doctor [model]` 检测连接和模型能力。

### GitHub Pull Request 审查

```sh
# 生成本地审查草稿（不会自动发布）
margo pr owner/repo#123
margo pr owner/repo#123 --full

# 查看草稿与任务
margo drafts
margo drafts <draft-id>
margo jobs

# 在本地预览，不连接 GitHub，也不修改草稿
margo drafts preview <draft-id> [--drop finding-id[,finding-id...]] [--json]

# 预览确认后发布（可用 --drop 剔除单条发现）
margo post <draft-id>
margo post <draft-id> --yes --json

# 启动后台服务或将 PR 审查入队
margo serve
margo pr owner/repo#123 --queue
margo jobs wait <job-id> --timeout 10m
```

预览 JSON 包含 `owner`、`repo`、`number`、`head_sha`、`body` 和 `comments`。预览已发布的草稿时，使用发布时记录的剔除项。预览不会检查 PR 的当前头提交；发布时仍会检查，并需要确认或传入 `--yes`。

`jobs wait` 会在任务完成并生成草稿后显示草稿 ID 和查看命令。轮询默认最多等待 45 分钟；超时（退出码 `4`）或按 Ctrl-C（退出码 `3`）只会停止等待，不会取消任务。`--json` 输出任务数据，并在有草稿时包含 `draft_id` 和 `next_step`。`jobs retry` 和 `jobs discard` 也支持 `--json`，成功时返回 `id` 和 `status`。成功解析 `--json` 后，任务命令会向标准输出写入 JSON 格式的错误；参数语法错误提示和帮助仍写入标准错误。

托盘的 **暂停轮询** 只会停止自动发现新的 PR 审查任务。服务仍会运行、处理已有队列（包括已入队的自动发现任务），并继续接收手动入队的任务。

任一先前已发布的 `critical`/`high` 发现仍处于 `open`（或 `unclear`）状态时，即使 PR 的头提交未变，也不会判定为通过：`open` 对应 `changes-requested`；若没有其他要求修改的发现，`unclear` 对应 `needs-decision`。

退出码：`0` 成功，`1` 运行失败（含启动时 `config.json` 无法读取、解析失败或配置无效），`2` 参数错误或配置校验失败（如缺少模型或时长非法），`3` 被拒绝或已取消，`4` 等待任务超时。

如果 `margo drafts` 显示 **reconciliation pending**（发布结果待核对），请运行 `margo post <draft-id> --reconcile`，查找原来的 GitHub 审查并修复本地回执及发现记录。此命令不会发布新审查。若 GitHub 曾返回 422，核对可以删除匹配的待提交审查，并清除被拒绝的发布意图，但不会重新发布。只有核对成功并明确提示已清除发布意图、未发送审查时，才运行 `margo post <draft-id>`，使用已保存的排除项预览并确认重新发布。清理后如需非交互发布，必须同时指定 `--yes` 和明确的 `--drop` 列表（用 `--drop=` 保留所有发现）。若发布进程中断，可能需要等五分钟的发布租约过期后再核对。 如果找不到匹配的已提交审查且仍提示待核对，发布意图会保留；再次运行 `margo post` 也不会发送新审查。

## 配置

配置文件位于 `os.UserConfigDir()/margo/config.json`。非回环 `providers` 强制使用 `https://`，默认拒绝跨源重定向与协议降级，显式配置的 `providers` 仅通过 `api_key_env` 指定的环境变量读取 API key。当 `providers` 为空时，本地 `magpie` 探测需显式授权（配置 `"allow_local_magpie": true` 或设置 `MARGO_ALLOW_LOCAL_MAGPIE=1`）并校验本地 `magpie/settings.json` 中的 `instance_id`：

```json
{
  "model": "deepseek/deepseek-flash",
  "effort": "high",
  "idle_timeout": "2m",
  "timeout": "45m",
  "providers": [
    {
      "name": "deepseek",
      "protocol": "openai-chat",
      "base_url": "https://api.deepseek.com/v1",
      "api_key_env": "DEEPSEEK_API_KEY"
    }
  ],
  "repos": [
    {
      "name": "owner/repo",
      "path": "/path/to/local/clone"
    }
  ]
}
```

- **优先级**：`model` 依次取 `--model` > `repos[]` > `people[]`（仅 `margo pr`）> 顶层；`effort` 依次取 `--effort` > `repos[]` > `people[]`（仅 `margo pr`）> `models[<id>]` > 顶层；`idle_timeout` 依次取 `models[<id>]` > 顶层 > 默认 `2m`；`timeout` 依次取 `--timeout` > 顶层（留空表示无上限）。`timeout` 限制的是审查的有效工作时间：等待 worker 槽位的时间不计入；`watch.job_timeout` 则限制单个任务的总墙钟时间。
- **审查强度**：`intensity` 可选 `light`（轻，默认）、`medium`（中）、`heavy`（重）。当 diff 过大无法整体探索、退回按文件分组审查时，轻最多 6 个审查分组，中最多 12 个，重不设上限。超出上限时先合并分组，仍放不下的文件会标为未审查并阻止批准。可用 `margo review` / `margo pr` 的 `--intensity`、`POST /api/jobs` 的 `"intensity"` 字段，或托盘的入队与重审选项对单个 PR 覆盖。
- **资源占用**：`concurrency`（所有任务共享的并发 agent worker 数，也是 `watch.max_jobs` 的默认值）默认 2，`watch.debounce` 默认 `5m`；`process_priority` 为 `low`（默认值，Windows 下为 `BELOW_NORMAL_PRIORITY_CLASS`，其他平台为尽力而为的 nice 10）或 `normal`，git 子进程以 `-c grep.threads=4 -c pack.threads=2` 限制线程数。子进程会继承降低后的优先级。
- **观察本机资源占用**：托盘遥测页提供本机资源面板（最近一小时的系统与 margo CPU、内存、子进程、worker 槽位、进程优先级）；`margo jobs <id>` 打印单任务的子进程与工具 CPU 时间及任务期间的系统 CPU，`margo serve status` 打印一行负载信息，`GET /api/perf` 返回原始快照。
- **GitHub 认证**：未配置 `github.user` 时依次读取 `GH_TOKEN`、`GITHUB_TOKEN`、`gh auth token`；配置 `github.user` 后仅使用 `gh auth token --hostname github.com --user <user>`（不读取环境变量 token）。token 绝不写入提示词、草稿、日志或 `.git/config`。

重新加载配置失败时，`margo serve` 会继续使用最近一次有效的运行配置。修改 `github.user` 后需要重启守护进程才能生效。如果托盘提示配置已被修改，请重新加载后再保存。
- **查看有效配置**：`margo config path` 打印配置文件位置；`margo config validate [--json]` 校验语法、合法性与未知键（并给出拼写建议）；`margo config explain [--repo owner/repo | --path DIR] [--author LOGIN] [--model ID] [--effort LEVEL] [--timeout DURATION] [--intensity LEVEL] [--json]` 列出每项设置的有效值及其来源（命令行参数、仓库/作者规则、models[] 条目、配置文件、默认值，`watch.max_jobs` 未设置时则继承自 `concurrency`）。注意三个不同的时间上限：`timeout` 只计算审查的有效工作时间（等待 worker 槽位不计入），`watch.job_timeout` 限制单个排队任务的总墙钟时间，`idle_timeout` 限制单条模型流允许的最大静默时长。
- **可选自动化**：可配置 `watch.owners`、`watch.auto_post` 与 `labels` 用于后台轮询与自动打标。自动发布遵循轮询的监听规则：`repos[].watch: true`（或 `watch_mode: "include"`）将仓库加入监听，省略 `watch_mode`（或 `watch: false`）会继承 `watch.owners` 自动发现，而 `watch_mode: "exclude"` 可将仓库显式排除在所属账号的仓库发现范围之外。只有监听任务可以自动发布；手动审查（包括 `--queue`）只生成草稿。当启用 `watch.wait_for_checks`（默认启用）时，监听审查会在 head 提交的检查全部通过后才启动；检查失败的 head 会被跳过，而等待超过 30 分钟仍未完成的 head 仍会照常审查。手动、API 入队与重跑任务不受此限制。

## 开发与测试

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
