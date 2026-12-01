# Margo 设计稿

> Margo has notes.

状态：草案，待确认后开工。仓库公开，许可证为 SATA 2.1（见 14）。

Margo 是项目的角色，名字即取自她。角色只用于品牌与界面：README、托盘、通知采用她的口吻（如"Margo 对 #19 有 3 条意见"）。发布到 GitHub 的评论保持中性、专业的写法，提示词中也不加入人设。

## 1. 目标与非目标

目标：

- 本地审查代码改动：默认审当前未提交改动，也可审两个提交之间的区间（`base...head`）。
- 轮询 GitHub 上关注的 PR，发现新提交后生成审查草稿，人工确认后再以一次 review 发布，附行内评论。
- 单个 Go 程序，CLI 与托盘共用同一个核心。
- 支持三种常见模型协议（OpenAI Chat Completions、OpenAI Responses、Anthropic Messages），由用户配置；检测到本机 magpie 网关时自动接入并获取模型列表。

非目标（本设计不做）：

- 整仓审计（无 diff 的 full 模式）。它的切分、定位和提示词与 diff 审查完全不同，以后作为独立功能另行设计。
- GitHub webhook、对外服务的网关模式。服务端审查直接在 GitHub Actions 里运行同一个 CLI。
- 让 agent 修改代码、执行 bash 或运行测试。
- 批准（APPROVE）或请求修改（REQUEST_CHANGES）。发布的 review 一律是 `COMMENT`。

## 2. 总体结构

```
来源 (source)                     核心 (review)                               输出 (sink)
未提交改动 / 区间 / PR   -->   ReviewInput  -->  分组 -> 审查 -> 验证 -> 定位 -> 去重  -->  终端 / JSON / Markdown / GitHub 草稿
```

触发方式只有两种：CLI 直接调用；`watch`（托盘后台或无界面）轮询到新提交后调用。两者调用的是同一个 `review.Run`。

目录：

```
cmd/margo/          CLI 入口，标准库 flag 实现子命令
cmd/margo-eval/     评测入口
internal/source/    从 git 构造 ReviewInput（worktree / range / pr）
internal/diff/      解析 unified diff，得到文件、hunk 与可评论行集合
internal/plan/      把改动切成审查组
internal/llm/       magpie 发现与 Chat Completions 客户端
internal/agent/     极简 agent 循环
internal/tools/     只读工具
internal/review/    流水线编排
internal/finding/   Finding 类型、指纹、合并
internal/sink/      终端、JSON、Markdown 输出
internal/gh/        GitHub API：PR 列表、拉取 refs、发布 review
internal/store/     配置、草稿与轮询状态
internal/tray/      MyGo 托盘（第三阶段）
prompts/            提示词，go:embed 打包
eval/cases/         评测用例
```

依赖：第一、二阶段只用标准库，git 和 GitHub 操作分别调用本机 `git` 与 HTTP API；第三阶段加入 `github.com/egoist/mygo`。

## 3. 核心数据

```go
type Mode int // ModeWorktree | ModeRange | ModePR

type ReviewInput struct {
	Mode    Mode
	RepoDir string   // agent 读取的目录；内容必须等于 head 一侧
	MainDir string   // 用户的主工作区，用于读取被忽略的依赖目录（见 6.3）
	Base    string   // base 一侧的提交 SHA（区间模式为 merge-base）
	Head    string   // head 提交 SHA；ModeWorktree 下为空，表示工作区
	Diff    *diff.Set
	PR      *PRRef   // 仅 ModePR：owner、repo、number、title、body、作者
	Prior   []finding.Finding // 增量复审时上一轮仍未关闭的发现
}

type Kind string     // "bug" | "security" | "investigate"
type Severity string // "high" | "low"；investigate 固定为 "low"

type Finding struct {
	ID        string   // 指纹，见 7.5
	Kind      Kind
	Severity  Severity
	Path      string
	StartLine int      // head 一侧行号，1 起
	EndLine   int
	Title     string   // 用户可感知的后果，不写代码层面的描述
	Scenario  string   // 一到两句：什么操作导致什么结果
	Evidence  []Ref    // 证据位置：path + 行范围 + 一句说明
	Example   string   // 具体复现输入
	Fix       string   // 修复方向
	Status    string   // "open" | "resolved" | "dismissed"
	Inline    bool     // 行号落在可评论行内，可作为行内评论
}
```

