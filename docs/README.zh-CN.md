# Margo

<p align="center">
  <img src="assets/margo.png" alt="蜡笔画风格的 Margo：戴着缀花棋盘格礼帽的紫瞳少女，戴手套的双手托着下巴微笑" width="360">
</p>

<p align="center"><em>Margo has notes.</em></p>

[English](../README.md)

Margo 是一个本地优先的 git diff 与 GitHub PR 代码审查 agent。它通过只读仓库工具检查改动，输出终端文本、JSON、Markdown 或本地 GitHub review 草稿。未验证的假设会标记为 `investigate`，仅保留在本地结果中（可通过 `margo drafts <draft-id> --json` 查看），不会发布到 GitHub。

## 核心特性

- **本地 diff 审查**：审查未提交改动或任意提交区间（`--base` / `--head`）。
- **草稿优先的 GitHub PR 审查**：在临时 worktree 中拉取 PR，将草稿保存在本地文件状态存储中，预览确认后再发布，并在新提交上自动做增量复审。
- **后台服务与桌面托盘**：通过 `margo serve` 轮询监听仓库并调度审查，或使用可选的原生桌面应用 `margo-tray` 管理草稿、查看审查记录与遥测数据。
- **多协议流式模型支持**：原生支持 `openai-chat`、`openai-responses` 与 `anthropic`，非回环地址强制 HTTPS，显式授权后也支持本地 `magpie` 网关。

## 安装

目前暂未提供预编译二进制，需使用 Go 从源码安装。环境要求：

- `PATH` 中已安装 `git`
- Go 1.27.3 或更高版本（Go 1.21+ 默认会自动下载匹配的工具链，设置了 `GOTOOLCHAIN=local` 时除外）
- 支持 `openai-chat`、`openai-responses` 或 `anthropic` 协议的模型 API 密钥

不需要 C 编译器。

### 1. 安装 CLI

建议固定提交哈希，保证每台机器构建同一份代码。以下为验证通过的 `master` 提交；升级时换成更新的提交哈希，或使用 `@latest` 安装当前 `master` 最新版本：

```sh
go install github.com/klarkxy/margo/cmd/margo@76dace79c635430cfac3bd062f5da263d8d05bc3
```

### 2. 将 Go 的 bin 目录加入 `PATH`

设置了 `GOBIN` 时，`go install` 会写入 `$(go env GOBIN)`；否则写入 `GOPATH` 第一项下的 `bin` 目录（Linux/macOS 默认 `~/go/bin`，Windows 默认 `%USERPROFILE%\go\bin`）。

Linux 和 macOS（bash 或 zsh；zsh 请将 `~/.bashrc` 改为 `~/.zshrc`）：

```sh
gobin="$(go env GOBIN)"; [ -n "$gobin" ] || gobin="$(go env GOPATH | cut -d: -f1)/bin"
echo "export PATH=\"$gobin:\$PATH\"" >> ~/.bashrc
export PATH="$gobin:$PATH"
margo --help
```

Windows 上，Go 安装程序默认已把 `%USERPROFILE%\go\bin` 加入用户 `Path`。如果改过 `GOBIN` 或 `GOPATH`，可在 PowerShell 中补加到用户 `Path` 和当前会话：

```powershell
$gobin = go env GOBIN; if (-not $gobin) { $gobin = (go env GOPATH).Split(';')[0] + '\bin' }
$userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
[Environment]::SetEnvironmentVariable('Path', ((@($userPath, $gobin) | Where-Object { $_ }) -join ';'), 'User')
$env:Path += ";$gobin"
margo --help
```

已在运行的程序（如 Windows Terminal 或资源管理器）新开的终端可能仍沿用旧的 `Path`。若新终端仍找不到 `margo`，注销后重新登录即可。

### 3. 配置模型供应商与默认模型

在 Margo 配置目录（`os.UserConfigDir()/margo`）中创建 `config.json`：

| 系统 | 配置文件 |
| --- | --- |
| Linux | `~/.config/margo/config.json`（或 `$XDG_CONFIG_HOME/margo/config.json`） |
| macOS | `~/Library/Application Support/margo/config.json` |
| Windows | `%AppData%\margo\config.json`（PowerShell：`$env:APPDATA\margo\config.json`） |

填写供应商名称、协议、HTTPS 基础地址与存放密钥的环境变量名，`model` 写成 `<供应商名称>/<模型 id>`：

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

Margo 不会把密钥落盘。先在运行 Margo 的 shell 中导出密钥，再探测模型：

```sh
export DEEPSEEK_API_KEY=...
margo doctor
```

Windows PowerShell：

```powershell
$env:DEEPSEEK_API_KEY = "..."
margo doctor
```

