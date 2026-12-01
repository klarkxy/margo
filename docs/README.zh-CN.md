# Margo

Margo has notes.

[English](../README.md)

Margo 是一个本地优先的 diff 代码审查 agent。它用只读仓库工具审查未提交改动或两个提交之间的区间，再用第二轮 agent 验证候选发现，并在本地输出终端文本、JSON 或 Markdown。

状态：早期开发。第一阶段只支持本地审查；不会创建或发布 GitHub review。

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
margo review -v --model klarkxy/deepseek-v4.1-flash --effort low --verify independent
```

`--verify` 可填 `independent`（默认）或 `fork`。不写子命令时，`margo` 等同于 `margo review`。

列出本地模型供应商可见且支持工具调用的模型：

```sh
margo models
```

检测某个模型适用哪种流式协议：

```sh
margo doctor [model]
```

## 模型配置

Margo 会先探测 `127.0.0.1` 上的本地 magpie 网关（默认端口 `3425`，或 magpie settings 中只读读取的 `port`）。检测到后使用网关 key `magpie-margo`，并可通过 `margo models` 列出网关模型。

也可以在 `os.UserConfigDir()/margo/config.json` 中配置供应商；API key 只从 `api_key_env` 命名的环境变量读取，程序本身不保存明文密钥。

如果某个模型还没有 doctor 检测结果，Margo 会在开始审查前自动运行协议检测。

## 许可证

Margo 按 Star And Thank Author License (SATA) 2.1 发布。见 [LICENSE.txt](../LICENSE.txt)。