不使用 0 到 100 的置信度打分，改用独立的验证一轮给出“成立 / 不成立”。参考：Claude Code 的 code-review 插件 README 写的是打分，但命令实际执行的是二元验证（见其仓库 PR #82794 的讨论）。

## 4. 来源（source）

公共 diff 参数：`git diff --no-color --no-ext-diff --find-renames -U3`。

### 4.1 未提交改动（默认）

- Base 为 `HEAD`；仓库还没有任何提交时，用空树 `4b825dc642cb6eb9a060e54bf8d69288fbee4904`。
- 已跟踪文件：`git diff HEAD`，同时覆盖 staged 与 unstaged。
- 未跟踪文件：`git ls-files --others --exclude-standard`，每个文件按“整文件新增”合成 diff。
- RepoDir 为当前工作区本身，agent 读到的就是磁盘上的现状。

### 4.2 区间（pre-merge）

- `--base A --head B`，`--head` 默认为 `HEAD`。两者先解析成 SHA。
- Base 取 `git merge-base A B`，diff 为 `git diff <merge-base> B`，与 GitHub PR 页面一致。
- 区间模式只审已提交内容。为避免工作区的未提交改动混入，总是为 head 创建临时 worktree：`git worktree add --detach <cache>/worktrees/<sha> B`。审查结束后移除；若进程异常退出，下次启动时用 `git worktree prune` 和缓存目录清理残留。

### 4.3 PR

- 只处理配置里有本地 clone 的仓库（见 10）；如果当前目录本身的某个 remote 指向该 GitHub 仓库，也可以直接在当前目录运行。
- 通过 API 取 PR 的 base SHA 与 head SHA；用 `git fetch --no-tags <remote> +refs/pull/<n>/head:refs/margo/pull/<n>/head` 拉取 head。拉取后该 ref 必须仍等于 API 返回的 head SHA，否则报错要求重新运行。
- 如果 base SHA 不在本地，再按 SHA 单独 fetch。之后与区间模式完全相同：base 一侧是 merge-base，同时带上 PR 标题、正文和作者。

### 4.4 排除与上限

- 排除二进制文件、`.gitattributes` 中标记为 `linguist-generated` 的文件（通过 `git check-attr`），以及常见 lockfile。被排除的文件只出现在文件列表里，不进入审查。
- 单文件新增行数和整次审查的总行数设上限，超出时在输出中明确列出“未审查的文件”，不静默截断。

## 5. diff 解析与分组

### 5.1 可评论行

解析每个文件的 hunk，记录 head 一侧落在 hunk 内的行（新增行加上下文行），作为可评论行集合。GitHub 只允许把行内评论挂在这些行上，定位步骤（7.4）以它为准。

### 5.2 分组（第一版，规则式）

- 基本单位是文件。源文件和与之对应的测试文件（如 `foo.ts` 与 `foo.spec.ts`、`x.go` 与 `x_test.go`）放在同一组。
- 同一目录下的小改动合并，直到达到每组的 diff 预算（按字符数估算 token）。
- 超过预算的单个文件按 hunk 切开。
- 每组拿到的上下文：本组的完整 diff、整次审查的文件清单（只给路径和增删行数）、PR 标题与正文（如有），以及适用的规则文件。

以后再考虑用模型做语义分组；第一版先用评测数据证明规则分组够不够。

## 6. agent 循环与工具

### 6.1 模型接口

三种协议，各写一个适配器，手写 `net/http` 与 `encoding/json`，不引入 SDK：

| 协议 | 端点 | 推理强度字段 | 缓存方式 |
|---|---|---|---|
| `openai-chat` | `/v1/chat/completions` | `reasoning_effort` | 服务端自动前缀缓存 |
| `openai-responses` | `/v1/responses` | `reasoning.effort` | 自动前缀缓存，另可传 `prompt_cache_key` |
| `anthropic` | `/v1/messages` | `thinking` / `output_config.effort` | 显式 `cache_control` 断点，最多 4 个 |

Gemini 协议暂不实现：Google 目前的政策不允许外部接入。适配器接口保持与协议无关，以后需要时可以补上。

缓存相关字段的确切名称与门槛（最小可缓存长度、TTL 等）在实现时按各家当前文档逐项核对。各协议对输入 token 的口径不同：Anthropic 的 `input_tokens` 不含缓存读写部分，OpenAI 的 `prompt_tokens` 和 `input_tokens` 则包含。内部 `Usage` 统一记为“未缓存输入、缓存读取、缓存写入”三项，避免命中率算错。

