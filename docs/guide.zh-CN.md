# Margo 使用指南

[快速开始](README.zh-CN.md) · [高级参考](reference.zh-CN.md) · [English](guide.md) · [日本語](guide.ja.md)

- [连接模型](#connect-a-model)
- [审查并发布 PR](#review-and-publish-a-pr)
- [设置自动审查](#set-up-automatic-reviews)
- [面向 Agent 和脚本的 CLI](#cli-for-agents-and-scripts)
- [排查问题](#troubleshoot)

<a name="connect-a-model"></a>

## 连接模型

在**模型**中打开供应商页，添加供应商，填写 API 密钥或保存密钥的环境变量名称。运行连接检查，再选择支持工具调用的默认模型。开始审查前先应用待保存的设置。界面和审查输出语言可在**设置**中切换（`zh`、`en` 或 `ja`）。

| 内置预设 | 基础 URL | 协议 |
| --- | --- | --- |
| `openai` | `https://api.openai.com/v1` | `openai-responses` |
| `anthropic` | `https://api.anthropic.com` | `anthropic` |
| `deepseek` | `https://api.deepseek.com/v1` | `openai-chat` |
| `gemini` | `https://generativelanguage.googleapis.com/v1beta/openai` | `openai-chat` |
| `magpie` | `http://127.0.0.1:3425/v1` | 自动 |

OpenRouter 等其他供应商或网关可通过自定义基础 URL 和协议接入。远程端点必须使用 HTTPS；回环地址可以使用 HTTP。Magpie 预设指向本地网关；若未配置显式密钥或密钥环境变量，连接操作会授权 Margo 使用检测到的本地实例。请同时确认网关会把请求转发到哪里。

**数据发往哪里：**托盘通过本地 API 与服务通信。Margo 在本机读取 Git 数据；审查 PR 时还会以当前 GitHub 账号向 GitHub 读取数据，该账号须有权访问仓库。Margo 会向选中的模型端点发送审查提示词与推理所需的上下文，可能包括 diff、只读工具取得的源码片段、仓库说明、PR 或关联 Issue 的讨论。模型池与网关路由可能将上下文发往多个端点，请核对所有可能的接收方。草稿、运行记录和审查产物保存在本地。关闭自动发布只管控向 GitHub 写入，不影响模型请求。

**密钥如何使用：**模型 API 密钥存入系统凭据库，或通过环境变量提供；`config.json` 只记录引用，密钥用于向所选模型端点认证。GitHub 凭据独立管理，用于 GitHub 读取和经授权的写入。如果依赖环境变量，请确保运行中的本地服务能读到；图形启动器或已运行的服务可能与当前终端使用不同的环境变量。

<a name="review-and-publish-a-pr"></a>

## 审查并发布 PR

1. 在**设置 → 发布**中登录 GitHub 或导入已有的 `gh` 登录。账号需有权访问 PR；如要发布，还须具备发布权限。使用 Margo 专用登录不会改变 `gh` 的默认账号。
2. 在**审查**中选择**审查 PR**，粘贴 GitHub PR 链接或 `owner/repo#123`。该仓库可以不在监控范围内。到**运行**中查看这次审查、失败原因或未覆盖的范围。
3. 回到**审查**打开本地草稿，查看审查摘要、意见、覆盖范围和方向评估。`investigate` 是未核实的线索，仅留在本地。行内评论的严重度门槛决定哪些可发布意见会成为行内评论；低于门槛的意见列入摘要。
4. 预览发布内容，排除不想发布的意见，核对目标 PR 和账号后确认发布。不打算发布到 GitHub 时，可以保留或丢弃草稿。如果发布中断、结果未明，请先核对原发布结果，再决定下一步。

<a name="set-up-automatic-reviews"></a>

## 设置自动审查

先从一个仓库和本地草稿开始。在**仓库**里将该仓库纳入监控范围，并核对哪些 PR 符合审查规则。全新配置下，默认规则匹配当前连接账号创建的 PR。选一个符合规则的 PR 来测试，并在把仓库纳入监控前核对生效的自动发布策略。保持后台服务运行，它会发现并审查符合条件的 PR。到**审查**和**运行**查看首批结果，到**用量**查看模型消耗。

| 如何发起 | 完成后会怎样 |
| --- | --- |
| `margo pr --queue` | 监控范围内的 PR 沿用自动发布设置。只要本地草稿时加 `--draft-only`。 |
| 托盘手动审查或前台 `margo pr` | 草稿留在本地，直到明确发布。 |
| 后台监控，且该 PR 关闭自动发布 | 服务可以审查并保存本地草稿。 |
| 后台监控，且该 PR 开启自动发布 | PR 仍符合规则且账号有权限时自动发布。上游故障（包括模型流空闲超时 `StreamIdle`）会使本次尝试失败，不生成草稿。若部分方向完成后用尽活动审查时间，可能保留不完整的本地草稿。 |

确认监控范围和发布身份后，再开启自动发布。适用时，匹配规则的 `auto_post` 优先于仓库设置（`repos[].auto_post`），仓库设置又优先于全局默认值（`watch.auto_post`）。如果只想生成本地草稿，请检查这三层配置。用 `margo config explain` 查看生效设置与来源。`/margo recheck` 触发的单条复核回复有单独的条件，详见[高级参考](reference.zh-CN.md#行内复核命令与需求讨论上下文)。

<a name="cli-for-agents-and-scripts"></a>

## 面向 Agent 和脚本的 CLI

用与托盘相同版本的源码构建 CLI。Windows（PowerShell）：运行 `go build -o margo.exe ./cmd/margo`，用 `./margo.exe` 执行，或将其所在目录加入 `PATH`。macOS/Linux：运行 `go build -o margo ./cmd/margo`，用 `./margo` 执行，或将其所在目录加入 `PATH`。以下示例假设可以直接调用 `margo`。

用 `margo --help` 查看命令列表，`margo help <command> [<subcommand>]` 查看具体操作（如 `margo help drafts preview`），也可用 `margo <command> --help`（如 `margo pr --help`）。命令支持时传入 `--json`。从 stdout 解析 JSON，检查退出码，并保留 stderr 以便排错。各命令有各自的 JSON 结构，有些错误只输出 stderr 诊断。用 JSON 字段替代面向人的表格、进度或下一步命令提示。

`MARGO_UI_LANG` 只控制 CLI 帮助语言，可设为 `en`（默认）、`zh` 或 `ja`，与桌面界面及审查报告的语言设置独立。命令、选项和 JSON 字段名保持原样。

**PowerShell**

```powershell
$env:MARGO_UI_LANG = 'zh'
margo help drafts preview
```

**POSIX**

```sh
MARGO_UI_LANG=ja margo help drafts preview
```

### 配置并检查模型

用 `--key-env` 引用由终端或密钥管理器提供的变量；也可以通过管道传给 `--key-stdin`，将密钥存入系统凭据库。二选一，供应商只添加一次。请把示例模型替换为你的账号可用的 ID。

```sh
margo providers add --preset deepseek --key-env DEEPSEEK_API_KEY --model deepseek-chat
margo providers list --json
margo config validate --json
margo doctor --quick
```

如果改用系统凭据库，使用以下管道命令：

```powershell
$env:DEEPSEEK_API_KEY | margo providers add --preset deepseek --key-stdin --model deepseek-chat
```

```sh
printf '%s\n' "$DEEPSEEK_API_KEY" | margo providers add --preset deepseek --key-stdin --model deepseek-chat
```

自定义端点可用 `margo providers add gateway --url https://gateway.example.com/v1 --protocol openai-chat --key-env GATEWAY_KEY`，再用 `margo models --set gateway/MODEL_ID` 选模型。省略 `--protocol` 时自动选择协议。连接 GitHub 可用 `margo github login --web`，也可用 `margo github import`（需要 `gh`），然后以 `margo github status --json` 核对。无人值守运行且未选择专用账号时，Margo 依次检查 `GH_TOKEN`、`GITHUB_TOKEN` 和 `gh auth token`。

### 审查本地改动或 GitHub PR

在要审查的仓库中运行本地 diff 审查，把 `main` 换成实际的基线分支。第一条命令将工作区（已暂存、未暂存和未跟踪文件）与 `HEAD` 比较；后两条以指定分支和 `HEAD` 的共同祖先为基线。最后一条只比较提交。本地 diff 审查直接输出结果，不创建 GitHub 审查草稿。

```sh
margo review --json
margo review --base main --json
margo review --base main --head HEAD --json
```

手动审查 PR 时，`margo pr 'owner/repo#123' --json` 会等待这次审查结束。如需先入队，请使用下列命令。把返回的 `request_id` 填入 `REQUEST_ID`，将完成记录中的 `draft_id` 填入 `DRAFT_ID`。成功也可能没有草稿，例如增量审查没有新改动时。`jobs wait` 返回退出码 `4` 表示等待超时，任务可能还在运行；请查看或继续等待同一个 ID，无需重新入队。

```sh
margo pr 'owner/repo#123' --queue --draft-only --json
margo jobs wait REQUEST_ID --timeout 20m --json
margo drafts preview DRAFT_ID --json
```

预览 JSON 包含目标（`owner`、`repo`、`number`、`head_sha`）、审查正文 `body` 与行内评论 `comments`。预览是只读操作。用 `margo post DRAFT_ID` 预览并交互确认。得到明确授权后才使用 `margo post DRAFT_ID --yes --json` 非交互发布；预览和发布请使用相同的 `--drop` 排除项。`margo discard DRAFT_ID` 丢弃本地草稿。如果发布中断，且草稿带有待核对的发布意图，用 `margo post DRAFT_ID --reconcile --json` 核对原结果，无需另发审查。

配置或排查自动审查时，可用 `margo repos set owner/repo --watch include --auto-post false` 将仓库纳入监控并在仓库层关闭自动发布，再检查有无匹配的规则覆盖。用 `margo config explain --repo owner/repo --author octocat --role MEMBER --json` 查看生效配置，作者及角色请换成该 PR 的实际值。用 `margo serve status` 检查服务状态。

<a name="troubleshoot"></a>

## 排查问题

- **托盘窗口隐藏或显示离线。** 从托盘菜单打开 Margo。若服务无法启动，用 `margo serve status` 核对运行版本并定位日志。托盘和 CLI 应从同一版本构建。升级前先停止托盘与服务、备份状态，再替换程序。
- **供应商检查失败。** 核对基础 URL、协议及模型 ID。确认服务能读取密钥、模型支持工具调用。用 `margo doctor --quick` 检查连通性，或用 `margo doctor` 做完整检查。`margo config path` 显示配置位置，`margo config validate` 检查配置。
- **PR 没有结果。** 在**运行**中查看该次审查，或运行 `margo jobs REQUEST_ID --json`。检查 GitHub 访问权限；若由后台触发，还要检查监控范围、规则、CI 门槛和预算。结果不完整时，先看覆盖范围与失败详情，再决定重试还是发布。
- **可能已经发布。** 先在草稿中核对原发布结果，避免重复发布。

模型池、路由、限额、检查点和文件系统后端详见[高级参考](reference.zh-CN.md)。
