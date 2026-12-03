# Margo 设计稿

> Margo has notes.

状态：四个阶段均已实现（见 13）。仓库公开，许可证为 Apache-2.0（见 14）。

Margo 是项目的角色，名字即取自她。角色只用于品牌与界面：README、托盘、通知采用她的口吻（如"Margo 对 #19 有 3 条意见"）。发布到 GitHub 的评论保持中性、专业的写法，提示词中也不加入人设。

## 1. 目标与非目标

目标：

- 本地审查代码改动：默认审当前未提交改动，也可审两个提交之间的区间（`base...head`）。
- 轮询 GitHub 上关注的 PR，发现新提交后生成审查草稿，默认人工确认后再以一次附行内评论的 review 发布；`watch.auto_post` 为 true 时由服务自动发布；再次 push 后做增量复审，在原线程里回复已解决的发现。
- CLI 是主要入口，调用方多为 agent：本地命令一律同步执行、不依赖后台服务。后台服务 `margo serve` 负责队列与轮询；托盘 `margo-tray` 只是连接服务的可视化客户端。三者在同一个 Go 模块里，共用同一套核心包。
- 支持三种常见模型协议（OpenAI Chat Completions、OpenAI Responses、Anthropic Messages），由用户配置；检测到本机 magpie 网关时自动接入并获取模型列表。

非目标（本设计不做）：

- 整仓审计（无 diff 的 full 模式）。它的切分、定位和提示词与 diff 审查完全不同，以后作为独立功能另行设计。
- GitHub webhook、对外服务的网关模式。`margo serve` 只监听本机回环地址，供本机的 CLI 与托盘使用；服务端审查直接在 GitHub Actions 里运行同一个 CLI。
- 让 agent 修改代码、执行 bash 或运行测试。唯一的例外是 6.3 的 `run_script`：模型写的 Starlark 脚本只能调用同一组只读工具，没有文件、网络、进程、时钟和随机源。
- 批准（APPROVE）或请求修改（REQUEST_CHANGES）。发布的 review 一律是 `COMMENT`。
- 跨机器协调：不同机器（可能是不同的人）各自部署的 Margo 各自处理，不互相去重。
- 暂不考虑：Docker 部署、团队审查请求（`requested_teams`）、以 GitHub App 身份发布。目前只面向个人使用；可以用 `github.user` 指定一个普通 bot 用户账号发布。

## 2. 总体结构

```
来源 (source)                     核心 (review)                               输出 (sink)
未提交改动 / 区间 / PR   -->   ReviewInput  -->  分组 -> 审查 -> 定位 -> 去重  -->  终端 / JSON / Markdown / GitHub 草稿
```

触发方式有三种，最终都通过 `internal/runner` 调用同一个 `review.Run`：

1. 本地命令：`margo review`、`margo pr` 等在当前进程内同步执行，不经过服务，服务是否运行都不影响结果。
2. 显式入队：`margo pr --queue`，或直接调用服务 API，由服务执行。
3. 轮询：服务轮询到新提交后自动入队。

优先级依次为本地命令、显式入队、轮询（规则见 11.3）。

目录：

```
cmd/margo/          CLI 入口，标准库 flag 实现子命令；包括无界面的 margo serve
cmd/margo-tray/     托盘与原生 UI（MyGo），服务 API 的客户端；含隐藏的 margo-tray serve 子命令
cmd/margo-eval/     评测入口
internal/source/    从 git 构造 ReviewInput（worktree / range / pr）
internal/diff/      解析 unified diff，得到文件、hunk 与可评论行集合
internal/plan/      把改动切成审查组
internal/llm/       多协议流式客户端、doctor 检测与 magpie 自动发现
internal/agent/     极简 agent 循环
internal/tools/     只读工具
internal/ptc/       Starlark 脚本工具（run_script），只触达只读工具
internal/review/    流水线编排
internal/finding/   Finding 类型、指纹、合并
internal/sink/      终端、JSON、Markdown 输出
internal/gh/        GitHub API：PR 列表、拉取 refs、发布 review、读取与回复评论线程
internal/store/     配置；SQLite 中的草稿、任务、轮询状态与 PR 发现记录
internal/runner/    一次完整的 PR 审查、复查与发布流程，CLI 与服务共用，只返回结果和错误、不打印
internal/service/   服务：任务队列、worker、轮询调度、限额
internal/api/       服务的本机 HTTP API 与 Go 客户端
internal/tray/      托盘的视图与状态（第四阶段），可脱离窗口测试
prompts/            提示词，go:embed 打包
eval/cases/         评测用例
```

两个可执行文件按是否有 GUI 划分：`margo` 是 console 子系统，agent 能拿到 stdout 和退出码，也能在 CI 和无界面环境运行；`margo-tray` 用 `-H windowsgui` 构建，开机启动时不弹出控制台窗口，MyGo 及其依赖只进入这个可执行文件。`margo-tray` 还包含隐藏的 `margo-tray serve` 子命令，因此可以单文件分发；托盘 UI 仍只通过本机 API 与服务通信，服务在独立进程中运行。两者不拆成独立模块，避免把 `internal/` 下的包变成公开 API。

依赖：git 和 GitHub 操作分别调用本机 `git` 与 HTTP API。合适的成熟第三方库直接使用，不重复实现；许可证须为 MIT、BSD、Apache-2.0 等宽松许可证，不使用 GPL 系，以保持与 Apache-2.0 兼容；固定的版本至少发布满 7 天。已使用的依赖：`github.com/kaptinlin/jsonrepair`（7.6 的 JSON 修复）。第三阶段加入 `modernc.org/sqlite`（BSD-3，纯 Go，无 cgo）和 `github.com/gofrs/flock`（BSD-3，服务单实例锁）；第四阶段 `margo-tray` 加入 `github.com/egoist/mygo`（MIT）；`run_script` 的 Starlark 运行时用 `go.starlark.net`（BSD-3）。Windows 资源使用 `github.com/tc-hib/go-winres` v0.3.3（0BSD）；它只是构建期工具，用 `go run ...@v0.3.3` 调用，不进入 `go.mod`。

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
	MergeBase string // PR 或区间的 merge-base；非增量时等于 Base。规则文件始终从这里读取，增量时也不取 Since（见 7.5）
	Rules   []RuleFile // 从 MergeBase 读取的规则文件
	Prior   []PriorFinding // 增量复审时已发布、状态为 open 或 unclear 的发现，附线程回复（见 7.5）
	Known   []finding.Finding // 用于去重的旧发现：open、unclear 和 dismissed
	Since   string   // 增量复审时上次已发布 review 的 head SHA；为空表示全量
	Anchor  *diff.Set // 定位用的 diff；增量时为整个 PR 的 diff（merge-base..head），否则为 nil，表示与 Diff 相同
}

type Kind string     // reviewer 只能提交 "bug" | "security"；"investigate" 仅为兼容旧草稿保留
type Severity string // "critical" | "high" | "medium" | "low" | "info"；旧草稿中的 investigate 固定为 "low"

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

严重程度从高到低：`critical` 是数据丢失或静默损坏、秘密暴露或可利用的安全漏洞，或普通输入下主路径的崩溃或中断；`high` 是主要功能对普通输入失败或产生错误结果，但不造成数据丢失；`medium` 是在现实但较少见的条件（如并发、特定配置或错误路径）下的错误行为，或用户会注意到但可以恢复的失败；`low` 是仅限边缘情况的错误行为，或影响较小且有简单变通方法；`info` 是真实但可忽略的缺陷，例如文档或注释与代码矛盾、误导性消息，或测试不再检查它声称的内容。

不做置信度打分，也不设验证阶段：Margo 只负责审查并报告发现，是否误报由读者（作者或替作者工作的 agent）判断。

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
- 区间模式只审已提交内容。为避免工作区的未提交改动混入，总是为 head 创建临时 worktree：`git worktree add --detach <cache>/worktrees/<sha 前 12 位>-<纳秒时间戳> B`。路径中带时间戳，CLI 与服务同时审查同一个提交时不会冲突。审查结束后移除；若进程异常退出，下次启动时用 `git worktree prune` 和缓存目录清理残留。

### 4.3 PR

- 只处理配置里有本地 clone 的仓库（见 10）；如果当前目录本身的某个 remote 指向该 GitHub 仓库，也可以直接在当前目录运行。
- 通过 API 取 PR 的 base SHA 与 head SHA；用 `git fetch --no-tags <remote> +refs/pull/<n>/head:refs/margo/pull/<n>/head` 拉取 head。拉取后该 ref 必须仍等于 API 返回的 head SHA，否则报错要求重新运行。
- 如果 base SHA 不在本地，再按 SHA 单独 fetch。之后与区间模式完全相同：base 一侧是 merge-base，同时带上 PR 标题、正文和作者。

### 4.4 排除与上限

- 排除二进制文件、`.gitattributes` 中标记为 `linguist-generated` 的文件（通过 `git check-attr`），以及常见 lockfile。被排除的文件只出现在文件列表里，不进入审查。
- 单文件新增行数和整次审查的总行数设上限，超出时在输出中明确列出“未审查的文件”，不静默截断。

### 4.5 git 调用加固

PR head 是不可信内容，自动轮询时任何人开的 PR 都可能被检出。Margo 发起的所有 git 调用（`internal/source` 与 `internal/tools`）统一加：

