# Margo 使用指南

[快速开始](README.zh-CN.md) · [高级参考](reference.zh-CN.md) · [English](guide.md) · [日本語](guide.ja.md)

- [连接模型](#connect-a-model)
- [审查并发布 PR](#review-and-publish-a-pr)
- [设置自动审查](#set-up-automatic-reviews)
- [面向 Agent 和脚本的 CLI](#cli-for-agents-and-scripts)
- [排查问题](#troubleshoot)

<a name="connect-a-model"></a>

## 连接模型

将 `margo` 和 `margo-tray` 放在同一目录，运行 `margo gui` 打开窗口。托盘会连接已运行的服务，或自行启动服务。关闭窗口会隐藏到托盘。退出菜单的首项会停止本次托盘自行启动的服务，或保留单独启动的服务。也可以明确选择另一种退出方式。`margo serve stop` 会保留队列和兼容的检查点，下次启动时未完成的模型调用可能重跑。

初次设置向导与 **设置** 共用 GitHub 和模型编辑器。在 **设置** 中可同时展开多行，搜索和快捷跳转都会打开对应行，摘要随输入实时更新。

七个常用项是 **监控范围**、**哪些 PR**、**默认模型**、**默认审查**、**何时开始**、**发布方式** 和 **自动审查额度**。下方还有 **GitHub 连接**、**通用**、**高级** 和 **关于**。

1. 展开 **默认模型**，点 **添加供应商**。填写供应商信息，使用环境变量时填入变量名，点 **完成**。
2. 如需把 API 密钥存入系统凭据库，等供应商生效后，在该行点 **密钥**，单独确认。通过 **更多 → 测试连接** 检查连接，再选择支持工具调用的默认模型。
3. 在 **通用** 选择界面语言，在 **默认审查** 选择审查输出语言。

普通输入框在按回车或移开焦点时自动应用，开关和选项选定即生效。供应商、模型池、规则等对话框在点 **完成** 或 **添加** 后才应用。凭据要在专用表单里确认。

想让助手帮忙时，在 **设置** 写下需求，点 **与助手商量**，核对内容后再 **发送**。助手会参考当前编辑内容，先显示更改预览。只有点 **应用更改** 才会按手动编辑时的流程校验并自动应用，也可以选 **忽略建议**。对话和工具结果可能连同尚未生效的设置一起发给所选模型，请勿在对话中填写凭据。

| 内置预设 | 基础 URL | 协议 |
| --- | --- | --- |
| `openai` | `https://api.openai.com/v1` | `openai-responses` |
| `anthropic` | `https://api.anthropic.com` | `anthropic` |
| `deepseek` | `https://api.deepseek.com/v1` | `openai-chat` |
| `gemini` | `https://generativelanguage.googleapis.com/v1beta/openai` | `openai-chat` |

OpenRouter 等其他供应商或网关可通过自定义基础 URL 和协议接入。远程端点必须使用 HTTPS；回环地址可以使用 HTTP。接入自定义网关时，请同时确认网关会把请求转发到哪里。

**数据发往哪里：**托盘通过本地 API 与服务通信。Margo 在本机读取 Git 数据；审查 PR 时还会以当前 GitHub 账号向 GitHub 读取数据，该账号须有权访问仓库。Margo 会向选中的模型端点发送审查提示词与推理所需的上下文，可能包括 diff、只读工具取得的源码片段、仓库说明、PR 或关联 Issue 的讨论。模型池与网关路由可能将上下文发往多个端点，请核对所有可能的接收方。草稿、运行记录和审查产物保存在本地。关闭自动发布只管控向 GitHub 写入，不影响模型请求。

**密钥如何使用：**模型 API 密钥存入系统凭据库，或通过环境变量提供；`config.json` 只记录引用，密钥用于向所选模型端点认证。GitHub 凭据独立管理，用于 GitHub 读取和经授权的写入。如果依赖环境变量，请确保运行中的本地服务能读到；图形启动器或已运行的服务可能与当前终端使用不同的环境变量。

<a name="review-and-publish-a-pr"></a>

## 审查并发布 PR

1. 在 **设置** 展开 **GitHub 连接**，登录或导入现有的 `gh` 登录。账号须能访问 PR，发布时还须有写入权限。Margo 专用登录不改变 `gh` 的默认账号。
2. 进入 **PR 审查 → 手动审查**，粘贴 GitHub PR 链接或 `owner/repo#123`，核对目标后开始。也可以分开输入仓库名和编号，仓库可以不在监控范围内。
3. 在 **跟进中** 选择正在审查的 PR。**实时进度** 先列出当前任务，再列出排队中和已完成的任务。点带箭头的任务行，查看审查重点、问题、相关文件和已上报的用量。若有 **查看流式输出**，点开后可切换 Worker、仅看步骤或复制记录。向上滚动会暂停跟随。后台通常只保留最近 90 秒内结束的 32 个 Worker。之后可查 **执行历史**、草稿中的审查方向和方向评估。`investigate` 线索只留在本地。低于行内评论门槛的可发布意见会列在摘要中。
4. 预览发布内容，排除不想发布的意见，核对目标 PR 和账号后确认发布。不打算发布到 GitHub 时，可以保留草稿，也可选择**更多 → 丢弃草稿**。如果发布中断、结果未明，请先核对原发布结果，再决定下一步。

<a name="set-up-automatic-reviews"></a>

## 设置自动审查

先选一个仓库，确认只生成本地草稿，再开启监控。

1. 在 **设置** 的 **哪些 PR** 中编辑有序规则和人员设置。全新配置的默认规则匹配当前连接账号创建的 PR。检查 **发布方式** 和适用的仓库、规则例外。开启监控前，可在 **仓库 → 规则试算** 中输入 PR 链接，或填写仓库和作者账号，点 **测试** 核对结果。
2. 展开 **监控范围**，设置自动发现的用户或组织。也可直接选择或输入 `owner/repo`，将单仓监控方式设为 **跟随自动发现**、**始终监控** 或 **已排除**。明确排除优先于自动发现。
3. 保持后台服务运行。在 **仓库** 查看实际监控状态、点 **立即扫描** 或调整单仓审查覆盖项。到 **PR 审查** 和 **执行历史** 查看结果。**用量 → 查看明细** 可定位重复审查、连续失败和未上报用量。

有已知 PR 时，还可以在 **设置** 的 **用 PR 试算** 中选择一条 PR，点 **试算**。从 PR 的 **更多 → 生效设置** 可以查看各项设置及来源。试算只预览本地已知信息，不会修改设置、启动审查或发布。样例不代表所有受影响的仓库。

超时后点 **试调时限**，选择调整范围，输入时长（如 `15m`），再点 **试算** 查看影响。

- 选择 **仓库默认值** 或 **匹配规则** 后，只有点 **应用更改** 才会按同一流程更新持久设置。规则指定的时限优先于仓库默认值。应用设置不会启动重试。
- 选择 **仅本次重试**，点 **核对重试参数**，确认目标后另点 **开始审查**。本次沿用已生效的设置，只临时覆盖时限，仍受后台任务上限约束。结果留在本地，不会自动发布。

| 如何发起 | 完成后会怎样 |
| --- | --- |
| `margo pr --queue` | 监控范围内的 PR 沿用自动发布设置。只要本地草稿时加 `--draft-only`。 |
| 托盘手动审查或前台 `margo pr` | 草稿留在本地，直到明确发布。 |
| 后台监控，且该 PR 关闭自动发布 | 服务可以审查并保存本地草稿。 |
| 后台监控，且该 PR 开启自动发布 | PR 仍符合规则且账号有权限时自动发布。上游故障（包括模型流空闲超时 `StreamIdle`）会使本次尝试失败，不生成草稿。若部分方向完成后用尽活动审查时间，可能保留不完整的本地草稿。 |

**发布方式** 中的自动发布开关只改全局默认值。匹配规则的 `auto_post` 优先于仓库设置（`repos[].auto_post`），仓库设置又优先于全局默认值（`watch.auto_post`）。即使关闭默认值，Margo 仍可能按仓库或规则的明确设置自动发布。要同时关闭默认值并清除所有允许自动发布的例外，请点 **立即全部停用**。任何可能扩大自动发布范围的更改，都需要先核实 GitHub 发布身份，再核对范围并确认。用 `margo config explain` 查看生效设置与来源。`/margo recheck` 触发的单条复核回复有单独的条件，详见[高级参考](reference.zh-CN.md#行内复核命令与需求讨论上下文)。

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
- **设置未生效。** 校验失败、服务离线或配置版本冲突时，窗口会保留输入。请修正错误，或在服务恢复后点 **重试**。若设置已在别处更改，先记下要保留的内容，再点 **放弃** 载入最新版本，重新应用所需更改。
- **PR 没有结果。** 在 **执行历史** 中查看该次审查，或运行 `margo jobs REQUEST_ID --json`。检查 GitHub 访问权限；若由后台触发，还要检查监控范围、规则、CI 门槛和预算。结果不完整时，先看覆盖范围与失败详情，再决定重试还是发布。
- **可能已经发布。** 先在草稿中核对原发布结果，避免重复发布。

模型池、路由、限额、检查点和文件系统后端详见[高级参考](reference.zh-CN.md)。
