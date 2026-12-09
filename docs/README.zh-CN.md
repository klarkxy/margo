# Margo

<p align="center">
  <img src="assets/margo.png" alt="蜡笔画风格的 Margo：戴着缀花棋盘格礼帽的紫瞳少女，戴手套的双手托着下巴微笑" width="360">
</p>

<p align="center"><em>Margo has notes.</em></p>

[English](../README.md)

Margo 是一个本地优先的 git diff 与 GitHub PR 代码审查 agent。它通过只读工具检查仓库改动，输出终端文本、JSON、Markdown 或本地 GitHub review 草稿。未验证的假设仅作为 `investigate` 保留在本地，不会发布到 GitHub。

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

在本地源码目录执行 `go build ./cmd/margo` 与 `go build ./cmd/margo-tray`（Windows 加 `-ldflags -H=windowsgui`）可构建相同程序。Linux 下运行 `margo-tray` 需要 GTK 3 与图形会话，显示托盘图标还需 `libayatana-appindicator3-1`。图形启动器不会继承终端环境变量，请将模型密钥设为用户环境变量，或从已配置变量的终端启动 `margo-tray`。

## 配置

运行 `margo config path` 查看 `config.json` 路径，填入供应商与默认模型（格式为 `<供应商>/<模型 id>`；若首个供应商的模型 ID 本身含斜杠，前缀写 `//<模型 id>`）：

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

Margo 不会把 API 密钥落盘，非回环地址供应商必须使用 `https://`。在环境变量中导出密钥后，检查模型连通性与有效配置：

```sh
export DEEPSEEK_API_KEY=...
margo doctor
margo config validate
margo config explain
```

只有 `margo pr`、`margo post`、`margo serve` 与 `margo-tray` 需要 GitHub 凭据。未设置 `github.user` 时按 `GH_TOKEN`、`GITHUB_TOKEN`、`gh auth token` 顺序读取；设置 `github.user` 后仅使用 `gh auth token --hostname github.com --user <user>`，修改后需重启服务生效。

## 使用

```sh
# 本地 diff 审查
margo
margo review --base main

# GitHub PR 草稿流程
margo pr owner/repo#123
margo drafts
margo drafts preview <draft-id>
margo post <draft-id>
margo discard <draft-id>

# 后台服务与审查记录
margo serve
margo serve status
margo jobs
```

完整子命令与参数见 `margo --help`，当前生效默认值与覆盖来源见 `margo config explain`。

关键行为约定：

- 手动审查只生成本地草稿；只有开启 `watch.auto_post` 后的自动轮询审查才会自动发布。
- 发布中断后若草稿标记为待核对，运行 `margo post <draft-id> --reconcile` 核对原审查结果，不会重复提交。
- 升级前先停止 `margo serve` 与 `margo-tray` 并备份状态目录，重启后用 `margo serve status` 核对运行版本。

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
