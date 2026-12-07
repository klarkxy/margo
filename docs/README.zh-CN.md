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

需要 `PATH` 中已安装 `git` 以及 Go（`go.mod` 锁定 `toolchain go1.27.4`）：

```sh
go install github.com/klarkxy/margo/cmd/margo@latest
```

构建可选原生桌面托盘：

```sh
# Windows GUI 可执行文件
go build -ldflags -H=windowsgui -o margo-tray.exe ./cmd/margo-tray

# 其他桌面平台
go build ./cmd/margo-tray
```

### 升级与回退

1. 退出托盘并停止后台服务（前台运行的 `margo serve` 可按 Ctrl+C 停止，否则停止后台的 `margo serve` 或 `margo-tray serve` 进程）。仅退出托盘不会停止独立运行的后台服务。备份前也应结束其他 Margo 命令。
2. 停止后备份 Margo 缓存下的整个 `state` 目录，包括 `margo.db` 和存在的 `margo.db-wal` / `margo.db-shm` 文件。缓存位于 `os.UserCacheDir()/margo`（Linux 通常为 `~/.cache/margo`）。
3. 将 CLI 和已安装的托盘一同更新至同一发布版本或提交。用新版 `margo serve` 重启服务，或启动新版托盘。运行 `margo serve status` 或打开托盘窗口，确认**正在运行的服务**的构建版本和数据库架构；服务在线不代表它已经更新。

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

- **优先级**：`model` 依次取 `--model` > `repos[]` > `people[]`（仅 `margo pr`）> 顶层；`effort` 依次取 `--effort` > `repos[]` > `people[]`（仅 `margo pr`）> `models[<id>]` > 顶层；`idle_timeout` 依次取 `models[<id>]` > 顶层 > 默认 `2m`；`timeout` 依次取 `--timeout` > 顶层（留空表示无上限）。
- **GitHub 认证**：未配置 `github.user` 时依次读取 `GH_TOKEN`、`GITHUB_TOKEN`、`gh auth token`；配置 `github.user` 后仅使用 `gh auth token --hostname github.com --user <user>`（不读取环境变量 token）。token 绝不写入提示词、草稿、日志或 `.git/config`。

重新加载配置失败时，`margo serve` 会继续使用最近一次有效的运行配置。修改 `github.user` 后需要重启守护进程才能生效。如果托盘提示配置已被修改，请重新加载后再保存。
- **可选自动化**：可配置 `watch.owners`、`watch.auto_post` 与 `labels` 用于后台轮询与自动打标。自动发布遵循轮询的监听规则：`repos[].watch: true` 可将仓库加入监听，而仓库配置中的 `watch: false` 不会将其排除在所属账号的仓库发现范围之外。只有监听任务可以自动发布；手动审查（包括 `--queue`）只生成草稿。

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
