# Margo

Margo has notes.

[English](../README.md)

Margo 是一个本地优先的 diff 代码审查 agent。它用只读仓库工具审查未提交改动、两个提交之间的区间或 GitHub pull request，再用第二轮 agent 验证候选发现，并输出终端文本、JSON、Markdown 或 review 草稿。

状态：早期开发。本地审查、GitHub PR 草稿和确认后发布已经实现；watch 模式和托盘尚未实现。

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

## GitHub pull request 审查

为处于 open 状态的 pull request 创建本地草稿：

```sh
margo pr owner/repo#123 --model klarkxy/deepseek-v4.1-flash
```

参数也可以是 pull request URL。Margo 先在 `os.UserConfigDir()/margo/config.json` 的 `repos` 中查找 `name` 等于 `owner/repo` 的条目（大小写不敏感）：

```json
{
  "repos": [
    { "name": "owner/repo", "path": "/path/to/local/clone" }
  ]
}
```

如果没有匹配条目，Margo 会检查当前目录的 git remotes；其中一个指向该 GitHub 仓库时，就把当前目录作为本地 clone。命令会把 `refs/pull/<number>/head` 拉取到 `refs/margo/pull/<number>/head`，在临时 worktree 中按 merge-base 区间审查，并把草稿保存到 `os.UserCacheDir()/margo/drafts/`。它不会直接发布 review。

列出草稿，或查看一个草稿的完整发布预览：

```sh
margo drafts
margo drafts <draft-id>
```

检查预览后发布草稿：

```sh
margo post <draft-id>
margo post <draft-id> --drop <finding-id>[,<finding-id>...]
margo post <draft-id> --yes
```

标准输入是终端时，`margo post` 会询问确认；不是终端时必须传 `--yes`。已经发布过的草稿、drop 后没有可发布发现的草稿、已关闭的 pull request，以及 head SHA 已经变化的草稿都会被拒绝。发布成功时会创建一个 `event` 固定为 `COMMENT` 的 GitHub review：可挂到改动行上的发现成为行内评论，其他发布的发现进入 review 正文。

只有 `bug` 和 `security` 发现会被发布。`investigate` 发现永不发布，只在本地预览中显示为 not posted。

丢弃草稿：

```sh
margo discard <draft-id>
```

## GitHub 认证

GitHub token 按以下顺序解析：`GH_TOKEN`、`GITHUB_TOKEN`、`gh auth token`。`margo pr` 用 token 读取 pull request 元数据，`margo post` 用它创建 review。token 只在 GitHub 客户端内部使用，不会写入提示词、草稿、日志或错误信息。

## 模型配置

Margo 会先探测 `127.0.0.1` 上的本地 magpie 网关（默认端口 `3425`，或 magpie settings 中只读读取的 `port`）。检测到后使用网关 key `magpie-margo`，并可通过 `margo models` 列出网关模型。

也可以在 `os.UserConfigDir()/margo/config.json` 中配置供应商；API key 只从 `api_key_env` 命名的环境变量读取，程序本身不保存明文密钥。

如果某个模型还没有 doctor 检测结果，Margo 会在开始审查前自动运行协议检测。

## 许可证

Margo 按 Star And Thank Author License (SATA) 2.1 发布。见 [LICENSE.txt](../LICENSE.txt)。