内部对话格式与协议无关：消息由文本、工具调用、工具结果和推理块组成。推理块原样保存不透明的签名或加密内容（如 Anthropic 的 thinking 签名、Responses 的加密 reasoning 项），在后续轮次原样回传；否则既影响工具调用的正确性，也会破坏缓存。

供应商配置：

```json
{
  "providers": [
    { "name": "deepseek", "protocol": "openai-chat", "base_url": "https://api.deepseek.com/v1", "api_key_env": "DEEPSEEK_API_KEY" }
  ]
}
```

密钥只从环境变量读取（`api_key_env`），配置文件里不存明文；第三阶段托盘改用系统密钥存储。

magpie 自动接入：

- 没有显式配置供应商时，检测本机 magpie。只读 `~/.config/magpie/settings.json`（Windows 为用户目录下同一路径；设置了 `XDG_CONFIG_HOME` 时用 `$XDG_CONFIG_HOME/magpie`）中的 `port`，缺省为 3425；请求 `GET /api/hello`，确认返回的 `name` 是 `magpie`。绝不写这个文件。
- 检测到后，自动添加名为 `magpie` 的供应商，Key 用 `magpie-margo`，调用量记在 `margo` 名下；`User-Agent: Margo/<版本>`。
- magpie 支持这三种协议，并能互相转换，但不同供应商在转换链路上的表现不一样（见下方实测）。Margo 按模型选择协议：先粗略猜测（id 含 `claude` 或 `minimax` 用 `anthropic`，含 `gpt` 或以 `o` 加数字开头用 `openai-responses`，其余用 `openai-chat`），再以 `margo doctor` 的检测结果为准；用户也可以按模型手动指定。

`margo doctor [模型]`：对每个协议发送少量廉价请求，检查三件事，结果缓存在状态目录，模型或供应商变化时重新检测：

1. system 是否送达：在 system 中放一个随机串，要求模型原样复述。
2. 流式工具调用是否完整：要求调用一个回显工具，校验参数能拼接成合法 JSON。
3. 缓存是否生效：用同一段超过最小缓存长度的前缀连发两次，看第二次是否报告缓存读取。

选择顺序：三项全部通过的协议中，优先原生协议，其次 `openai-chat`。

2026-12-01 在本机 magpie 上实测（前缀约 4800 token，同一请求连发两次，均为流式）：

| 模型 | 协议 | 结果 |
|---|---|---|
| `klarkxy/deepseek-v4.1-flash` | `openai-chat` | 正常。第二次 `prompt_tokens_details.cached_tokens = 4736`；usage 在最后一个流式事件中，需要 `stream_options.include_usage` |
| `klarkxy/deepseek-v4.1-flash` | `openai-responses` | 正常。第二次 `input_tokens_details.cached_tokens = 4736`；usage 在 `response.completed` 事件中 |
| `klarkxy/deepseek-v4.1-flash` | `anthropic` | `system` 被整段丢弃（`input_tokens = 11`）；同样内容放进 user 消息则能送达 |
| `klarkxy/minimax-m3.1-flash` | `anthropic` | `system` 同样被丢弃（`input_tokens = 213`）；流式工具调用正常 |
| `minimax-code/MiniMax-M3.1-Flash` | `anthropic` | 正常。system 中的随机串被原样复述；第二次 `input_tokens = 16`、`cache_read_input_tokens = 4608`；流式工具调用参数是合法 JSON |

结论：`anthropic` 协议在原生的 `minimax-code` 供应商上完全正常；system 丢失的问题只出现在 `klarkxy` 供应商的模型上，与模型无关。`margo doctor` 会把 `klarkxy/*` 判到 `openai-chat`，把 `minimax-code/*` 判到 `anthropic`。

模型：

- 配置项 `model` 不写死，格式为 `<供应商>/<模型 id>`。首次运行时列出可用模型供选择，选定后写入配置。magpie 的模型来自 `GET /v1/models`，只列出 `tool_call` 为真的项，`context_window` 也取自这里。
- 一次审查中的所有角色使用同一个模型和同一个推理强度（原因见 7.0）。

流式：

