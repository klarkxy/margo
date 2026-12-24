# Margo

<p align="center">
  <img src="assets/margo.png" alt="蜡笔画风格的 Margo，戴着缀花的棋盘格礼帽" width="300">
</p>

[English](../README.md) · [日本語](README.ja.md)

Margo 是一个本地优先的代码审查 agent，支持 Git diff 和 GitHub PR。用桌面应用发起审查、查看有证据支撑的意见以及审查覆盖范围，再决定要发布什么。[CLI](guide.zh-CN.md#cli-for-agents-and-scripts) 同样受到完整支持，适合 agent、脚本和本地改动审查。

## 启动桌面应用

从源码构建需要 `PATH` 中的 Git 和与 [go.mod](../go.mod) 匹配的 Go 工具链。Linux 桌面应用需要图形会话和 GTK 3；显示托盘图标还需 AppIndicator 库，例如 Debian/Ubuntu 上的 `libayatana-appindicator3-1`。

**Windows（PowerShell）**

```powershell
git clone https://github.com/klarkxy/margo.git
cd margo
go build -ldflags=-H=windowsgui -o margo-tray.exe ./cmd/margo-tray
.\margo-tray.exe
```

**macOS 和 Linux（POSIX Shell）**

```sh
git clone https://github.com/klarkxy/margo.git
cd margo
go build -o margo-tray ./cmd/margo-tray
./margo-tray
```

已克隆仓库的话，在仓库目录执行最后两条命令即可。托盘应用会启动或连接本地服务；窗口未显示时，从托盘菜单选择**打开 Margo**。

## 审查第一个 PR

1. **连接模型。** 在**模型**中添加供应商和 API 密钥，再选一个支持工具调用的默认模型。Margo 会把含代码片段的审查上下文发送到所配置的端点，请选用允许处理这个仓库的端点。详见[供应商配置与数据流向](guide.zh-CN.md#connect-a-model)。
2. **连接 GitHub。** 在**设置 → 发布**中登录或导入已有的 `gh` 登录。先使用手动审查，保持自动发布关闭。
3. **审查一个 PR。** 在**审查**中选择**审查 PR**，输入 GitHub PR 链接或 `owner/repo#123`。到**运行**查看进度，完成后回到**审查**打开本地草稿。
4. **决定发布什么。** 查看审查意见、核验摘要和方向评估。预览将提交到 GitHub 的审查，按需排除意见，确认发布；也可以把草稿留在本地。

## 下一步

- [使用指南](guide.zh-CN.md) — 配置供应商、审查与发布、启用自动化或排查问题。
- [面向 Agent 和脚本的 CLI](guide.zh-CN.md#cli-for-agents-and-scripts) — 构建 CLI、审查本地改动、将 PR 加入队列，以及读取 JSON。
- [高级参考](reference.zh-CN.md) · [文档索引](README.md)

- [无托盘 CLI Agent 技能](../skills/margo-cli/SKILL.md) — 供编码 Agent 安装、配置和操作后台服务。

[Apache License 2.0](../LICENSE)