- `-c core.hooksPath=<缓存目录下的空目录>`：不运行任何 hook。实测（git 2.46）：`git worktree add` 会运行 `post-checkout`，工作目录是新建的 PR worktree；相对路径的 `core.hooksPath` 按发起命令的主工作区解析，所以 PR 自带的 hook 不会被执行，但用户自己的 hook 会在 PR 代码里运行（例如在 `post-checkout` 中执行 `npm install`，就会运行 PR 中 `package.json` 的脚本）。
- 环境变量 `GIT_LFS_SKIP_SMUDGE=1`：检出时不下载 LFS 对象；LFS 文件按二进制排除，不进入审查。

filter、diff 和 merge driver 只能来自本地 git 配置，PR 内容无法定义命令，不另做处理。回归测试覆盖上面的实测场景。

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

密钥只从环境变量读取（`api_key_env`），配置文件里不存明文。托盘启动的服务继承用户的环境变量；以后需要时再考虑系统密钥存储。

magpie 自动接入：

- 没有显式配置供应商时，检测本机 magpie。只读 `~/.config/magpie/settings.json`（Windows 为用户目录下同一路径；设置了 `XDG_CONFIG_HOME` 时用 `$XDG_CONFIG_HOME/magpie`）中的 `port`，缺省为 3425；请求 `GET /api/hello`，确认返回的 `name` 是 `magpie`。绝不写这个文件。
- 检测到后，自动添加名为 `magpie` 的供应商，Key 用 `magpie-margo`，调用量记在 `margo` 名下；`User-Agent: Margo/<版本>`。
- magpie 支持这三种协议，并能互相转换，但不同供应商在转换链路上的表现不一样（见下方实测）。Margo 按模型选择协议：供应商配置中显式写了 `protocol` 时直接使用，不做检测。否则 magpie 模型按 `GET /v1/models` 返回的 `native_endpoints` 选择，Anthropic 系列有 `/v1/messages` 时用 `anthropic`，否则依次选择 `openai-responses`、`anthropic`、`openai-chat`；命中后不跑 doctor。没有该字段（如路由组）或非 magpie 供应商时按 doctor 结果选择。猜测规则是 id 含 `claude` 或 `minimax` 时用 `anthropic`，其余用 `openai-responses`。
- `GET /v1/models` 失败后隔 1 秒重试一次；单次尝试上限为调用方剩余预算与 2 分钟中的较小者——2 分钟足以覆盖冷启动网关，超过则与挂死无法区分，且不会让一次挂死占满整个服务任务超时（错误按 transient 归类，任务会重试）；调用方截止时间更早时以调用方为准（`--timeout` 与服务任务超时在客户端组装前就已生效）。重试后仍失败时不当成"没有 `native_endpoints`"静默继续：显式配置了 `protocol` 时审查继续，但 `context_window` 未知并输出警告；未配置时直接报错，不退跑 doctor——列表都不可用的网关已严重降级，且此时得出的探测结果一旦缓存会污染之后 7 天的协议选择。

`margo doctor [模型]`：对每个协议发送少量廉价请求，检查三件事，结果缓存在状态目录，模型或供应商变化时重新检测。若所有协议都是零分（三项检查全部失败），说明大概率是网关本身不可达，什么都没探测到，这些结果不写入缓存，以便网关恢复后自动重测：

1. system 是否送达：在 system 中放一个随机串，要求模型原样复述。
2. 流式工具调用是否完整：要求调用一个回显工具，校验参数能拼接成合法 JSON。
3. 缓存是否生效：用同一段超过最小缓存长度的前缀连发两次，看第二次是否报告缓存读取。

手动运行时即使模型已有 `native_endpoints` 也仍然逐项检测，并在输出中注明实际审查协议来自该字段。

选择方式：每个协议按检测结果打分，工具调用通过计 4 分、system 送达计 2 分、缓存命中计 1 分，取总分最高的协议；同分时按猜测的原生协议、`openai-responses`、`anthropic`、`openai-chat` 的顺序取前者；没有任何检测结果时使用猜测结果。工具调用权重最高，因为流式工具调用不完整时审查根本无法运行；system 权重高于缓存，因为 system 被丢弃会让审查行为偏离设计，而缓存只影响成本和速度。这样 system 与工具都通过但不上报缓存命中的供应商（例如只支持 chat 的供应商）仍然落在可用的协议上，而部分模型（例如 grok-4.7）把复述随机串的 system 检测当成注入而拒绝时，也能凭工具和缓存得分入选。供应商在配置中显式写了 `protocol` 时直接使用，不做检测。

协议实测结论（前缀约 4800 token，同一流式请求连发两次）：

- `openai-chat`：正常命中前缀缓存（`prompt_tokens_details.cached_tokens`）；usage 在最后一个流式事件返回，需要 `stream_options.include_usage`。
- `openai-responses`：正常命中前缀缓存（`input_tokens_details.cached_tokens`）；usage 在 `response.completed` 事件返回。
- `anthropic`：原生支持 Anthropic 协议的供应商可正常送达 `system`、完成流式工具调用并报告 `cache_read_input_tokens`；但部分中转网关在将其他后端转换到 `anthropic` 协议时会整段丢弃 `system`。

因此协议选择不能仅靠模型名猜测；供应商显式配置 `protocol` 时直接使用，不做检测；否则 magpie 宣告原生端点时使用端点信息；两者都没有时以 `margo doctor` 的检测结果按上述打分规则选择。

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

- agent 循环消费事件，拼出完整的助手消息；CLI 的 `-v` 也从这里订阅。托盘不直接订阅事件，它显示的进度来自任务记录中的阶段（见 11.3）。
- 请求超时按空闲时间计算：超过配置的空闲时间没有收到任何 SSE 数据才判定失败，推理时间长不会被误判为超时。SSE 中以 `:` 开头的注释行是 keepalive，同样重置空闲计时，但不产生内部事件。整次审查的时间上限由外层 context 的 deadline 控制；agent 自身没有 wall-clock timeout。
- 流在中途断开时视为整次请求失败，按重试规则从头重发；不拼接半截响应。空闲超时同样按重试规则从头重发。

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
	Model         string
	Effort        string
	System        string
	Tools         []Tool
	Finish        func(text string) (json.RawMessage, error) // 校验并解析最终回复；nil 表示接受自由文本
	MaxTurns      int    // 默认 40
	MaxTokens     int    // 整次运行累计 token 上限，取自 usage
	ContextWindow int    // 模型上下文窗口，用于临近上限提醒
	ToolOutputCap int    // 单次工具输出字符上限，默认 20000
	IdleTimeout   time.Duration
}

func Run(ctx context.Context, c *llm.Client, cfg RunConfig, user string) (json.RawMessage, Usage, error)
```

行为：

1. 发送消息与工具定义。模型返回工具调用时，同一轮内的多个调用并行执行，结果按顺序回填。
2. 工具返回错误，或参数不合法，以文本形式交给模型处理，不终止运行；工具内部的 panic 被恢复，同样转成错误文本。
3. 模型只回复文本、没有调用任何工具时，这条回复就是最终回复；`Finish` 为 nil 时直接接受。
4. `Finish` 非 nil 时解析并校验最终回复。回复为空、因输出长度截断或解析校验失败时，把对应错误追加给模型要求重新输出，最多重试 2 次，仍然失败则该 agent 失败。
5. 达到轮数、token 或上下文窗口上限前，或整次审查的 context deadline 临近时，追加一条“立即提交”的提醒，给一轮机会收尾；仍未提交则以失败结束，并保留已有的工具记录便于排查。时间提醒只在 context 有 deadline 时启用：`Run` 开始时记录总时长 `total = deadline - start`，每个工具轮结束后，剩余时间不超过 `max(total/5, 最慢单轮耗时的两倍)` 就触发；没有 deadline 就不发时间提醒。agent 没有自己的 wall-clock timeout；运行由轮数、token/context 限制和模型流空闲超时约束，整次审查的 wall-clock 上限由外层 context 控制。
6. 不做上下文压缩、会话持久化和扩展机制。

缓存：system 提示和规则文件放在消息最前面且保持不变，方便上游的前缀缓存命中。

### 6.3 只读工具

所有路径都相对于 RepoDir：先 `Clean`，拒绝 `..`，解析符号链接后再次确认仍在根目录内；仓库内的绝对路径转成相对路径，仓库外的绝对路径拒绝。拒绝读取 `.git/`、`.env*`，以及常见的密钥与凭据文件。没有网络工具，没有 bash。

参数尽量修复而不是报错：`start_line` 小于 1 取 1，`end_line` 小于 `start_line` 时交换、为负数时取 `start_line`，`max_results`、`context`、`offset` 越界时取边界，未知 `mode` 回落到 `content`，仓库内的绝对路径转成相对路径；发生修复时在输出首行用 `[adjusted: …]` 说明，并且不把原始绝对路径写进输出。路径越出仓库根目录仍然拒绝。所有工具的输出必须确定：同样的参数得到逐字节相同的结果，排序和截断都固定。

| 工具 | 说明 |
|---|---|
| `read_file(path, start_line?, end_line?)` | 返回带行号的内容，首行说明路径与实际显示的区间（`path (lines A-B of N)`），默认最多 2000 行，被截断时末尾给出续读的 `start_line`，单行超过 2000 字符会截断。被 gitignore 的 `node_modules/`、`vendor/` 等依赖目录在临时 worktree 里不存在，此时改从 MainDir 读取，并在输出中注明来源 |
| `read_base_file(path, start_line?, end_line?)` | 读 base 一侧的版本（`git show <base>:<path>`），用于对比改动前的行为，输出格式同上 |
| `grep(pattern, glob?, max_results?, context?, ignore_case?, mode?, offset?)` | `git grep -n -E`；未提交模式加 `--untracked`。`context` 取匹配行前后若干行（0–10），`ignore_case` 忽略大小写，`mode` 为 `content`（默认）、`files` 或 `count`，`offset` 配合 `max_results` 分页。首行报告总数与本页范围，被截断时给出下一页的 `offset`。结果按（路径、行号）排序 |
| `find_files(glob)` | `git ls-files --cached --others --exclude-standard -- ':(glob)<pattern>'` |
| `git_log(path, max?)` | `git log --oneline -n <max> -- <path>` |
| `blame(path, start_line, end_line)` | `git blame -L`，仅限 head 一侧 |
| `file_stats(path, start_line?, end_line?)` | 报告文件的行数、字符数、字节数与最长行；给了行范围时再逐行给出字符数。用来替代用正则数字符 |
| `run_script(code, description?)` | 在一次模型轮次内执行模型写的 Starlark 脚本：每个只读工具是一个接受单个 dict 的函数，脚本用 `emit(text)` 交回结果。没有文件、网络、进程、时钟和随机源，不能 `load`，只预声明 `json`；循环只有 `for`。上限为内层调用 100 次、单次内层输出 4000 字符、结果 5000 字符（低于 agent 对工具结果的 20000 字节上限，多字节文本不会被再截一次）、30 秒、100 万步，超限和脚本错误都以结果文本交回，不算工具错误。脚本内层的工具实例按 4000 字符排版，区间说明和续读提示由工具自己产生，PTC 不再从中间截断；内层参数在调用前按工具的 JSON schema 校验类型。格式化或编码一个值之前先检查嵌套深度（64 层）与自引用，深度超限或成环同样以结果文本交回，避免 Starlark 自身的递归把 Go 栈打满。内层调用逐条写进 agent 日志（`script_call`），整段脚本记一条 `script` |

## 7. 流水线

```
Source -> diff.Set -> plan.Groups
  -> 审查：每组运行一次审查 agent，得到候选发现（组间并发，默认 3）
  -> 定位：校验行号
  -> 去重：组内与组间合并，与上一轮比对
  -> 输出