- 三个适配器只实现流式（SSE），不另写非流式路径。
- 适配器把各家事件统一转换为同一套内部事件，以 `iter.Seq2[Event, error]` 返回：

```go
type EventKind int // TextDelta | ReasoningDelta | ToolCallStart | ToolCallArgsDelta | ToolCallEnd | Usage | Done

type Event struct {
	Kind      EventKind
	Text      string          // TextDelta / ReasoningDelta
	Reasoning *ReasoningBlock // 完整推理块，含需要原样回传的签名或加密内容
	ToolCall  *ToolCallDelta  // 调用 ID、名称、参数片段
	Usage     *Usage          // 输入、输出、缓存读取、缓存写入、推理 token
	StopReason string         // Done
}
```

- agent 循环消费事件，拼出完整的助手消息；CLI 的 `-v` 和托盘的进度显示也从这里订阅。
- 超时改为空闲超时：超过一定时间没有收到任何数据才判定失败，推理时间长不会被误判为超时。整次运行的时间上限另由 `RunConfig.Timeout` 控制。
- 流在中途断开时视为整次请求失败，按重试规则从头重发；不拼接半截响应。

其他：

- 429 和 5xx 做指数退避，最多 3 次。
- 每次请求都记录 usage，包括缓存读取和写入的 token 数，评测时据此统计缓存命中率。

### 6.2 循环

```go
type Tool interface {
	Name() string
	Description() string
	Schema() json.RawMessage
	Call(ctx context.Context, args json.RawMessage) (string, error)
}

type RunConfig struct {
	Model        string
	Effort       string
	System       string
	Tools        []Tool
	Terminal     string // 终止工具名，如 "submit_findings"
	MaxTurns     int    // 默认 40
	MaxTokens    int    // 整次运行累计 token 上限，取自 usage
	ToolOutputCap int   // 单次工具输出字符上限，默认 20000
	Timeout      time.Duration
}

func Run(ctx context.Context, c *llm.Client, cfg RunConfig, user string) (json.RawMessage, Usage, error)
```

行为：

1. 发送消息与工具定义。模型返回工具调用时，同一轮内的多个调用并行执行，结果按顺序回填。
2. 工具返回错误，或参数不合法，以文本形式交给模型处理，不终止运行；工具内部的 panic 被恢复，同样转成错误文本。
3. 模型调用终止工具时，取它的参数作为结果并结束。
4. 模型只回复文本、没有调用任何工具时，追加一次提醒，要求调用终止工具；再次如此则以失败结束。
5. 达到轮数、token、时间或上下文窗口上限前，追加一条“立即提交”的提醒，给一轮机会收尾；仍未提交则以失败结束，并保留已有的工具记录便于排查。
6. 不做上下文压缩、会话持久化和扩展机制。

缓存：system 提示和规则文件放在消息最前面且保持不变，方便上游的前缀缓存命中。

### 6.3 只读工具

所有路径都相对于 RepoDir：先 `Clean`，拒绝绝对路径和 `..`，解析符号链接后再次确认仍在根目录内。拒绝读取 `.git/`、`.env*`，以及常见的密钥与凭据文件。没有网络工具，没有 bash。

| 工具 | 说明 |
|---|---|
| `read_file(path, start_line?, end_line?)` | 返回带行号的内容，默认最多 2000 行，超出则提示分段读取。被 gitignore 的 `node_modules/`、`vendor/` 等依赖目录在临时 worktree 里不存在，此时改从 MainDir 读取，并在输出中注明来源 |
| `read_base_file(path, start_line?, end_line?)` | 读 base 一侧的版本（`git show <base>:<path>`），用于对比改动前的行为 |
| `grep(pattern, glob?, max_results?)` | `git grep -n -E`；未提交模式加 `--untracked` |
| `find_files(glob)` | `git ls-files --cached --others --exclude-standard -- ':(glob)<pattern>'` |
| `git_log(path, max?)` | `git log --oneline -n <max> -- <path>` |
| `blame(path, start_line, end_line)` | `git blame -L`，仅限 head 一侧 |
| `submit_findings(findings)` | 终止工具，参数按第 8 节的 schema |

## 7. 流水线

```
Source -> diff.Set -> plan.Groups
  -> 审查：每组运行一次审查 agent，得到候选发现（组间并发，默认 3）
  -> 验证：每个候选单独运行一次验证 agent，判断成立或不成立，只保留成立的
  -> 定位：校验行号
  -> 去重：组内与组间合并，与上一轮比对
  -> 输出
```

