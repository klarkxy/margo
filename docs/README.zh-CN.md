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

   请确认输出中对应协议显示 `system=true tools=true`（探测失败时 `margo doctor --quick` 仍可能返回退出码 `0`；若已配置 watch 且 GitHub 访问检查失败则可能返回 `1`）。如需将密钥存入系统凭据库，可通过管道传入 `--key-stdin` 作为 `--key-env` 的替代方案（例如 `printf '%s\n' "$DEEPSEEK_API_KEY" | margo providers add --preset deepseek --key-stdin --model deepseek-chat`）；无系统凭据库的 headless 环境请使用 `--key-env`，覆盖已有供应商配置需加 `--replace`，接入 OpenRouter 或自定义网关时传入 `--url`。

2. **审查本地改动。** 在任意 Git 仓库目录下运行（结果仅输出在本地，无需 GitHub 登录）：

   ```sh
   margo review --json                 # 工作区相对 HEAD 的改动
   margo review --base main --json     # 工作区相对 merge-base(main, HEAD) 的改动
   ```

3. **审查 GitHub PR 并发布草稿。** 通过 `margo github login --web` 或 `margo github import` 连接 GitHub（两者均需 `gh` 和可用的系统凭据库）；无凭据库环境建议使用 `GH_TOKEN`/`GITHUB_TOKEN`（保持 `github.user` 未设置）或先执行 `gh auth login`。`margo pr` 会按需自动拉起本地服务，并始终先保存为本地草稿：

   ```sh
   margo github status --json          # 确认 identity_error 为空且 verified_login 正确
   margo pr owner/repo#123 --json
   margo drafts preview <draft-id> --json
   margo post <draft-id>               # 交互式确认；脚本与 agent 获授权后使用 --yes --json
   ```

   注意 `margo github status --json` 在 `identity_error` 非空时仍会退出 `0`（守护进程不可达时会回退读取离线本地凭据）。发布前请先查看审查意见、覆盖范围和方向评估；暂不发布可直接保留本地草稿，不再需要时可用 `margo discard <draft-id>` 丢弃。

4. **运行后台 PR 自动巡检（可选）。** 将仓库纳入监控范围：

   ```sh
   margo repos set owner/repo --watch include
   ```

   如果本地服务已在运行（例如第 3 步 `margo pr` 自动拉起），服务会自动重载配置，直接执行 `margo serve status` 检查即可；若尚未运行，请在独立终端或服务管理器中启动前台进程 `margo serve`，再到另一终端查看状态：

   ```sh
   margo serve                         # 前台常驻进程
   # 在另一终端执行：
   margo serve status
   ```

## 桌面审查窗口（可选）

本地 API 4 要求同时升级 `margo serve` 后台服务和 `margo-tray` 托盘，两者须使用同一版本。在 **PR 审查** 中处理待办，预览即将发布到 GitHub 的内容。在 **仓库** 中查看实际监控状态、发起扫描、调整单仓审查覆盖项，在 **用量** 中查看趋势。CLI 与自动化可以独立使用。

从侧栏 **设置** 进入 **全局设置**。在 **模型与服务商** 管理服务商和模型池，在**全局设置 → 模型与服务商 → 单模型设置**调整某个模型的限制。进入 **仓库 → 添加监控**，输入用户或组织名以自动发现仓库，或只添加一个仓库。选择对应对象即可修改其专属设置。默认不自动发现 Fork。

在 **审查规则** 中调整规则顺序，在**审查规则 → PR 作者**配置作者默认值，在**审查规则 → 规则试算**检查具体 PR。模型和推理强度依次优先采用单次指定、匹配规则、仓库、所属用户或组织、PR 作者、全局默认值。助手只从侧栏 **助手** 打开，建议在点击 **应用更改** 后生效。

**发布方式** 中的开关只改全局默认值，用户或组织、仓库和规则的明确设置仍然生效。要关闭默认自动发布并清除所有允许自动发布的例外，请选择 **立即全部停用**。扩大自动发布范围需要核实 GitHub 身份并确认。

Linux 桌面应用需要图形会话和 GTK 3；显示托盘图标还需 AppIndicator 库，例如 Debian/Ubuntu 上的 `libayatana-appindicator3-1`。请在 Margo 源码仓库根目录执行以下构建命令（若此前通过 `go install` 安装 CLI，请先执行 `git clone https://github.com/klarkxy/margo.git && cd margo`）：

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

将两个程序放在同一目录，用 `margo gui` 打开窗口。在 **跟进中** 选择正在审查的 PR，展开 **实时进度** 中的任务行，查看审查重点、相关文件、已上报用量和可用的 Worker 流式输出。关闭窗口会隐藏到托盘，退出托盘时可选择停止或保留后台服务。也可以在终端运行 `margo serve stop` 停止服务。

## 下一步

- [面向 Agent 和脚本的 CLI](guide.zh-CN.md#cli-for-agents-and-scripts) — 审查本地改动、PR 队列审查、发布草稿以及读取 JSON。
- [无托盘 CLI Agent 技能](../skills/margo-cli/SKILL.md) — 供编码 Agent 安装、配置和操作后台服务。
- [使用指南](guide.zh-CN.md) — 供应商配置、审查与发布流程、自动巡检与问题排查。
- [高级参考](reference.zh-CN.md) · [文档索引](README.md)

[Apache License 2.0](../LICENSE)