```

默认使用 7.6 的“先调研、再分叉审查”流水线；整份 diff 超出 L2 预算、调研或规划失败，以及 `--plan groups` 时，使用上面的按文件分组流水线。

### 7.0 提示词组装与缓存

前缀缓存的规则很简单：请求的开头部分逐字节相同才能命中。一次审查里会有多个审查 agent，增量复审时还有复查 agent，而且每个 agent 每一轮都要重发完整记录。所以组装提示词时只看一件事：越稳定的内容越靠前，并且让所有 agent 共用尽可能长的开头。

分层（从前到后）：

| 层 | 内容 | 在什么范围内相同 |
|---|---|---|
| L0 工具 | 全部只读工具定义；顺序固定，schema 为嵌入的原始 JSON | 同一版本的 Margo 处处相同 |
| L0 system | 审查章程：总规则、严重程度标准、发现的写法、正反例、输出语言 | 同上；只随版本和 `language` 配置变化 |
| L1 仓库 | 仓库在 base 一侧的全部规则文件，按路径排序 | 同一仓库的不同 PR、同一 PR 的多次推送 |
| L2 本次审查 | PR 标题、正文、作者，文件清单，预算内的整份 PR diff（带行号） | 本次审查的所有 agent |
| L3 任务 | 角色说明和本 agent 的具体任务 | 单个 agent |
| L4 对话 | agent 自己的记录，只追加 | 单个 agent 的各轮之间 |

由此推出的几条规则：

1. **角色差异只放在 L3。** 调研、规划、审查和复查共用一份 system 提示和同一组只读工具，"你现在扮演什么角色、最终输出什么格式"写在 L3。如果给不同角色换一份 system 提示，L0 之后的缓存就全部失效。
2. **整份 diff 放进 L2，不是只放本组的 diff。** 每个审查 agent 都能看到整个 PR，跨文件的问题更容易发现；L3 再说明"你负责第 k 组，其他组的问题只在影响本组时提及"。这份 diff 第一次之后都按缓存价格计费。超出预算时，L2 只放文件清单，各组的 diff 移到 L3。
3. **规则文件取 base 一侧的全部文件，不按改动文件筛选。** 按改动文件筛选，换一个 PR 内容就变了；取全部，同一仓库的 PR 之间也能复用 L1。用 base 一侧还有一层安全上的考虑：PR 不能通过修改自己的 `AGENTS.md` 或 `REVIEW.md` 来影响对自己的审查，这些修改照常作为 diff 被审查。
4. **前缀里不放会变的东西。** 不放时间戳、随机 ID、提交 SHA，也不放临时 worktree 的绝对路径；工具输出一律使用仓库相对路径。工具输出的排序和截断也必须确定，同样的调用得到逐字节相同的结果。
5. **记录只追加。** 已经发出去的消息永远不改：不截短旧的工具结果，不重排，不做压缩。控制长度只靠两样东西：工具输出在产生时就截断，加上轮数上限。临近上限时的提醒同样追加在末尾。
6. **一次审查内固定模型和推理强度。** 缓存按模型区分；Anthropic 修改 thinking 参数也会让消息部分的缓存失效。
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

正反例的来源：L0 里的例子不能取自评测用例，否则评测结果不可信。

### 7.1 审查提示的原则

具体提示词文本在实现阶段编写，放在 `prompts/`。原则如下：

- 只报告能给出具体触发场景的问题；讲不出场景的不报告。
- 不报告纯风格问题；不报告本次改动之外、也没有被本次改动触发的既有问题。
- 标题写用户能感知到的后果。
- 声称“宿主或依赖支持某行为”时，必须先用工具读到对应源码或锁定的版本。
- 输出语言由配置 `language` 决定，默认中文。

### 7.2 规则文件

从 base 一侧收集全仓库的 `REVIEW.md`、`AGENTS.md`、`CLAUDE.md`（`git ls-tree` 加 pathspec），按路径排序后放进 L1，每个文件前标明它所在的目录，并说明"规则只适用于该目录及其子目录"。位于 `.agents/`、`.devin/`、`.github/` 这类子目录中的规则文件，视为属于其父目录。总大小设上限，超出时优先保留与改动文件距离最近的，同时在输出中列出被省略的文件。未提交模式下 base 就是 `HEAD`；PR 模式下是 merge-base，增量复审时也一样（见 7.5）。

### 7.3 不做验证

Margo 不设验证阶段，也不过滤误报；是否采信由读者（作者或替作者工作的 agent）判断。审查 agent 报告它发现的问题，包括触发条件未能完全确认的问题；未确认的条件必须写进 scenario，让读者能自己判断。

### 7.4 定位

- 行范围全部落在可评论行内：`Inline = true`。
- GitHub 要求多行评论的 start 和 end 位于同一个 hunk。跨 hunk 的范围先找到范围内第一条可评论行所在的 hunk，再收缩到该 hunk 内仍属于原范围的可评论行。
- 完全不在 diff 内：`Inline = false`，只放进总结，不作为行内评论。
- 去重合并可能再次扩大范围，所以合并后重新定位；存入草稿前的 Inline 范围都满足单 hunk 约束，避免因为一条评论的行号错误而导致整个 review 被 GitHub 拒绝。

### 7.5 去重与增量

- 指纹：`sha1(kind + path + 规范化后的标题)`，再加行范围的邻近判断。同组内重复的直接合并，跨组的由一次轻量的模型判断确认后再合并。类型与路径相同且行范围重叠的合并成一条：行范围和 evidence 取并集，严重程度取最高；当后合并进来的那条严重程度更高时，标题、scenario、example、fix 和指纹一并采用它的，避免红灯评论配着已被覆盖的较轻发现的文字。一次审查内多条发现指纹相同（同标题的多处实例）时，按行号顺序给第二条起追加 `-2`、`-3` 等实例后缀；后缀只用于区分同轮实例和跟踪线程，严重程度高低的排序只决定展示顺序。

增量复审（第三阶段）：

- 基线是该 PR 上次**已发布**的 review，不是上一份草稿：只有发布过的发现才有 GitHub 线程可以回复。PR 从未发布过 review 时，每个新 head 都全量审查，同一 PR 的旧未发布草稿标为过期（`stale`）。本地命令与服务使用同一规则；`margo pr --full` 强制全量。
- 设上次发布时的 head 为 H0。fetch 之后，满足以下任一条件就走全量：H0 在本地不存在且按 SHA 也拉取不到；H0 不是新 head 的祖先（force push）；`H0..新 head` 中有 merge 提交（例如把 base 分支合并进来，否则 `git diff H0 新head` 会混进 base 分支的改动）；新的 merge-base 与上次发布的草稿记录的 merge-base 不同（base 分支变了或被 rebase）。H0 就是新 head 时（没有新提交，人或 agent 显式要求再审一次）走全量，但仍按下面的规则对旧发现去重，不运行复查。走全量的原因写进 stderr 和任务日志。
- 增量时 `Diff` 为 `git diff H0 新head`，放进 L2；文件清单仍然给整个 PR。`ReviewInput.Base` 设为 H0，所以 `read_base_file` 读的是 H0 一侧；草稿记录的 base 仍是 PR 的 merge-base（`ReviewInput.MergeBase`）。
- L2 末尾列出该 PR 已报告过、状态为 `open`、`unclear` 或 `dismissed` 的发现（类型、严重程度、路径、行号、标题，不含 SHA），告诉审查 agent 不要重复报告；同一次审查的所有 agent 看到的这一段逐字节相同，符合 7.0。
- **规则文件仍取 PR 的 merge-base（`MergeBase`），不取 H0。** H0 属于 PR 自己的内容，取 H0 等于允许 PR 用早先的提交修改 `AGENTS.md` 来影响后续审查，违反 7.0 第 3 条。
- **定位按整个 PR 的 diff（`Anchor`，merge-base..新 head）计算可评论行。** GitHub 只允许评论落在 PR 整体 diff 中的行；增量 diff 的上下文行不一定在其中。
- 未关闭的发现：该 PR 已发布、状态不是 `resolved` 或 `dismissed` 的全部发现（跨多轮累积，记在 11.2 的 `pr_findings` 表中）。它们作为 `Prior` 一起交给**一个**复查 agent，不逐条各开一个。复查 agent 从调研 A 分叉（按文件分组的流水线中直接从 L0 到 L2 开始），任务模板 `prompts/task-recheck.md` 只出现在 L3，遵守 7.0 第 1 条。
- 复查判断的是问题在新 head 上是否已修复，不判断原发现是否为误报。输出 `{"rechecks": [{"id", "status": "resolved" | "open" | "unclear", "note"}]}`；漏掉的 ID 按 `unclear` 处理。保存复查结果时从原发现带入 severity 供发布 verdict 使用；旧草稿没有 severity 时按低于 high 处理。
- 复查 agent 同时拿到每条发现的 GitHub 线程回复（最多 5 条，每条截断到 2000 字符），作为 L3 中的不可信材料：作者可能在线程里说明了理由或修复方式。
- 新发现中与 `open`、`unclear` 或 `dismissed` 的旧发现重复的，不再报告：指纹相同（比较前去掉实例后缀 `-N`，否则较高档那条被解决后，存成 `指纹-2` 的实例会再以无后缀指纹重报一次），或者类型与路径相同、行范围相距不超过 3 行（旧发现的行号是 H0 一侧的，只作近似比较）。`margo post --drop` 丢掉的发现记为 `dismissed`，以后不再报。
- 发布：每次发布都创建一次 `COMMENT` review；即使剔除后没有新发现、也没有复查为 `resolved` 的发现，也创建只有 body 的 review，作为下一轮增量的基线。body 的摘要里写出本次判定已解决的条数。review 创建并记入草稿之后，复查为 `resolved` 的发现用 `POST /repos/{o}/{r}/pulls/{n}/comments/{comment_id}/replies` 在原线程回复"已在 <sha7> 解决"，附复查说明，回复开头带 `<!-- margo {"resolved":"<id>"} -->`，读取线程回复时据此排除 Margo 自己的回复；原本不是行内评论的（没有 comment ID），写进本次 review 的 body。线程已被人手动 resolve 的不再回复（resolve 状态通过 GraphQL `reviewThreads.isResolved` 只读查询；查询失败时照常回复）。单条回复失败不回滚，作为警告报告给调用方。Margo 不调用 resolve。

### 7.6 先调研、再分叉审查

动机：按文件分组时，每个审查 agent 都从零开始了解这次改动。2026-12-01 的 ds-bot 评测里，一次 6 组的审查共做了 419 次 `grep`、`read_file` 和 `find_files`，读过的 52 个文件中有 22 个被两个以上的 agent 重复读取。慢模型把 15 分钟的大部分花在这些重复的了解上，留给审查本身的时间不够，超时也主要出在这里。

流程：

```
Source -> diff.Set（预算内）
  A 调研：一个 agent 了解这次改动，以一段文字总结结束
  ├─ B 规划：从 A 分叉，提出审查方向（JSON）
  ├─ C/D/E 审查：B 结束后，每个方向从 A 分叉出一个审查 agent（所有方向同时运行，不受 concurrency 限制），提交发现（JSON）
  -> 定位 -> 去重 -> 输出