### 7.0 提示词组装与缓存

前缀缓存的规则很简单：请求的开头部分逐字节相同才能命中。一次审查里会有多个审查 agent、验证 agent，增量复审时还有复查 agent，而且每个 agent 每一轮都要重发完整记录。所以组装提示词时只看一件事：越稳定的内容越靠前，并且让所有 agent 共用尽可能长的开头。

分层（从前到后）：

| 层 | 内容 | 在什么范围内相同 |
|---|---|---|
| L0 工具 | 全部工具定义，包括所有角色的终止工具；顺序固定，schema 为嵌入的原始 JSON | 同一版本的 Margo 处处相同 |
| L0 system | 审查章程：总规则、严重程度标准、发现的写法、正反例、输出语言 | 同上；只随版本和 `language` 配置变化 |
| L1 仓库 | 仓库在 base 一侧的全部规则文件，按路径排序 | 同一仓库的不同 PR、同一 PR 的多次推送 |
| L2 本次审查 | PR 标题、正文、作者，文件清单，预算内的整份 PR diff（带行号） | 本次审查的所有 agent |
| L3 任务 | 角色说明，加上本组负责的文件或待验证的候选 | 单个 agent |
| L4 对话 | agent 自己的记录，只追加 | 单个 agent 的各轮之间 |

由此推出的几条规则：

1. **角色差异只放在 L3。** 审查、验证、复查共用一份 system 提示和同一组工具，"你现在扮演什么角色、应该调用哪个终止工具"写在 L3。如果给验证 agent 换一份 system 提示，L0 之后的缓存就全部失效。agent 调用了不属于自己角色的终止工具时，循环把它当作错误返回给模型。
2. **整份 diff 放进 L2，不是只放本组的 diff。** 每个审查 agent 都能看到整个 PR，跨文件的问题更容易发现；L3 再说明"你负责第 k 组，其他组的问题只在影响本组时提及"。这份 diff 第一次之后都按缓存价格计费。超出预算时，L2 只放文件清单，各组的 diff 移到 L3。
3. **规则文件取 base 一侧的全部文件，不按改动文件筛选。** 按改动文件筛选，换一个 PR 内容就变了；取全部，同一仓库的 PR 之间也能复用 L1。用 base 一侧还有一层安全上的考虑：PR 不能通过修改自己的 `AGENTS.md` 或 `REVIEW.md` 来影响对自己的审查，这些修改照常作为 diff 被审查。
4. **前缀里不放会变的东西。** 不放时间戳、随机 ID、提交 SHA，也不放临时 worktree 的绝对路径；工具输出一律使用仓库相对路径。工具输出的排序和截断也必须确定，同样的调用得到逐字节相同的结果。
5. **记录只追加。** 已经发出去的消息永远不改：不截短旧的工具结果，不重排，不做压缩。控制长度只靠两样东西：工具输出在产生时就截断，加上轮数上限。临近上限时的提醒同样追加在末尾。
6. **一次审查内固定模型和推理强度。** 缓存按模型区分；Anthropic 修改 thinking 参数也会让消息部分的缓存失效。如果为了省钱给验证换一个便宜的模型，就要接受它不能复用审查阶段的缓存。这是一个需要用评测数据来权衡的配置项，默认不启用。
7. **先预热，再并发。** 缓存要等第一个请求开始返回才能用，同时发出的多个相同前缀的请求会各自全额写入缓存。所以先只发第一组的第一个请求，收到响应后再按并发数发出其余请求。

各协议的落地方式：

- `anthropic`：断点依次放在 L0 末尾、L1 末尾、L2 末尾，第四个随对话移动，始终放在最后一条消息上，正好用满 4 个。
- `openai-responses`：`prompt_cache_key` 取 L0 加 L1 的哈希，让同一仓库的请求尽量路由到同一处缓存。
- `openai-chat`：依赖服务端的自动前缀缓存，只要遵守上面的规则即可。

diff 的呈现方式：每行标出 head 一侧的行号，删除的行标出 base 一侧的行号。这样模型引用行号时直接照抄，定位错误会明显减少。

```
=== packages/x/store.ts (modified, +12 -3) ===
@@ head 120-141 @@
 120    const a = load()
 121 +  const b = normalize(a)
     -  const b = a                       [base 119]
 122    return b
```

