# Margo

<p align="center">
  <img src="assets/margo.png" alt="蜡笔画风格的 Margo，戴着缀花的棋盘格礼帽" width="300">
</p>

[English](../README.md) · [日本語](README.ja.md)

Margo 是一个本地优先、以命令行为核心的代码审查 agent，面向 Git diff 与 GitHub PR。直接通过 `margo` CLI 与后台服务 `margo serve` 发起审查、查看有证据支撑的意见与覆盖范围、发布草稿以及自动巡检 PR，适合开发者、脚本与编码 agent 使用。可选的桌面托盘应用（`margo-tray`）通过本地 API 连接后台服务，作为状态看板与监控入口。

## 安装 CLI

需要 `PATH` 中的 Git 和与 [go.mod](../go.mod) 匹配的 Go 工具链（无需 C 编译器）。

```sh
go install github.com/klarkxy/margo/cmd/margo@latest
```

也可以从本地源码构建：

**macOS 和 Linux（POSIX Shell）**

```sh
git clone https://github.com/klarkxy/margo.git
cd margo
go build -o margo ./cmd/margo
```

**Windows（PowerShell）**

```powershell
git clone https://github.com/klarkxy/margo.git
cd margo
go build -o margo.exe ./cmd/margo
```

将构建产物加入 `PATH`（或直接执行 `./margo` / `.\margo.exe`）。运行 `margo --help` 查看完整命令列表。

## 快速开始

1. **配置模型供应商。** 添加供应商、选定支持工具调用的默认模型并核验连通性。Margo 会把含代码片段的审查上下文发送到所配置的端点，请选用允许处理目标仓库的端点。详见[供应商配置与数据流向](guide.zh-CN.md#connect-a-model)。

   ```sh
   margo providers add --preset deepseek --key-env DEEPSEEK_API_KEY --model deepseek-chat
   margo doctor --quick
   ```

   如需将密钥存入系统凭据库，可将 `--key-env` 换为 `--key-stdin`；接入 OpenRouter 或自定义网关时传入 `--url`。

2. **审查本地改动。** 在任意 Git 仓库目录下运行（仅本地输出，无需 GitHub 登录）：

   ```sh
   margo review --json                 # 工作区相对 HEAD 的改动
   margo review --base main --json     # 工作区相对 merge-base(main, HEAD) 的改动
   ```

3. **审查 GitHub PR 并发布草稿。** 通过 `margo github login --web`、`margo github import`（需 `gh`）或 `GH_TOKEN`/`GITHUB_TOKEN` 连接 GitHub。`margo pr` 会按需自动拉起本地服务，并始终先保存为本地草稿：

   ```sh
   margo github status --json
   margo pr owner/repo#123 --json
   margo drafts preview <draft-id> --json
   margo post <draft-id>
   ```

   发布前请先查看审查意见、覆盖范围和方向评估；如不发布，可用 `margo discard <draft-id>` 丢弃草稿。

4. **运行后台 PR 自动巡检（可选）。** 将仓库纳入监控范围并运行 `margo serve`：

   ```sh
   margo repos set owner/repo --watch include
   margo serve
   margo serve status
   ```

## 桌面监控看板（可选）

`margo-tray` 是可选的桌面托盘应用，仅通过本地 HTTP API（`internal/api`）连接 `margo serve`。它作为轻量的看板与监控入口，用于直观查看服务健康状态、运行中与排队中的审查、历史记录、用量统计及当前配置；使用和自动化运行 Margo 并不依赖桌面端。

Linux 桌面应用需要图形会话和 GTK 3；显示托盘图标还需 AppIndicator 库，例如 Debian/Ubuntu 上的 `libayatana-appindicator3-1`。

**Windows（PowerShell）**

```powershell
go build -ldflags=-H=windowsgui -o margo-tray.exe ./cmd/margo-tray
.\margo-tray.exe
```

**macOS 和 Linux（POSIX Shell）**

```sh
go build -o margo-tray ./cmd/margo-tray
./margo-tray
```

托盘应用会连接已在运行的 `margo serve` 或自动拉起服务；窗口未显示时，从托盘菜单选择**打开 Margo**。

## 下一步

- [面向 Agent 和脚本的 CLI](guide.zh-CN.md#cli-for-agents-and-scripts) — 审查本地改动、PR 队列审查、发布草稿以及读取 JSON。
- [无托盘 CLI Agent 技能](../skills/margo-cli/SKILL.md) — 供编码 Agent 安装、配置和操作后台服务。
- [使用指南](guide.zh-CN.md) — 供应商配置、审查与发布流程、自动巡检与问题排查。
- [高级参考](reference.zh-CN.md) · [文档索引](README.md)

[Apache License 2.0](../LICENSE)