`margo doctor` 会依次探测三种协议并各输出一行，例如 `openai-chat: system=true tools=true cache=false`。检查失败时退出码仍为 `0`，请查看与所配置 `protocol` 对应的那一行：`system=true tools=true` 表示流式响应与工具调用均可用，密钥错误或模型 ID 无效等原因会显示在该行括号中。

`margo models` 仅查询第一个供应商的 `/v1/models`，并列出带 `tool_call: true` 标记的模型（本地 `magpie` 网关会返回该字段）。多数托管供应商不返回该字段，命令会输出 `no tool-capable models found` 或接口报错；此时直接在 `config.json` 中填写 `model` 或使用 `--model` 即可。完整设置见[配置](#配置)。

### 4. 运行第一次本地审查

在有未提交改动的 git 仓库中运行 `margo`：

```sh
cd /path/to/your/repo
margo
```

Margo 会向 stderr 输出 `model: <id> (config)`，提示正在审查当前工作树，随后打印审查发现或 `No findings.`。

工作树无改动时会直接输出 `No findings.`。如果改动只包含 lockfile、二进制文件、生成文件、敏感路径或超大文件，同样输出 `No findings.`，并将跳过的文件列在 `Not reviewed:` 下。请先确认 `git status` 中有源码变更。本地审查不需要 GitHub 凭据；`margo pr`、`margo post` 与 `margo serve` 需要（见[配置](#配置)中的 **GitHub 认证**）。

### 可选：桌面托盘

`margo-tray` 是独立桌面程序，会拉起并连接自己的后台服务。请与 CLI 从同一提交安装，只运行对应平台的命令；Windows 上加 `-H=windowsgui` 可隐藏控制台窗口。

Windows：

```sh
go install -ldflags=-H=windowsgui github.com/klarkxy/margo/cmd/margo-tray@76dace79c635430cfac3bd062f5da263d8d05bc3
```

macOS 和 Linux：

```sh
go install github.com/klarkxy/margo/cmd/margo-tray@76dace79c635430cfac3bd062f5da263d8d05bc3
```

在本地源码目录中，`go build ./cmd/margo-tray`（Windows：`go build -ldflags -H=windowsgui -o margo-tray.exe ./cmd/margo-tray`）构建的是同一个程序。直接运行 `margo-tray` 即可启动。Linux 需要 GTK 3（Debian/Ubuntu 为 `libgtk-3-0`）与图形会话；显示托盘图标还需要 `libayatana-appindicator3-1`，缺少时仅显示主窗口。

托盘后台服务与 `margo serve` 一样轮询 GitHub，因此需要 **GitHub 认证**（见[配置](#配置)）；缺少凭据时托盘会提示“服务启动失败”。模型密钥只在真正发起审查时读取，缺少密钥不会阻止服务启动，但单次审查会报错。

通过启动器、桌面快捷方式或双击启动的程序不会继承终端里导出的环境变量。请从已导出变量的终端启动 `margo-tray`，或把模型密钥设为用户环境变量。`gh auth login` 可以替代 `GH_TOKEN` 完成 GitHub 认证，但不能替代模型密钥。

### 升级与回退

1. 退出托盘并停止后台服务（前台运行的 `margo serve` 按 Ctrl+C 停止；后台进程需手动结束 `margo serve` 或 `margo-tray serve`）。仅退出托盘不会停止分离运行的后台服务。备份前也请等其他 Margo 命令结束。
2. 停止服务后备份整个 Margo 状态目录：Windows 为 `%LOCALAPPDATA%\margo\state`，macOS 为 `~/Library/Application Support/margo/state`，其他平台为 `$XDG_DATA_HOME/margo/state`（默认 `~/.local/share/margo/state`）。如果是首次升级的旧版 macOS 或 Linux 安装，且 `margo.db` 仍留在旧缓存路径（`~/Library/Caches/margo/state` 或 `~/.cache/margo/state`），也请一并备份该目录。
3. 用同一提交或发布版本替换 CLI 与托盘程序，然后用新版 `margo serve` 或托盘重启服务。运行 `margo serve status` 或打开托盘的「系统配置 > 界面、语言与存储」，核对运行中服务的构建版本；服务在线不代表它已经切换为新版。

持久状态存放在上述状态目录中，与缓存目录分离：

- `format.json`：状态格式版本
- `prs/`：按 PR 拆分的草稿、发布意图与发现台账文档
- `attempts/`：按月分片、只追加的审查尝试事件日志
- `settings.json`：服务运行设置
- `watch-cache.json`：可重建的监听发现缓存
- `serve.log`：后台服务日志

单次审查的运行日志、worktree 与克隆仓库仍留在缓存目录中。`margo serve status` 通过本地 API 查询运行中服务，不会直接打开状态存储。

首次启动若检测到旧版 `margo.db`，Margo 会一次性将其导入文件状态存储，并把数据库文件组（含 WAL/SHM 配套文件）改名为 `margo.db.migrated*`。如需回退，先停止 Margo，将升级前备份的整个状态目录恢复原位后再运行旧版程序；仅使用改名后的旧数据库不含导入后产生的新变更。

## 快速开始

```sh
# 审查当前仓库未提交改动（等同于 `margo review`）
margo

# 按 merge base 审查已提交区间
margo review --base main

# 指定输出格式，或覆盖模型、推理强度与规划模式
margo review --json
margo review --md
margo review -v --model deepseek/deepseek-flash --effort low --plan survey

# 查看/设置模型，或检测流式协议与工具能力
margo models
margo models --set deepseek/deepseek-flash
margo doctor [model]
```

不带前缀的模型 ID 默认走首个供应商。用 `provider/model-id` 显式指定供应商，例如 `magpie/auto/grok-4.7`。如果模型 ID 本身含斜杠，可用 `//model-id` 指定首个供应商，例如 `//auto/grok-4.7`。`margo models --set` 直接写入配置，不会请求模型目录接口；可用 `margo doctor [model]` 验证连通性与工具调用。

### GitHub Pull Request 审查

```sh
# 生成本地审查草稿（不会自动发布）
margo pr owner/repo#123
margo pr owner/repo#123 --full

# 查看草稿与审查尝试记录
margo drafts
margo drafts <draft-id>
margo jobs

# 本地预览（不连 GitHub，也不修改草稿）
margo drafts preview <draft-id> [--drop finding-id[,finding-id...]] [--json]

# 确认发布或丢弃草稿
margo post <draft-id>
margo post <draft-id> --yes --json
margo discard <draft-id>

# 启动后台服务、异步入队审查并等待完成
margo serve
margo pr owner/repo#123 --queue
margo jobs wait <attempt-id> --timeout 10m
```

预览 JSON 包含 `owner`、`repo`、`number`、`head_sha`、`body` 和 `comments`。预览已发布的草稿时，会沿用发布时记录的剔除项。预览不校验 PR 当前的 HEAD 提交；`margo post` 仍会校验并要求交互确认或传入 `--yes`。

`margo jobs` 展示不可变的审查尝试记录（attempt），而非可变任务队列。`margo jobs wait` 在尝试完成并产出草稿后，会输出草稿 ID 与查看命令。轮询默认最多等待 45 分钟；超时（退出码 `4`）或按 Ctrl+C（退出码 `3`）只停止等待，不会取消运行中的审查。传入 `--json` 时，如有草稿会附带 `draft_id` 与 `next_step`。

`margo jobs retry` 支持 `--json`，并沿用原尝试的审查参数。由于审查尝试属于不可变历史，`margo jobs discard` 已移除，丢弃草稿请改用 `margo discard <draft-id>`。成功解析 `--json` 后，`margo jobs` 子命令会将错误以 JSON 写到标准输出；参数语法报错与帮助文本仍输出到标准错误。

托盘中的 **暂停轮询** 只停止自动发现新的 PR。后台服务保持运行，继续完成已请求或进行中的审查，并继续受理手动请求。依赖服务的命令（`margo pr`、`margo jobs`、`margo drafts`、`margo post`、`margo discard`）会在服务未运行时自动拉起它；`margo review` 仍是独立的本地一次性命令。

只要先前已发布的 `critical` 或 `high` 发现仍为 `open` 或 `unclear`，即使 PR 的 HEAD 提交未变化，也不会判定为通过：`open` 对应 `changes-requested`；若无其他必改项，`unclear` 对应 `needs-decision`。

| 退出码 | 含义 |
| --- | --- |
| `0` | 成功 |
| `1` | 运行失败（含启动时 `config.json` 不可读、解析失败或配置无效） |
| `2` | 参数错误或配置校验失败（如缺少模型或时长格式非法） |
| `3` | 被拒绝或已取消 |
| `4` | `margo jobs wait` 等待超时 |

#### 核对中断的发布

如果 `margo drafts` 将草稿标记为 **reconciliation pending**（发布结果待核对），请运行：

```sh
margo post <draft-id> --reconcile
```

该命令会查询原来的 GitHub review 并修复本地回执与发现台账，绝不会发出新的 review。若此前遭遇 GitHub 422 拒绝，核对还可以清理匹配的待提交 review 并清除被拒发布意图，同样不重新发布。

- 仅当核对成功并明确提示已清除意图、未发送审查时，再运行 `margo post <draft-id>` 预览并确认重新发布（沿用已保存的排除项）。清理后如需非交互发布，必须同时传入 `--yes` 与明确的 `--drop` 列表（`--drop=` 表示保留全部发现）。
- 若发布进程中途异常退出，可能需要等待最长五分钟的发布租约过期后再核对。
- 如果查不到匹配的已提交 review 且仍处于待核对状态，发布意图会继续锁定，再次运行 `margo post` 也不会重复发送。

## 配置

配置文件位于 `os.UserConfigDir()/margo/config.json`。非回环 `providers` 强制使用 `https://`，默认拒绝跨源重定向与协议降级，API key 只从 `api_key_env` 指定的环境变量读取。当 `providers` 为空时，自动探测本地 `magpie` 需显式开启 `"allow_local_magpie": true`（或环境变量 `MARGO_ALLOW_LOCAL_MAGPIE=1`），并校验本地 `magpie/settings.json` 中的 `instance_id`：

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

- **配置优先级**：`model` 依次取 `--model` > `repos[]` > `people[]`（仅 `margo pr`）> 顶层；`effort` 依次取 `--effort` > `repos[]` > `people[]`（仅 `margo pr`）> `models[<id>]` > 顶层；`idle_timeout` 依次取 `models[<id>]` > 顶层 > 默认 `2m`；`timeout` 依次取 `--timeout` > 顶层（留空表示不限）。
- **三类超时上限**：`timeout` 只计审查的有效工作时间（等待 worker 槽位不计入）；`watch.job_timeout` 限制单次服务审查的总耗时（墙钟时间）；`idle_timeout` 限制单条模型流允许的最大静默时长。
- **审查强度**：`intensity` 可选 `light`（轻，默认）、`medium`（中）或 `heavy`（重）。当 diff 过大无法整体探索而退回按文件分组时，`light` 最多 6 个分组，`medium` 最多 12 个，`heavy` 不设上限。超出上限会合并分组，仍放不下的文件会标为未审查并阻止批准。可通过 `margo review` / `margo pr` 的 `--intensity`、`POST /api/reviews` 的 `"intensity"` 字段，或托盘的手动审查与重跑选项按 PR 覆盖。
- **资源占用**：`concurrency`（所有审查共享的并发 agent worker 数）默认为 `2`，取代已废弃的 `watch.max_jobs`；`watch.debounce` 默认为 `5m`；`process_priority` 默认为 `low`（Windows 为 `BELOW_NORMAL_PRIORITY_CLASS`，其他平台尽力设为 nice 10），也可改为 `normal`。git 子进程固定附带 `-c grep.threads=4 -c pack.threads=2`，且所有子进程继承降低后的优先级。
- **本机资源观测**：托盘遥测页展示本机资源面板（近一小时系统与 Margo CPU、内存、子进程数、worker 槽位与进程优先级）。`margo jobs <attempt-id>` 打印单次尝试的子进程与工具 CPU 时间，`margo serve status` 输出一行负载摘要，`GET /api/perf` 返回原始快照。
- **GitHub 认证**：未配置 `github.user` 时依次检查 `GH_TOKEN`、`GITHUB_TOKEN` 与 `gh auth token`；配置 `github.user` 后仅调用 `gh auth token --hostname github.com --user <user>` 并忽略环境变量 token。token 绝不写入提示词、草稿、日志或 `.git/config`。
- **配置热重载**：配置重载失败时，`margo serve` 会沿用最近一次有效配置。修改 `github.user` 后需重启服务生效。若托盘保存时提示配置冲突，请先重新加载再保存。
- **查看有效配置**：`margo config path` 打印配置文件路径；`margo config validate [--json]` 校验语法、取值与未知键（附拼写建议）；`margo config explain [--repo owner/repo | --path DIR] [--author LOGIN] [--model ID] [--effort LEVEL] [--timeout DURATION] [--intensity LEVEL] [--json]` 列出每项配置的有效值及来源（命令行参数、仓库/作者规则、`models[]`、配置文件、默认值，以及已废弃的 `watch.max_jobs`）。
- **可选自动化**：可配置 `watch.owners`、`watch.auto_post` 与 `labels` 实现后台轮询与自动打标。自动发布遵循轮询范围：`repos[].watch: true`（或 `watch_mode: "include"`）显式纳入仓库，省略 `watch_mode`（或 `watch: false`）继承 `watch.owners` 自动发现，`watch_mode: "exclude"` 显式排除。只有自动监听触发的审查才会自动发布；手动审查（含 `--queue`）只生成草稿。启用 `watch.wait_for_checks`（默认开启）后，自动审查会等 HEAD 提交的检查全部通过再启动；检查失败的 HEAD 会跳过，等待超过 30 分钟仍未完成则照常审查。手动、API 入队与重跑审查不受此限制。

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