需要用评测比较的两种验证方式：

- **独立验证（默认）**：从共享的 L0 到 L2 开始，L3 只给出候选发现及其证据位置，由验证 agent 自己去读证据。偏差小，但会重复一部分探索。
- **分叉验证**：直接接在审查 agent 的完整记录之后，追加"现在逐条尝试推翻你的发现"。整段探索都能命中缓存，成本很低，但同一个上下文容易确认自己的结论。

两者都在 PR #19 用例上跑，比较精度和 token 用量后再决定默认值。

正反例的来源：L0 里的例子不能取自评测用例，否则评测结果不可信。

### 7.1 审查提示的原则

具体提示词文本在实现阶段编写，放在 `prompts/`。原则如下：

- 只报告能给出具体触发场景的问题；讲不出场景的不报告。
- 不报告纯风格问题；不报告本次改动之外、也没有被本次改动触发的既有问题。
- 标题写用户能感知到的后果。
- 声称“宿主或依赖支持某行为”时，必须先用工具读到对应源码或锁定的版本。
- 输出语言由配置 `language` 决定，默认中文。

### 7.2 规则文件

从 base 一侧收集全仓库的 `REVIEW.md`、`AGENTS.md`、`CLAUDE.md`（`git ls-tree` 加 pathspec），按路径排序后放进 L1，每个文件前标明它所在的目录，并说明"规则只适用于该目录及其子目录"。位于 `.agents/`、`.devin/`、`.github/` 这类子目录中的规则文件，视为属于其父目录。总大小设上限，超出时优先保留与改动文件距离最近的，同时在输出中列出被省略的文件。未提交模式下 base 就是 `HEAD`。

### 7.3 验证

验证 agent 拿到：单个候选发现、对应的 diff 片段，以及同一套只读工具。它的任务是尝试推翻这个发现：确认代码路径确实会执行，例子确实能触发。只输出 `confirmed` 或 `rejected` 加一句理由。被否决的发现写进调试日志，不出现在结果里。

### 7.4 定位

- 行范围全部落在可评论行内：`Inline = true`。
- GitHub 要求多行评论的 start 和 end 位于同一个 hunk。跨 hunk 的范围先找到范围内第一条可评论行所在的 hunk，再收缩到该 hunk 内仍属于原范围的可评论行。
- 完全不在 diff 内：`Inline = false`，只放进总结，不作为行内评论。
- 去重合并可能再次扩大范围，所以合并后重新定位；存入草稿前的 Inline 范围都满足单 hunk 约束，避免因为一条评论的行号错误而导致整个 review 被 GitHub 拒绝。

### 7.5 去重与增量

- 指纹：`sha1(kind + path + 规范化后的标题)`，再加行范围的邻近判断。同组内重复的直接合并，跨组的由一次轻量的模型判断确认后再合并。
- 增量复审（第三阶段）：记录上次审到的 head SHA。新的 head 如果是它的后代，就只审 `上次 head..新 head` 的改动，但文件清单仍然给整个 PR；如果是 force push，则整体重审。上一轮仍未关闭的发现逐条交给验证 agent，在新的 head 上判断是否仍然成立，不成立的标记为 `resolved`。

## 8. submit_findings 的 schema

```json
{
  "type": "object",
  "required": ["findings"],
  "properties": {
    "findings": {
      "type": "array",
      "items": {
        "type": "object",
        "required": ["kind", "severity", "path", "start_line", "end_line", "title", "scenario", "evidence"],
        "properties": {
          "kind": { "enum": ["bug", "security", "investigate"] },
          "severity": { "enum": ["high", "low"] },
          "path": { "type": "string" },
          "start_line": { "type": "integer", "minimum": 1 },
          "end_line": { "type": "integer", "minimum": 1 },
          "title": { "type": "string" },
          "scenario": { "type": "string" },
          "evidence": {
            "type": "array",
            "items": {
              "type": "object",
              "required": ["path", "start_line", "end_line", "note"],
              "properties": {
                "path": { "type": "string" },
                "start_line": { "type": "integer" },
                "end_line": { "type": "integer" },
                "note": { "type": "string" }
              }
            }
          },
          "example": { "type": "string" },
          "fix": { "type": "string" }
        }
      }
    }
  }
}
```

没有发现时提交空数组，这是正常结果。

## 9. 输出与发布

### 9.1 本地输出