```

A 调研：

- 起点与其他 agent 相同，即 L0 到 L2，再加调研任务（L3）。可用的工具也相同。
- 任务是弄清事实：改动想做什么，入口和调用方在哪里，数据怎样流动，相关的测试、文档和关联 issue 说了什么。
- **调研不下结论。** 不判断某处是否有缺陷，也不判断某个行为是否有意为之。作者意图只能引用来源（PR 正文、issue、注释、测试）原文转述，不做推断。拿不准的点写成待查问题。即使调研理解有误，也只会影响审查从哪里查起，不会替审查定性。
- 调研不提审查方向。最后一条回复不调用工具，内容是事实摘要和待查问题，这条回复即为结束。
- 上下文预算：B 和各个审查都会继承 A 的完整记录，所以 A 把上下文窗口的一半当作自己的上限（复用 6.2 第 5 条的提醒机制）。轮数和时间上限与审查 agent 相同。

B 规划：

- 从 A 的完整记录分叉，追加规划任务：根据调研自行决定审查方向的数量，每个方向包括名称、为什么要看、要查清的问题。方向由 B 根据这次改动提出，不使用固定的角度清单。方向是可证伪的风险假设（什么条件下会出问题），不是文件清单；改动小或风险单一时 1 个方向就够，两个方向不查同一件事，也不为凑数加方向。规划任务里带上改动规模（改动文件数、增删行数）供 B 判断。方向数只设 1 到 12 的硬边界，12 是失控保护而不是规划目标。
- B 只做规划，不做调研：它的记录不会传给审查，查到的东西会浪费。轮数上限很小（例如 5），工具定义仍然保留，以保证 L0 不变。
- B 跑在审查之前，同时完成了 A 记录的缓存预热。
- 输出不合法、或方向数为 0 或超过 12 时，回退到按文件分组的流水线。

C/D/E 审查：

- 每个方向的审查 agent 从 A 的完整记录分叉，不继承 B 的记录，末尾追加审查任务：第 k 个方向的名称、focus 和全部问题，其他方向只列标题。B 在规划时的推理可能带有初步判断，不应传给审查；其他方向的问题也不传，避免互相干扰。
- A 的记录对 B 和所有审查逐字节相同，整段都能命中缓存。B 已经完成预热，各审查同时发出：方向最多 12 个，全部并行可以保证都在缓存有效期内命中 A 的前缀。
- 每个审查都能看到整份 diff，只是从各自的方向去审，所以不按文件做覆盖检查。
- 调研记录里的事实可以直接使用，但它没有下的结论要审查自己去查。沿着本方向需要的继续调研，是审查的本职工作。
- 某个审查失败时，在输出中列出未完成的方向；全部失败时整次审查失败，与现在的处理方式相同。

结构化输出与结束方式：

- agent 没有终止工具。agent 的最后一条回复不调用工具就算结束：A 输出文字，B 和审查输出 JSON。JSON 的 schema 写在各自的任务说明里，内容与第 8 节的 schema 相同。工具列表只有只读工具，所有角色共用。
- 写文件、打印终端、发布到 GitHub 一直由程序完成，agent 只交回结果。这一点不变。
- 回复不是合法 JSON 时，先用 `github.com/kaptinlin/jsonrepair`（MIT）修复，它能处理代码块包裹、前后的说明文字、末尾逗号、单引号、注释等常见问题。例外：回复因输出长度上限而停止（`StopReason` 表示截断）时不做修复，直接要求重新输出，避免把半截内容补成一份看似完整的结果。发生过修复的回复，原文和修复结果都记进日志。
- 修复后再按 schema 校验。校验失败时，把错误追加给模型要求重新输出，最多重试 2 次，仍然失败则该 agent 失败。
- 已知风险：模型在调查途中只回复文字、没有调用工具，会被当成结束。对 B 和审查，解析失败后会让它重来；对 A，可能导致调研提前结束，需要在评测中观察。

关联 issue：

- PR 模式下，从 PR 正文中解析同一仓库的 issue 引用（`#123`、`owner/repo#123`、issue URL），最多取 3 个，读取标题、状态、正文和前 5 条评论。正文的截断规则与 PR 正文相同，每条评论截断到 2000 字符。内容由 `internal/gh` 在准备阶段只读获取，放进 L2，并按 7.0 第 4 条保持确定。模型仍然没有网络工具。
- issue 内容与 PR 正文一样，属于不可信数据，只作为了解意图的材料。
- 评测用例可以在 case 文件里离线附上 issue 内容，评测运行不访问 GitHub。

范围与回退：

- 第一版只在整份 diff 能放进 L2 预算时走这条流水线；超出预算的改动仍使用按文件分组的流水线。
- 默认使用这条流水线。CLI、配置与评测提供 `--plan survey|groups` 开关，保留按文件分组的流水线用于对比和回退。
- 调研 A 失败时，整次审查回退到按文件分组的流水线，A 的失败照常记入失败列表。