- 终端：按严重程度排序，每条一行 `path:line` 加标题，下面是场景说明；`-v` 展开证据、例子和修复方向。
- `--json`：输出 `[]Finding` 和元数据（模型、token 用量、未审查的文件）。
- `--md`：Markdown 报告，方便贴到别处。

### 9.2 GitHub 草稿与发布（第二阶段）

- `margo pr` 只生成草稿，存进缓存目录 `drafts/<id>.json`，不会直接发布。草稿记录 PR 坐标、标题、URL、merge-base、head SHA、模型、推理强度、验证方式、语言、发现、未审查文件和日志目录。
- `margo post <草稿 ID>` 才调用 `POST /repos/{o}/{r}/pulls/{n}/reviews`：`event` 固定为 `COMMENT`，`commit_id` 用审查时的 head SHA，总结写在 body，`Inline` 的发现作为 `comments`。终端交互环境下先打印完整预览并询问确认；非终端环境必须显式传 `--yes`。
- 只发布 `bug` 和 `security` 发现。`investigate` 发现永不发布，只在本地预览中列为 not posted；这是精度优先策略，宁可漏报也不把不确定内容发给作者。
- 每条评论开头放隐藏元数据 `<!-- margo {"id":"...","kind":"..."} -->`，增量复审时用它找回线程，在原线程里回复“已解决”。
- 发布前重新读取 PR：已经发布、没有可发布发现、PR 不处于 open、或 PR head 已经变化时拒绝发布；head 变化提示草稿已过期，需要重新生成。GitHub 返回错误时原样报告，不改写内容后自动重试。
- GitHub token 依次从 `GH_TOKEN`、`GITHUB_TOKEN`、`gh auth token` 获取；`margo pr` 用它读取 PR 元数据，`margo post` 用它发布 review。token 只在 `internal/gh` 内使用，不会进入任何提示词、草稿、日志或工具输出。

## 10. CLI 与配置

```
margo                          等同 margo review
margo review [--base REV] [--head REV] [--json | --md] [-v] [--model ID] [--effort LEVEL] [--verify independent|fork]
margo pr <owner/repo#N | PR URL> [-v] [--model ID] [--effort LEVEL] [--verify independent|fork]
margo drafts [草稿 ID]          列出草稿，或查看单个草稿的完整发布预览
margo post <草稿 ID> [--drop finding-id[,finding-id...]] [--yes]
margo discard <草稿 ID>        丢弃草稿
margo watch                    无界面轮询（第三阶段）
margo tray                     托盘（第三阶段）
margo models                   列出可用模型并设定默认模型
margo doctor [模型]            检测各协议的 system 送达、流式工具调用与缓存，确定协议
```

`--base` 和 `--head` 都不给时，审未提交改动；给了任何一个，就进入区间模式，只审已提交内容。

配置文件位于 `os.UserConfigDir()/margo/config.json`：

```json
{
  "model": "",
  "effort": "high",
  "language": "zh",
  "concurrency": 3,
  "repos": [
    { "name": "klarkxy/dsh-editor", "path": "H:\\Code\\dsh-editor", "watch": true }
  ],
  "watch": { "interval": "2m", "who": "mine" }
}
```

`margo pr` 先在 `repos` 中查找 `name` 等于 `owner/repo`（大小写不敏感）的条目并使用其 `path`；找不到时检查当前目录的 git remotes，若其中一个匹配该 GitHub 仓库就把当前目录作为 clone。两者都不匹配时报错，要求把仓库加入 config.json 的 `repos`。确定目录后，使用该目录中第一个匹配该仓库的 remote 拉取 PR ref。

缓存目录 `os.UserCacheDir()/margo/` 下放 `worktrees/`、`drafts/`、`state/` 和 `logs/`。

## 11. 轮询（第三阶段）

- 对每个 `watch` 为真的仓库，请求 `GET /repos/{o}/{r}/pulls?state=open`，并带上 ETag；返回 304 时不计入速率限制。
- `who` 可取 `mine`（我创建的）、`requested`（请求我审查的）、`all`，默认 `mine`。草稿状态的 PR 跳过。
- 发现新的 head SHA，就加入审查队列；生成草稿后发系统通知；用户在托盘里查看、删除个别发现，再点发布。
- 只允许运行一个实例；托盘和 `watch` 共用同一份状态。

## 12. 评测

审查质量不能凭感觉调，第一阶段就要建立评测。

- 用例格式 `eval/cases/<名字>.json`：仓库路径、base、head，以及预期发现列表（路径、行范围、一句话描述，可附来源）。
- 第一个用例：dsh-editor PR #19 在提交 `50f9ce12fadc55a5970c5002389d1d0e42061189` 上的状态，base 取它与目标分支的 merge-base。预期发现以 Devin Review 在该提交上报告的 9 条为基础，再对照该 PR 中 Gemini 审查的意见补充。已在后续提交中被修复的，都算作确认成立的问题。
- 匹配规则：路径相同，且行范围重叠或相距不超过 10 行，就作为候选匹配，最终由人工确认。
- 指标：召回（命中了几条预期发现）和精度（其余发现中有几条成立，人工标注）。每次运行都记录模型、推理强度、token 用量、缓存命中率和耗时。
- 开发、自检和评测默认使用 magpie 上的廉价模型：`klarkxy/deepseek-v4.1-flash`、`klarkxy/glm-5.3-flash`、`minimax-code/MiniMax-M3.1-Flash`（Anthropic 协议）、`klarkxy/swe-2.1`、`klarkxy/grok-4.6`。截至 2026-12-01，magpie 中没有 Haiku。贵的模型只在需要对比上限时手动指定。
- 后续用例从实际使用中积累：发现有误报或漏报的 PR，就补进用例集。

## 13. 分阶段与完成标准

当前状态：第一阶段和第二阶段的代码已经实现；第三阶段尚未实现。第二阶段的真实 GitHub 发布没有在开发或测试中执行，写入路径由 httptest 覆盖；是否达到“在测试仓库发布一次”的验收标准取决于一次显式的人工发布。

| 阶段 | 内容 | 完成标准 |
|---|---|---|
| 1 | 未提交模式、区间模式、三种流式协议适配器、magpie 自动接入与 `margo doctor`、agent 循环、只读工具、按 7.0 组装提示词、审查 + 验证 + 定位 + 去重、本地输出、评测 | PR #19 用例能完整跑完，给出召回、精度和缓存命中率；单元测试覆盖 diff 解析、路径限制、行号定位、循环的终止与上限逻辑、各适配器的请求与响应转换，以及"同一次审查中各 agent 的 L0 到 L2 逐字节相同" |
| 2 | `margo pr`、草稿、`margo post` | 在测试仓库的 PR 上发布一次 review，行内评论全部挂在正确的行上 |
| 3 | `watch`、增量复审、MyGo 托盘 | 托盘能检测到新提交、生成草稿并发通知，确认后发布；再次 push 后能正确识别已解决的发现 |

## 14. 工具链与仓库

- `go.mod` 写 `go 1.27` 和 `toolchain go1.27.4`（截至 2026-12-01 的最新稳定版）。本机 Go 是 1.22.5，但 `GOTOOLCHAIN=auto`，构建时会自动下载对应版本，不需要改系统安装。
- 需要本机已安装 `git`（worktree 与 `:(glob)` pathspec 需要较新版本，本机是 2.46）；第二阶段起需要可用的 GitHub token，可以来自环境变量或已登录的 `gh`。
- 仓库公开，地址 `github.com/klarkxy/margo`，Go 模块路径相同。
- 许可证：复制 `klarkxy/sata-license` 的 `LICENSE-template.txt` 为 `LICENSE.txt`，版权行填 `2026 klarkxy(https://github.com/klarkxy)`，Project Url 填 `https://github.com/klarkxy/margo`，其余条款不改。
- 根目录 `README.md` 用英文，中文版放在 `docs/README.zh-CN.md`，两者互相链接、内容对等。本设计稿暂时保持中文。
- 托盘图标另行设计（第三阶段），不直接使用角色插画；可从角色最易辨认的元素（如棋盘格礼帽）提取剪影，保证 16px 下可辨认。

## 15. 待确认

1. `openai-responses` 在原生 OpenAI 模型上、`anthropic` 在 Claude 上的表现尚未实测；本机这两类模型价格较高，留到需要时再测，`margo doctor` 上线后可以随时检测。
2. `klarkxy` 供应商经 `anthropic` 协议会丢弃 system；它经 Gemini 协议的请求也返回 400（`model must be a nonempty string`）。问题出在 magpie 对该供应商的处理还是供应商本身，尚未确认，可另行反馈。