## 8. 最终回复 findings JSON 的 schema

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
          "kind": { "enum": ["bug", "security"] },
          "severity": { "enum": ["critical", "high", "medium", "low", "info"] },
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

reviewer 只能提交 `bug` 和 `security`；`investigate` 不再出现在模型可见的 schema 中，只为读取和展示旧草稿保留。没有发现时提交空数组，这是正常结果。

## 9. 输出与发布

### 9.1 本地输出

- 终端：按严重程度排序，每条一行 `path:line` 加标题，下面是场景说明；`-v` 展开证据、例子和修复方向。
- `--json`：输出 `[]Finding` 和元数据（模型、token 用量、未审查的文件）。
- `--md`：Markdown 报告，方便贴到别处。

### 9.2 GitHub 草稿与发布（第二阶段）

- `margo pr` 只生成草稿，不会直接发布。草稿记录 PR 坐标、标题、URL、merge-base、head SHA、模型、推理强度、语言、发现、未审查文件和日志目录；增量复审的草稿另记基线 head（`Since`）和复查结果。第三阶段起草稿存进 SQLite（见 11.2），首次打开数据库时一次性导入旧的 `drafts/*.json`，导入后把该目录改名为 `drafts.migrated`。
- 草稿状态：`open`（待发布）、`posted`、`discarded`、`stale`（同一 PR 有了更新的草稿、PR head 已变化或 PR 已关闭）。
- `margo post <草稿 ID>` 才调用 `POST /repos/{o}/{r}/pulls/{n}/reviews`：`event` 固定为 `COMMENT`，`commit_id` 用审查时的 head SHA，总结写在 body，`Inline` 的发现作为 `comments`。终端交互环境下先打印完整预览并询问确认；非终端环境必须显式传 `--yes`。托盘发布同样先显示完整预览、再确认。`watch.auto_post` 为 true 时，服务执行的任务跳过这个人工确认步骤，但走同一个 `runner.Post` 路径；直接执行的 CLI 命令不自动发布。
- review body 第一行仍是隐藏元数据 `<!-- margo {"head":"<sha>"} -->`；第二行是 `Review: approved|changes-requested|needs-decision`，第三行是 ``Reviewer: [Margo](https://github.com/klarkxy/margo) (<model>, effort <level>) @ `<sha7>` ``，其中 Margo 是指向 https://github.com/klarkxy/margo 的 Markdown 链接；括号内以逗号分隔模型名（去掉提供商前缀，即最后一个 `/` 之后的部分）和推理强度 `effort <level>`，未记录的项省略，两者都未记录时省略整个括号。这两行按独立审查约定固定用英文，不随 `language` 翻译；后面的摘要和各节仍按草稿语言本地化。
- verdict 按实际发布的新发现和复查结果计算（新发现剔除 `--drop` 和永不发布的 `investigate` 之后）：任一发布的新发现为 `critical` 或 `high`，或任一复查结果仍为 `open` 的 critical/high 发现存在时是 `changes-requested`；否则有未完整审查方向、有排除原因是 `size limit` / `agent failed` 的文件，或任一复查结果为 `unclear` 的 critical/high 发现存在时是 `needs-decision`；其余情况是 `approved`。`resolved` 复查不影响 verdict，medium 及以下发现的 `open` / `unclear` 复查也不影响；零新发现本身不妨碍 `approved`，`binary`、`generated`、`lockfile` 排除不影响 verdict。
- 零发现、零 resolved 复查的草稿也会发布：正文只有头部和摘要，`comments` 为空。这次 body-only review 同样记入草稿，作为下一轮增量复审的基线。
- 顶层 `labels` 配置可让发布后的 PR 同步审查标签，默认全部为空且完全不调用标签 API。review 创建并写入本地发布记录后，Margo 用 `GET /repos/{o}/{r}/labels?per_page=100` 分页读取仓库标签，用 `GET /repos/{o}/{r}/issues/{n}/labels` 读取 PR 当前标签：对 PR 上已配置的 `approved`、`changes_requested`、`needs_decision` 与 `re_review` 标签，除本次 verdict 对应的目标标签外，用 `DELETE /repos/{o}/{r}/issues/{n}/labels/{url-escaped-name}` 移除；再把目标标签和 `reviewer` 标签中尚未存在的项用 `POST /repos/{o}/{r}/issues/{n}/labels`（`{"labels":[...]}`）加入 PR。只使用仓库中已存在的标签，绝不创建标签；配置的标签不存在或任一标签 API 失败时只写入发布警告，不影响发布结果。
- 发布前先原子地领取草稿：`UPDATE drafts SET posting = 1, posting_at = ?, posting_token = ? WHERE id = ? AND status = 'open' AND (posting = 0 OR posting_at < now - 5min)`，影响 1 行才继续。领取期间每分钟续期一次，释放时只清除带自己 token 的领取。CLI 与托盘同时发布同一草稿时只有一方成功；进程崩溃留下的领取 5 分钟后失效，可以被重新领取或丢弃。GitHub 已创建 review 但本地记录写入失败时，不释放领取，错误信息中给出 review 地址。
- 只发布 `bug` 和 `security`；旧草稿中的 `investigate` 不发布。
- 每条评论开头放隐藏元数据 `<!-- margo {"id":"...","kind":"..."} -->`。GitHub 评论在加粗标题前用彩色灯标出严重程度（critical 红色 🔴、high 橙色 🟠、medium 黄色 🟡、low 绿色 🟢、info 蓝色 🔵），security 发现在标题后追加 `· security`。发布成功后读回该 review 的评论（`GET /repos/{o}/{r}/pulls/{n}/reviews/{review_id}/comments`），解析元数据，把发现 ID 与 comment ID 的对应关系写进 `pr_findings`，增量复审时用它回复原线程（见 7.5）。
- 发布前重新读取 PR：已经发布、PR 不处于 open、或 PR head 已经变化时拒绝发布；head 变化提示草稿已过期，需要重新生成。GitHub 返回错误时原样报告，不改写内容后自动重试。
- 未配置 `github.user` 时，GitHub token 依次从 `GH_TOKEN`、`GITHUB_TOKEN`、`gh auth token` 获取。配置 `github.user` 后，token 只来自 `gh auth token --hostname github.com --user <user>`，忽略环境变量和 gh 当前账号；首次写请求前先用 `GET /user` 验证登录名（缓存结果），不匹配时拒绝一切写请求，服务启动也立即验证并记录 `GitHub identity: <login>`。`github.user` 只在服务启动时读取，修改后需要重启服务才生效。注意 `watch.who` 的比较基准是 token 对应的账号：配置 `github.user` 后 `who=mine` 匹配的不是用户本人而是 bot 账号，通常要改成 `requested` 或 `all`；服务启动检测到这种组合会打印警告。`margo pr` 用 token 读取 PR 元数据，`margo post` 用它发布 review。token 只在 `internal/gh` 与缓存克隆 git 进程的注入环境中使用，不会进入任何提示词、草稿、日志、命令行参数、`.git/config` 或工具输出。

## 10. CLI 与配置

```
margo                          等同 margo review
margo review [--base REV] [--head REV] [--json | --md] [-v] [--model ID] [--effort LEVEL] [--plan survey|groups] [--timeout DURATION]
margo pr <owner/repo#N | PR URL> [--json] [--full] [--queue] [-v] [--model ID] [--effort LEVEL] [--plan survey|groups] [--timeout DURATION]
margo drafts [草稿 ID] [--json] 列出草稿，或查看单个草稿的完整发布预览
margo post <草稿 ID> [--drop finding-id[,finding-id...]] [--yes] [--json]
margo discard <草稿 ID>        丢弃草稿
margo serve                    后台服务：队列、轮询与本机 API（第三阶段）
margo jobs [任务 ID] [--json]   列出任务，或查看单个任务（第三阶段）
margo jobs wait <任务 ID>      阻塞到任务结束，退出码反映结果
margo jobs retry <任务 ID>     重试处于 error 的任务
margo jobs discard <任务 ID>   丢弃任务及其未发布草稿
margo models [--set ID] [--repo owner/repo|path]
                               列出可用模型；交互或用 --set 设定全局或仓库模型
margo doctor [模型]            检测各协议的 system 送达、流式工具调用与缓存，确定协议
margo-tray                     托盘与原生 UI（第四阶段），单独的可执行文件
```

`--base` 和 `--head` 都不给时，审未提交改动；给了任何一个，就进入区间模式，只审已提交内容。

本地命令一律在当前进程内同步执行，不经过服务：

- `margo pr` 不带 `--queue` 时直接审查并保存草稿。它在 `jobs` 表登记一行 `kind = direct`，写入阶段、结果和日志路径，所以服务与托盘能看到它；登记不依赖服务是否运行。
- `margo pr --queue` 通过 API 把任务交给服务，立即返回任务 ID；服务没有运行时报错退出，不偷偷写库。之后用 `margo jobs wait` 等待结果。
- `margo review` 审本地改动，只能在本进程执行，不登记任务。
- `margo jobs`、`drafts`、`post`、`discard` 直接读写本机 SQLite，不需要服务。

`--json` 输出供 agent 使用：`margo pr --json` 输出草稿 ID、任务 ID、发现、复查结果和元数据，字段与 `margo review --json` 一致；`--queue --json` 只输出任务 ID。

退出码：

| 码 | 含义 |
|---|---|
| 0 | 成功，无论有没有发现 |
| 1 | 运行失败：模型、git、GitHub 出错，或任务以 `error` 结束 |
| 2 | 参数或配置错误 |
| 3 | 被拒绝或已取消：发布被拒（草稿过期、已发布、PR 已关闭），任务被取消或丢弃 |

配置文件位于 `os.UserConfigDir()/margo/config.json`：

```json
{
  "model": "deepseek/deepseek-flash",
  "effort": "high",
  "language": "zh",
  "concurrency": 3,
  "plan": "survey",
  "idle_timeout": "2m",
  "timeout": "45m",
  "models": {
    "anthropic/claude-sonnet-5-5": { "effort": "high", "idle_timeout": "5m" }
  },
  "repos": [
    { "name": "owner/repo", "path": "/path/to/local/clone", "watch": true, "model": "openai/gpt-6.2-astra", "effort": "low" }
  ],
  "people": [
    { "login": "teammate", "model": "deepseek/deepseek-flash", "effort": "low" }
  ],
  "github": { "user": "margorita114514" },
  "watch": {
    "owners": ["klarkxy"],
    "interval": "2m",
    "who": "mine",
    "authors": ["OWNER", "MEMBER", "COLLABORATOR"],
    "debounce": "3m",
    "max_jobs": 1,
    "job_timeout": "45m",
    "auto_post": false,
    "limits": { "per_hour": 3, "per_day": 20 }
  },
  "labels": {
    "approved": "review/approved",
    "changes_requested": "review/changes-requested",
    "needs_decision": "review/needs-decision",
    "re_review": "review/re-review",
    "reviewer": "reviewed-by/other"
  },
  "logs": { "keep_days": 14 }
}
```

`concurrency` 只限制按文件分组流水线的组间并发；先调研、再分叉审查的方向审查始终全部并行。

`people` 按 PR 作者的 GitHub 登录名匹配（大小写不敏感），只在 PR 审查中生效。`github.user` 为空时不启用独立的身份约束；`watch.owners` 为空时不做 owner 级仓库发现。`watch` 与 `logs` 各字段见第 11 节；除 `github`、`watch.owners` 和 `labels` 示例外，表中的值就是默认值。示例中的 `labels` 是 DS-Bot 仓库使用的取值；不写 `labels` 或字段全为空时不同步标签。

选择规则：`model` 依次取 `--model`、`repos[]` 条目的 `model`、`people[]` 中 PR 作者条目的 `model`、顶层 `model`，仓库级与人员级都有时仓库级优先；`effort` 依次取 `--effort`、`repos[]` 条目的 `effort`、`people[]` 条目的 `effort`、`models[model].effort`、顶层 `effort`；`idle_timeout` 依次取 `models[model].idle_timeout`、顶层 `idle_timeout`、默认 2 分钟；`timeout` 依次取 `--timeout`、顶层 `timeout`、默认无上限。`models` 的键使用最终选中模型的写法，无论它来自 flag、仓库条目还是顶层配置。运行前 stderr 打印 `model: <id> (<source>)`，source 是 `flag`、`repo <name-or-path>`、`person <login>` 或 `config`。服务执行任务时在任务开始的那一刻按同一规则解析，并把结果记进任务记录。

`margo pr` 先在 `repos` 中查找 `name` 等于 `owner/repo`（大小写不敏感）的条目并使用其 `path`；找不到时检查当前目录的 git remotes，若其中一个匹配该 GitHub 仓库就把当前目录作为 clone。两者都不匹配、且仓库 owner 在 `watch.owners` 中时，按需使用缓存 clone `<CacheDir>/repos/<owner>/<repo>`（小写）：不存在时克隆到临时 sibling 目录，成功后 rename，并用 `<dir>.lock` 串行化：克隆用带 Margo git 加固的 `git clone https://github.com/<owner>/<repo>.git`，gitx 对缓存克隆目录（`<CacheDir>/repos/...`）下的所有 git 操作统一注入凭证：token 解析链与 API 客户端一致（配置 `github.user` 时只取 `gh auth token --user <user>`，否则依次 `GH_TOKEN`、`GITHUB_TOKEN`、`gh auth token`），以 `GIT_CONFIG_*` 环境变量写入 `http.https://github.com/.extraheader`（不进命令行，不进 `.git/config`），同时设 `GIT_TERMINAL_PROMPT=0`——缓存 clone 主要服务后台任务，交互式等待凭证输入会把任务挂起，凭证不足时应当直接报错并提示用 `gh auth login` 或 `gh auth setup-git` 配置；持锁期间先清理上次中断残留的 `.<repo>.clone-*` 临时目录；owner/repo 名先按 GitHub 字符规则校验再拼接路径，路径段对 Windows 保留名（con、nul 等）和尾随点做安全化；其他仓库仍报错，要求把仓库加入 config.json 的 `repos`。确定目录后，使用该目录中第一个匹配该仓库的 remote 拉取 PR ref。`margo review` 先取当前仓库的 git top-level，优先匹配 `repos[].path`；没有路径匹配时，再用仓库的 git remotes 匹配 `repos[].name`。仓库本身不保存 Margo 运行设置；remote 和路径只用于在 config.json 中找到对应条目，绝不从被审查仓库读取模型、推理强度或超时设置。

缓存目录 `os.UserCacheDir()/margo/` 下放 `worktrees/`、`state/`、`logs/` 和 `repos/`（owner 级发现仓库的按需 clone）。`state/` 中有 SQLite 数据库 `margo.db`、服务锁 `serve.lock`、服务连接信息 `serve.json`（见 11.5）、空的 `nohooks/` 目录（见 4.5），以及 `doctor.json`。第二阶段的 `drafts/` 导入后改名为 `drafts.migrated`。

## 11. 服务、队列与轮询（第三阶段）

### 11.1 进程与边界

```
margo（CLI，本地同步执行）──┐
                             ├── state/margo.db（SQLite，WAL）
margo serve（服务）─────────┘        ▲
  ├─ 轮询 GitHub -> 入队              │
  ├─ worker -> internal/runner        │
  └─ 本机 HTTP API <── margo-tray（只通过 API 访问）
                   <── margo pr --queue
```

- 同一台机器上，CLI 和服务共用同一个 SQLite 数据库（WAL 模式，`busy_timeout` 5 秒）：CLI 直接执行时写入自己的任务记录和草稿，服务读得到，托盘通过服务就能看到。
- 只运行一个服务：启动时对 `state/serve.lock` 加锁（`gofrs/flock`，进程崩溃时由操作系统释放），拿不到锁就报错退出。
- 托盘不直接打开数据库，所有读写都走 API；托盘和服务之间只有一个边界，以后服务换到别处运行也不用改托盘。
- 数据库有 `schema_version` 表，只向前迁移。CLI 或服务打开的数据库版本比自己支持的新时，拒绝写入，并提示升级对应的程序。

### 11.2 存储

| 表 | 内容 |
|---|---|
| `drafts` | 9.2 中草稿的全部字段，以及 `status`、`posting`、`since`、`rechecks` |
| `pr_findings` | `repo, number, finding_id, finding`（JSON）、`status`（`open` / `resolved` / `unclear` / `dismissed`）、`comment_id`、`posted_draft_id`、`last_checked_head`。增量复审的 `Prior` 和线程回复都依据这张表 |
| `pulls` | 轮询看到的 PR：`repo, number, title, author, author_association, html_url, head_sha, head_seen_at, draft, tracked, eligible, state, updated_at` |
| `etags` | `repo, cache（gh.PullsCache 的 JSON：每页的 ETag 与该页的 PR，304 时复用）` |
| `jobs` | `id, kind`（`direct` / `queued` / `watch`）`, repo, number, head_sha, status, stage, attempts, not_before, cancel_requested`（0 / 1 取消 / 2 重排）`, pid, heartbeat_at, model, model_source, error, draft_id, log_dir, request`（显式入队的 `model`、`effort`、`plan`、`timeout`，JSON），以及创建、开始、结束时间 |
| `service_state` | 服务的键值状态，目前只有轮询是否暂停 |

`jobs` 在 `(repo, number)` 上建部分唯一索引，只覆盖 `kind` 不是 `direct`、且 `status` 为 `queued` 的行，所以每个 PR 同时最多只有一个排队中的服务任务；正在运行的服务任务唯一性由领取任务的查询保证。直接执行不受这个索引约束，见 11.3。

### 11.3 任务

状态：`queued`、`running`、`done`、`error`、`canceled`、`discarded`。`stage` 记录当前阶段（准备、调研、规划、方向 k/N、复查、保存），由 runner 的进度回调写入，CLI 和托盘据此显示进度。

优先级与抢占：

- 直接执行（`kind = direct`）最优先，不占 `max_jobs` 名额，也不计入限额。开始时，同一 PR 排队中的任务直接取消；正在运行的服务任务设 `cancel_requested = 1`，服务每隔几秒扫表，看到后取消其 context。服务永远不取消直接执行的任务。
- 直接执行每 30 秒更新 `heartbeat_at`；服务发现 `running` 的直接任务心跳超过 2 分钟没更新，就把它标为 `error`（"进程已退出"）。
- 显式入队（`queued`）和轮询入队（`watch`）由服务的 worker 执行，同时最多 `max_jobs` 个，显式入队排在前面。每个任务的 context 带 `job_timeout`，避免卡住整个队列。
- `watch.auto_post` 为 true 时，服务任务成功生成草稿后先按 9.2 的同一条 `runner.Post` 路径自动发布，再把任务标为 `done`；不做额外的内容检查或严重程度过滤，零发现草稿也会发布为 body-only review。发布失败不影响任务结果，草稿保持 `open` 并释放领取，错误写入服务日志，仍可由人在托盘或用 `margo post` 发布。直接执行（`kind = direct`）不自动发布。

新 push：

- 同一 PR 出现新 head 时，排队中的任务改成新 head（轮询入队的任务把 `not_before` 推到防抖期结束）；正在运行的任务设 `cancel_requested = 2`（重排），取消后显式入队的任务立即按原参数重新排队，轮询入队的任务结束为 `canceled`，等防抖期过后由轮询重新入队（见 11.4）。`cancel_requested = 1` 是单纯取消（直接执行抢占、PR 关闭），不重排。
- 轮询对同一个 head 只入队一次：该 head 已有 `queued`、`running`、`done`、`error` 或 `discarded` 的任务（任何 kind）时不再入队，`error` 和人工丢弃因此不会被下一轮轮询绕过。
- 该 PR 处于 `error` 的任务和它产生的未发布草稿一并标为 `discarded`，新 head 照常自动入队，不需要人先处理旧错误。
- 轮询入队前检查：同一 head 已经有 `open` 或 `posted` 状态的草稿，或者正在被直接执行，就不再入队，服务重启后也就不会重复审查。显式入队和直接执行是人或 agent 明确要求的，不做这项检查，包括托盘里的"重跑"。

失败与重试：

- 暂时性错误：网络错误、GitHub 或模型返回 429 和 5xx（模型请求先经过 6.1 自己的重试），以及模型流空闲超时。任务等待一段时间后重试，间隔依次为 1、2、4 分钟，最多 3 次，仍然失败就进入 `error`。
- 其他错误（配置错误、git 错误、模型输出始终不合法、GitHub 401 或 404 等）直接进入 `error`。
- `error` 需要人来处理：在托盘里，或用 `margo jobs retry` / `margo jobs discard`。托盘提供"全部重试"。处于 `error` 的任务不阻塞其他 PR 入队和执行。
- 服务启动时，上次遗留的 `running` 服务任务重新排队，`attempts` 不变。

限额：

- 按 PR 数量计，不按 token：`limits.per_hour` 和 `limits.per_day` 是全局的滑动窗口，只统计轮询入队的任务。显式入队和直接执行不受限制，但显式入队仍然受 `max_jobs` 约束。
- 超额的轮询任务留在队列中暂不领取，窗口空出后再执行，不丢弃。

### 11.4 轮询

- `watch.owners` 中的每个 owner 在服务启动时和之后最多每小时发现一次：先探测 token 身份与 owner 类型，本人账号走 `GET /user/repos?type=owner`、组织走 `GET /orgs/{owner}/repos?type=all`、其他用户走 `GET /users/{owner}/repos?type=owner`（前两者含 token 可见的私有仓库），按 `Link` 翻页；探测或翻页失败直接报错，不退回公开端点——不完整的列表会让私有仓库退出轮询并误关其开放 PR。跳过 fork、archived、disabled 仓库。发现成功才刷新一小时缓存时间，失败不消耗该小时的配额、下一轮 poll 即重试，并继续用上次成功的列表；发现从未成功过的 owner 下，其仓库的开放 PR 不会因缺席 watch 集合而被清理关闭。有效 watch 集合是显式 `repos[]`（`watch=true`）与发现仓库的并集，大小写不敏感去重，显式条目的 path/model/effort 优先。仓库因改名、归档或删除而退出 watch 集合后，其开放 PR 会被取消任务、草稿标 stale、状态置为 closed 并删除对应的 `refs/margo/pull` 引用——发现列表始终是权威的（公开端点 ∪ `/user/repos` 按 owner 过滤，可见的仓库要么公开要么有关联，不存在既看不见又漏掉的私有仓库），所以缺席即消失。
- 每隔 `interval`，对有效 watch 集合中的每个仓库请求 `GET /repos/{o}/{r}/pulls?state=open&per_page=100`，按 `Link` 翻页，每页带 `If-None-Match`；返回 304 时不计入速率限制。遵守 `X-RateLimit-Remaining`、`X-RateLimit-Reset` 与 `Retry-After`，在剩余配额接近零时推迟到重置时间。每轮开始前重新读取 `config.json`（按修改时间判断）。
- 启动时用 `GET /user` 取当前用户的登录名，供 `who` 判断使用。
- `who`：`mine`（作者是自己）、`requested`（自己在 `requested_reviewers` 中）、`all`。**PR 一旦符合条件，就设 `tracked = 1`，一直跟踪到关闭**：用户的 token 发布 review 后，GitHub 会把用户从 `requested_reviewers` 中移除，不这样做的话之后的 push 就检测不到了。
- 草稿状态的 PR 跳过。`author_association` 不在 `authors` 列表中的 PR 不自动入队（`eligible = 0`），只在托盘中列出，由人手动触发。
- 防抖：head 变化时记下 `head_seen_at`，head 稳定满 `debounce` 后才入队，避免作者连续 push 时每个提交都审一遍。
- PR 关闭或合并时，取消它的任务，未发布草稿标为 `stale`，删除 `refs/margo/pull/<n>/head`。
- `auto_post` 默认 false；为 true 时，轮询入队与显式入队的服务任务在审查成功后自动发布草稿，规则见 11.3。
- 遇到 401 时重新获取一次 token（9.2 的顺序），仍然失败就按 11.3 处理。
- 电脑唤醒或网络恢复后立即轮询一次；断网期间按 `interval` 继续尝试，同类错误只记一条日志。

### 11.5 本机 API

- 默认监听 `127.0.0.1` 上的随机端口。启动后把 `{addr, pid, version, token}` 写进 `state/serve.json`（权限 0600），客户端从这个文件发现服务；服务退出时删除该文件。
- 每个请求必须带 `Authorization: Bearer <token>`，`Host` 必须是 `127.0.0.1:<port>` 或 `localhost:<port>`，防止 DNS rebinding。
- 接口：

| 方法与路径 | 作用 |
|---|---|
| `GET /api/status` | 版本、schema 版本、轮询是否暂停、界面语言（配置的 `language`）、各状态任务数、限额使用情况 |
| `GET /api/jobs`、`GET /api/jobs/{id}` | 任务列表与详情，包括直接执行的任务 |
| `POST /api/jobs` | 入队：`{"pr": "owner/repo#N", "model"?, "effort"?, "full"?}` |
| `POST /api/jobs/{id}/retry`、`POST /api/jobs/{id}/discard` | 处理 `error` 任务 |
| `GET /api/pulls` | 跟踪中且仍 open 的 PR，包括不满足 `authors` 条件、等待手动触发的 |
| `GET /api/drafts`、`GET /api/drafts/{id}` | 草稿与完整发布预览；`?drop=a,b` 时预览按丢弃这些发现后的结果生成 |
| `POST /api/drafts/{id}/post` | 发布：`{"drop": [...], "confirm": true}`，`confirm` 必须为真 |
| `POST /api/drafts/{id}/discard` | 丢弃草稿 |
| `POST /api/watch/pause`、`POST /api/watch/resume` | 暂停与恢复轮询 |

- API 只调用 runner 和 store，不包含审查逻辑。错误按 HTTP 状态码返回，正文为 `{"error": "..."}`。

### 11.6 维护

定时任务只有轮询，不另设调度器。以下清理在服务启动时和每个任务结束后执行，CLI 运行时也会顺带执行前两项：

- `git worktree prune` 并清理 `worktrees/` 中的残留（现有逻辑）。
- 删除已关闭 PR 的 `refs/margo/pull/<n>/head`。
- `logs/` 只保留最近 `logs.keep_days` 天。日志里有代码和提示词，这同时也是隐私方面的考虑。
- 已关闭 PR 的未发布草稿标为 `stale`；记录保留，不删除。

### 11.7 托盘（第四阶段）

- `margo-tray` 是单独的可执行文件，用 MyGo 的原生 UI（package `ui`，GPU 绘制，不需要 WebView），通过 11.5 的 API 访问服务。
- 启动时，如果服务没有运行，就将自身以 `margo-tray serve` 作为独立进程启动（托盘退出后服务继续运行）。用 `App.RequestSingleInstanceLock` 保证只有一个托盘，再次启动时把已有的窗口调到前台。
- 托盘图标显示状态（空闲、审查中、有待发布、有错误）。菜单包括：打开 Margo、暂停或恢复轮询、开机启动（`App.SetOpenAtLogin`）、退出托盘。
- 通知使用角色口吻，如"Margo 对 #19 有 3 条意见"；点击打开对应草稿。自动发布成功时改为通知已发布的意见数；任务进入 `error` 时也发通知。
- 窗口左侧是仓库和 PR 列表（包括等待手动触发的），右侧是详情：任务与进度、草稿中的各条发现（可逐条丢弃，展开后查看证据、例子和修复方向）、复查结果；操作有发布（先显示完整预览再确认）、丢弃、重跑、手动触发。重跑和手动触发都是向队列插入一条任务。
- 托盘 UI 进程不包含任何触发或审查逻辑；服务代码虽然位于同一可执行文件中，但只在独立的 serve 进程中运行。
- 实现细节：
  - 代码分两处：`cmd/margo-tray` 只负责 MyGo 的应用生命周期、托盘、菜单、窗口和通知；`internal/tray` 放状态模型（定时从 API 拉取快照、计算通知、分组）和视图函数，视图用 `ui.Render` 在没有窗口的情况下测试。
  - 托盘每 3 秒拉取一次 `/api/status`、`/api/jobs`、`/api/pulls`、`/api/drafts`。首次拉取只建立基线，不为已有的草稿或错误发通知。
  - 自动启动服务时，在 Windows 上用 `CREATE_NO_WINDOW` 启动 `margo-tray serve`，避免 GUI 程序拉起控制台窗口；服务的 stdout 和 stderr 追加写入 `state/serve.log`。启动后最多等 10 秒，直到 `serve.json` 可以连通。服务及 CLI 启动的 git、gh 等子进程在 Windows 上仅当本进程自己没有控制台（`GetConsoleWindow` 为 0，例如 GUI 子系统的 `margo-tray serve`）时才带 `CREATE_NO_WINDOW` 和隐藏窗口启动——没有控制台又不加这些标志时，每个子进程才会闪出控制台窗口。本进程已有控制台时（console 子系统的 `margo` CLI）不加这些标志，子进程继承当前控制台而不新开窗口，git 需要凭证时仍能在终端提示输入。
  - 界面语言跟随配置的 `language`，由 `/api/status` 返回（托盘不读配置文件）。
  - 发布前的预览带上丢弃的发现：`GET /api/drafts/{id}?drop=a,b`。
  - 正式图标设计完成前，托盘图标在代码里绘制：礼帽剪影，右下角用颜色圆点表示状态。
  - 关闭窗口只是隐藏，托盘继续运行；"退出托盘"不停止服务。

## 12. 评测

审查质量不能凭感觉调，第一阶段就要建立评测。

- 用例格式 `eval/cases/<名字>.json`：仓库路径、base、head，以及预期发现列表（路径、行范围、一句话描述，可附来源）。
- 第一个用例：dsh-editor PR #19 在提交 `50f9ce12fadc55a5970c5002389d1d0e42061189` 上的状态，base 取它与目标分支的 merge-base。预期发现以 Devin Review 在该提交上报告的 9 条为基础，再对照该 PR 中 Gemini 审查的意见补充。已在后续提交中被修复的，都算作确认成立的问题。
- 匹配规则：路径相同，且行范围重叠或相距不超过 10 行，就作为候选匹配，最终由人工确认。
- 指标：召回（命中了几条预期发现）和精度（其余发现中有几条成立，人工标注）。每次运行都记录模型、推理强度、token 用量、缓存命中率和耗时。
- 开发、自检和评测默认使用低成本、支持工具调用的模型；高成本模型仅在需要对比上限时手动指定。
- 后续用例从实际使用中积累：发现有误报或漏报的 PR，就补进用例集。
- 增量复审另需评测用例：同一 PR 的两个 head，加上第一轮已发布的发现，预期哪些应判为 `resolved`。

### 12.1 GitHub 相关测试

- 单元测试只用 httptest 模拟 GitHub，不访问真实 GitHub。服务的端到端测试同样可以用 httptest 搭一套完整的假 GitHub（PR 列表、新 head、发布、评论读回、线程回复），`gh.Client.BaseURL` 指向它。
- 与时间有关的逻辑（防抖、退避、限额窗口、心跳）注入时钟，测试不依赖真实时间。
- 真实 GitHub 的端到端测试只在设置了 `MARGO_E2E_REPO=<owner/test-repo>` 时运行，且仅允许写入该专用测试仓库。在这种模式下，`internal/gh` 遇到发往其他仓库的写请求一律直接报错。流程：
  1. 开测试分支和 PR；
  2. 审查并发布；
  3. 再 push 一次修复，做增量复审，检查原线程里出现"已解决"的回复；
  4. 关闭 PR，删除分支。
- 测试使用 4.5 的 git 加固，并只用廉价模型。

## 13. 分阶段与完成标准

当前状态：四个阶段的代码均已实现；托盘 GUI 尚未在真实桌面上手动验收。已在专用测试仓库上跑通 12.1 的端到端测试（首次审查并发布、push 修复后增量复审判定已解决并在原线程回复），覆盖了第二阶段"在测试仓库发布一次"和第三阶段增量复审的验收标准。服务自动检测新提交这一环由 httptest 覆盖，尚未在真实 GitHub 上运行。

第三阶段的实施顺序：4.5 的 git 加固（与自动化无关，最先做）；抽出 `internal/runner`，store 改用 SQLite 并导入旧草稿，原子领取发布，CLI 的 `--json` 和退出码，直接执行登记任务；`internal/gh` 的 PR 列表（ETag、翻页、限流）、`GET /user`、评论读回、线程回复与 resolve 状态查询；服务、队列、轮询、限额与 API；最后是增量复审。

| 阶段 | 内容 | 完成标准 |
|---|---|---|
| 1 | 未提交模式、区间模式、三种流式协议适配器、magpie 自动接入与 `margo doctor`、agent 循环、只读工具、按 7.0 组装提示词、审查 + 定位 + 去重、本地输出、评测 | PR #19 用例能完整跑完，给出召回、精度和缓存命中率；单元测试覆盖 diff 解析、路径限制、行号定位、循环的终止与上限逻辑、各适配器的请求与响应转换，以及"同一次审查中各 agent 的 L0 到 L2 逐字节相同" |
| 2 | `margo pr`、草稿、`margo post` | 在测试仓库的 PR 上发布一次 review，行内评论全部挂在正确的行上 |
| 3 | git 加固、SQLite 存储、`internal/runner`、`margo serve`（队列、轮询、限额、本机 API）、`margo jobs`、增量复审 | 用 httptest 搭的假 GitHub 覆盖轮询、防抖、抢占、新 push 取消、`error` 与重试、限额；测试仓库端到端测试中，服务能检测到新提交并生成草稿，确认后发布；再次 push 后能正确识别已解决的发现，并在原线程回复 |
| 4 | `margo-tray`（MyGo 原生 UI、托盘、通知） | 托盘能显示服务中的任务（包括 CLI 直接执行的），新草稿到达时发通知，在托盘里丢弃个别发现后确认发布 |

## 14. 工具链与仓库

- `go.mod` 指定 `go 1.27.3`（MyGo 的最低要求）和 `toolchain go1.27.4`（截至 2026-12-01 的最新稳定版）。在 `GOTOOLCHAIN=auto` 下，旧版 Go 构建时会自动下载对应工具链，无需手动升级系统安装。
- 需要环境已安装较新版本的 `git`（支持 worktree 与 `:(glob)` pathspec）；第二阶段起需要可用的 GitHub token，可以来自环境变量或已登录的 `gh`。
- 仓库公开，地址 `github.com/klarkxy/margo`，Go 模块路径相同。
- 许可证：Apache-2.0，根目录 `LICENSE` 为官方全文，不做改动；版权声明 `Copyright 2026 klarkxy` 写在两份 README 的许可证一节。2026-12-02 由 SATA 2.1 改为 Apache-2.0，当时代码只有一位作者。
- 根目录 `README.md` 用英文，中文版放在 `docs/README.zh-CN.md`，两者互相链接、内容对等。本设计稿暂时保持中文。
- 依赖版本按 7 天规则固定，截至 2026-12-01：`modernc.org/sqlite` v1.63.0（2026-11-22 发布；v1.64.0 当天发布，暂不用），`github.com/gofrs/flock` v0.13.2（2026-11-08），`github.com/egoist/mygo` v0.10.0（2026-11-17，要求 Go 1.27.3 以上，与本仓库的工具链一致）。
- `margo-tray` 在 Windows 上用 `-ldflags -H=windowsgui` 构建；只有原生 UI 窗口时不需要 WebView2，Linux 上需要 GTK 3，托盘图标还需要 `libayatana-appindicator3`。
- 两个 Windows exe 的文件图标来自角色插画 `docs/assets/margo.png`：先把透明背景居中补成 1024x1024 的 `cmd/margo-tray/winres/icon.png`（不裁剪、不拉伸），再生成 16、32、48、64、128、256px 的尺寸变体，由 go-winres 打包。`cmd/margo` 与 `cmd/margo-tray` 下的 `winres/winres.json` 还写入 0.1.0 版本信息和 manifest；生成的 `rsrc_windows_amd64.syso`、`rsrc_windows_arm64.syso` 提交进仓库，`go build` 自动嵌入。资源变更后在两个目录分别运行 `go run github.com/tc-hib/go-winres@v0.3.3 make --arch amd64,arm64` 重新生成。托盘里的 16px 状态图标仍按上文在代码中绘制，不使用这个文件图标。
- 托盘图标另行设计（第四阶段），不直接使用角色插画；可从角色最易辨认的元素（如棋盘格礼帽）提取剪影，保证 16px 下可辨认。

## 15. 待确认

1. `openai-responses` 在原生 OpenAI 模型上、`anthropic` 在原生 Claude 模型上的表现尚未实测；这两类模型调用成本较高，留待需要时用 `margo doctor` 验证。
2. 部分第三方中转供应商在经由 `anthropic` 等转换协议转发时可能丢弃 `system` 消息，目前依靠 `margo doctor` 自动检测并规避。
