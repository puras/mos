# MoS

[![CI](https://github.com/puras/mos/actions/workflows/ci.yml/badge.svg)](https://github.com/puras/mos/actions/workflows/ci.yml)

**MoS** 是基于 Go 的智能体基础框架（Agent Base SDK）：统一 LLM 接入、声明式工具系统、事件日志会话、可插拔循环驱动与安全纵深防御。用它构建智能体应用与智能体平台时，长程任务的可靠性问题（上下文腐化、工具误用、不可验证的"自我声明式完成"、无法断点恢复）由框架承接，业务代码只决定"要什么、允许什么"。

## 快速开始

```bash
git clone https://github.com/puras/mos.git && cd mos
go build ./... && go test ./...
```

```bash
go get github.com/puras/mos@v0.2.0   # 最新已发布版本
```

> `main` 上的开发对应 **v0.3.0**（开发中，尚未发布；发布时才打 `v0.3.0` 标签）。框架版本也有代码常量 `mos.Version`，与发布标签同名；`a.Describe()` 的快照第一行会打印它。

跑一个真实的智能体（`examples/minimal`，十几行装配）：

```bash
cd examples/minimal
export MOS_PROVIDER=anthropic          # openai / anthropic / gemini
export ANTHROPIC_API_KEY=sk-...        # 按协议取对应的那把
export MOS_MODEL=your-model-name
export MOS_BASE_URL=http://your-gateway  # 可选
go run . "只回答：1+1=?"
```

作为 SDK 引入时的最小代码：

```go
// ① 模型：协议 + 凭据 + 重试（参数是宿主的，机制是框架的）。
model, _ := mos.NewModel(mos.ModelConfig{
    Provider: "anthropic",
    APIKey:   os.Getenv("ANTHROPIC_API_KEY"),
    Model:    "your-model",
    Retry:    llm.RetryPolicy{MaxAttempts: 3},
})

// ② 工具：无副作用默认集 + 文件工具一套（jail 根 = 工作目录，写前观察门开启）。
reg := tool.NewRegistry()
for _, tl := range builtin.Default() {
    reg.Register(tl)
}
fileTools, _ := builtin.FileToolsIn(".")
for _, tl := range fileTools {
    reg.Register(tl)
}

// ③ 一行装配：模型、工具、安全、上下文工程一次装好。
a, _ := mos.New(mos.Config{Model: model, Tools: reg})
fmt.Print(a.Describe()) // 装配快照：装了什么、没装什么，都是事实

// ④ 会话（JSONL 持久化，重启可恢复）+ 跑一轮。
sess, _ := session.Open("data", "my-agent")
reply, _ := a.Run(context.Background(), sess, "帮我看看这个项目")
```

完整演示（策略、审批、shell、压缩、截断全开）：[examples/chat](examples/chat/)。

## 核心概念

| 概念 | 位置 | 一句话 |
| --- | --- | --- |
| **装配层** | 根包 `mos` | `mos.New(Config)` 一行装配；能力即证据，缺能力 fail-closed；`Describe()` 输出装配快照 |
| **循环驱动** | `agent/driver` | `LoopDriver` 接口；ReAct 已落地，PlanExecute / Reflection / Scripted 按 PRD 回填 |
| **会话** | `session` | append-only 事件日志是唯一事实来源；消息投影派生对话历史；JSONL 持久化、崩溃可恢复 |
| **工具系统** | `tool` | 结构体 tag 自动生成 JSON Schema（注册时缓存）；显式并发 opt-in；deferred 懒加载 + `tool_search` 支撑工具面规模化 |
| **执行通道** | `agent/execpath` | 守卫裁决 → 屏障式有界并发 → 按调用序回填，各驱动共用；错误即结果（回填给模型自我纠正） |
| **安全纵深** | `agent/policy` / `agent/hook` / `filesystem` / `sandbox` / `agent/approval` | Policy 规则 → Guard 守卫 → Sandbox 隔离 → 人工审批四层防线；HookBus 可改写、GuardBus 不可绕过 |
| **上下文工程** | `agent`（truncate/compact）+ `agent/prompt` + `agent/contextfile` | 结果截断（全文落盘可回读）+ token 预算压缩（模型生成摘要落日志）；系统提示词分节装配；AGENTS.md 等上下文文件发现与注入 |
| **能力包** | `tool/builtin` / `tool/web` / `tool/searchtools` / `httpx` | 文件五件套与搜索三件套；联网搜索/抓取（SSRF 防御）；工具发现 |
| **编排路由** | `agent/router` | 每轮先定「派给谁、凭什么」：关键词规则 → 分类器兜底 → fallback；成员（Manager / Executor / Auditor）的职责说明与工具面白名单按轮生效，决策落 `turn/start.route` |
| **版本** | 根包 `mos` | `mos.Version` 常量（与发布标签同名）；main 上的值 = 下一个待发布版本 |

## 特性

### 统一 LLM 接入

- OpenAI 兼容 / Anthropic / Gemini 三协议适配：函数调用、流式、用量归一；
- 用量口径统一：`FreshInputTokens`（去缓存计费输入）跨协议可比，缓存读/写单列，命中率自算；
- 策略化重试：只重试瞬时错误、指数退避 + 抖动、取消即终止；
- 流完整性按协议结束标记判定（半截文本与残缺工具参数 fail-closed）。

### 工具系统

```go
type SearchArgs struct {
    Query string `json:"query" mos:"desc=搜索词,required=true"`
    Limit int    `json:"limit,omitempty" mos:"desc=返回上限"`
}
```

- struct tag → JSON Schema，注册时生成缓存（循环内零反射）；
- 工具实现 `tool.ConcurrencySafe(args) bool` 并返回 true 才可与同批调用并发，默认独占（fail-closed）；
- **deferred 懒加载**（M2.10）：`RegisterDeferred` 注册的工具不进清单，模型经 `tool_search`（BM25，支持中文）按需激活，**下一次请求**起生效（同一轮内即可，不必等下一轮）——工具面增长时 prompt token 亚线性；deferred 集非空时 `tool_search` 自动装配，小工具集行为不变。

### 安全纵深（四层防线，逐层收窄）

1. **Policy 规则层** `agent/policy`：工具名级黑白名单，未知工具一律拒绝；
2. **Guard 守卫层** `agent/hook`：GuardBus serial 单调裁决，钩子结构上无法绕过；载荷冻结（钩子不得改写工具名/参数/CallID，守卫判定恒有效）；
3. **隔离层** `filesystem` + `sandbox`：文件 jail（Lexical + Realpath 双校验、symlink 逃逸防护、写前观察门）+ 进程沙箱（超时、进程组击杀、资源限制、环境裁剪；macOS Seatbelt 路径强制，Linux Landlock 规划中）；运行期可加根（`grant_access` 流程，两层同步生效、全程留痕）；
4. **人工 + 审计层** `agent/approval`：四档审批结果，问人由宿主注入（终端/Web），审计落会话日志。

参数级决策点：`mos.Config.Rules` 可对特定工具的参数做 deny / ask（例：`write` 到约定文件 → 转人工确认）。

### 会话与可恢复性

- append-only 事件日志：`Append` 同步落盘 fail-fast，日志不允许截断；崩溃恢复只补事件不改写（孤儿 turn 合成 interrupted）；
- 消息投影确定性可重放；工具调用与结果按 CallID 配对，投影对服务商永远合法；
- `session.Open(dir, id)` 一行建/恢复；`sess.TotalUsage()` 给出跨轮累计用量。
- **取消原因可分辨**：轮次被取消时 `turn/end.error` 与返回错误写明**原因**（宿主用 `context.WithCancelCause` 给，或用 `mos.Agent.RunWithCause(ctx, sess, input, cause)` 兜底）——宿主一眼能分清「用户点了停止」「超时中止」「进程退出」，不是一个分不清的裸 `context canceled`；原因没给就仍是裸的（框架不猜）。
- **结束原因可分类**（FR-D9）：`turn/end.reason` 是闭集——`completed` / `max-tokens`（输出触顶，**sticky**：任一步触顶后本轮不得降级为 `completed`，但正文照旧交付）/ `terminated`（扩展点显式终止）/ `aborted`（取消 ／ 超时：外部叫停）/ `error`（自己走不下去）/ `interrupted`（崩溃恢复合成）。宿主不必字符串匹配就不用再猜「这是不是用户停的」；哪一步触顶看 `assistant.finishReason`。
- **失败分类可统计**（FR-D9）：`tool/result.code` 是十五值闭集（`denied-by-guard` / `denied-by-hook` / `approval-rejected` / `approval-cancelled` / `approval-unavailable` / `payload-frozen` / `terminated` / `cancelled` / `tool-not-found` / `invalid-args` / `tool-error` / `registry-missing` / `hook-failed` / `post-execute-blocked` / `truncated-output`，空串 = 成功）——文本给模型自纠，`code` 给统计与审计（自纠成功率能按类型 group by，不靠 grep 文案）；`code` **不进模型投影**。
- **重复调用提醒**：连续相同调用（参数按 JSON 语义规整后比较）在第 3 ／ 5 ／ 8 次各提醒一次，首档轻提醒、之后带工具名与参数预览；只提醒不拦（advisory）——档位可在 `RunContext.RepeatReminder` 改，非法配置装配期报错。
- **空回复不当成完成**：模型这一轮**既无正文也无工具调用**（推理模型把「下一步要做什么」写进思维链就收手的典型产物）→ 本轮以 `turn/end{reason:"error"}` 收尾并返回 `react.ErrNoAnswer`（宿主可 `errors.Is` 认；详情写明「只有思维链 / finish_reason」），**不记成 completed**——那种失败在日志里没有错误、在界面上一切正常，最难排查。事实照旧留痕（那一轮的 assistant 事件带思维链与用量）；空回复不进模型历史（部分厂商拒收「既无 content 又无 tool_calls」的 assistant 消息）。

### 上下文工程

- **截断**：工具结果超限就地瘦身（行/字节双限），全文落工作区 `.mos-trunc/`，`read` 可回读；
- **压缩**：超过 token 预算（contextWindow − reserve）时模型生成结构化摘要落会话日志，投影从此遮蔽旧历史；切割点永不切断 ToolCall-Result 对；摘要调用**自带超时**（默认 3m，`mos.Config.SummaryTimeout` 可调，负数 = 不限）——摘要是整轮里的阻塞点，宿主轮次 ctx 只有 cancel 没有 deadline 时，超时让这一轮确定性地以「摘要调用超时」收尾，而不是永远挂着；压缩失败**默认终止本轮**（fail-closed）；宿主可显式改策略：`mos.Config.CompactionFailurePolicy = driver.CompactionSkipAndContinue` → 摘要失败则记一条压缩事件（原因在 `Compaction.Failed`）、回调 `mos.Config.OnCompactionFailure`、**跳过压缩、本轮继续**（上下文可能已超预算，溢出风险由宿主自担）；
- **提示词装配** `agent/prompt`：分节 Builder（身份 / 约定 / 项目上下文 / 工具指引 / 运行时事实，顺序中心化），装配期渲染一次、之后静态不变（利于 prompt cache）；
- **上下文文件** `agent/contextfile`：AGENTS.md / CLAUDE.md 向上递归发现，`AGENTS.override.md` 同目录替换，字节预算裁剪，全局约定 `~/.mos`（SDK 内嵌模板，只写不覆盖）；
- **技能** `agent/skill`（S8.1）：装配期发现技能目录（`SKILL.md` + frontmatter），清单（name + description）进系统提示词（静态，保 prompt cache），正文经专用 `skill` 工具按需加载；`disable-model-invocation` 的技能不进清单、模型不可加载；用户显式 `/name` 由宿主调 `Agent.ExpandSkill` 展开。

### 编排路由与三权分离（FR-D1 + FR-D2）

```go
Router: &mos.RouterConfig{
    Members: []router.Member{
        {Name: "lead", Role: router.RoleManager, Tools: []string{}, Keywords: []string{"先规划"}},
        {Name: "coder", Role: router.RoleExecutor, Tools: []string{"read", "write", "edit"},
            Trust: []string{"read"}}, // 审计信任范围（只能收窄）
        {Name: "auditor", Role: router.RoleAuditor, Tools: []string{}}, // 审计位不许持工具
    },
    Fallback: "lead",
}
```

- **每轮先定角色，再干活**：关键词规则（声明序、大小写不敏感、确定性可复算）→ 分类器（可选，默认不装）→ fallback；`turn/start.route` 写清 `name` / `role` / `source`（`rule|classifier|fallback` 三档之一，没有无来源的路由），日志能回答「这一轮给了谁、凭什么」；
- **成员差异是结构，不是措词**：职责说明追加进本轮系统提示词，工具面按声明白名单与父可见集**求交**（声明不能放大宿主策略，被挡项进 `Describe()` 诊断）；`auditor` 的工具面必空（装配期校验）；
- **审计不变式按成员独立生效**：`Agent.TaskState(sess)` 用 `session.DeriveTaskStateScoped` 复算事实——某条结果只在「产生它的那一轮派给了谁、那个成员信任什么工具」成立时才算证据；没装路由器时行为与旧版逐字一致；
- **续跑不重路由**：那一轮的决策已在日志里，重算会让同一轮出现两个决策、还会换掉工具面——`Resume` 直接沿用原决策。

### 可观测

- 事件类型覆盖 turn / assistant / tool / approval / compaction 等全链路，宿主可遍历 `sess.Events()` 或对接自有事件总线；
- `Describe()` 装配快照：装了什么、没装什么、降级警告，全部如实写明。

## 安全模型与边界（诚实的部分）

- **fail-closed 是全库纪律**：未知工具拒绝、capability 缺失即报错、审批未配置即拒绝、截断消息中的工具调用拒绝放行；
- 进程沙箱是**纵深防御的一层**，不是强隔离边界（黑名单可被解释器绕过）；面向不可信工作负载请叠加强隔离后端（规划中，PRD FR-E2）；
- 框架**不碰文件系统与网络**：需要 I/O 的能力以接口注入（`session.Persistence`、`contextfile.Reader`），宿主选实现；
- 近零依赖：协议层 + `google/uuid` + `gopkg.in/yaml.v3`，无其他第三方依赖。
  **例外（2026-11-04，S8.2）**：MCP 协议层引入**官方 Go SDK** `github.com/modelcontextprotocol/go-sdk` v1.8.0（另带 9 个传递依赖）——换取 `2026-07-28` 协议的正确性、版本协商、分页与边界情况；SDK 只在 `tool/mcp` 内部使用，对外仍是 MoS 自己的 `ServerConfig`/`Client`/`Tool`（SDK 类型不外泄）。
  **例外（2026-11-06，路径强制补齐）**：`landlock-lsm/go-landlock`（连带 `golang.org/x/sys` 与 kernel.org 的 `psx`）与 `SivanCola/windows-sandbox`（Windows 后端，只依赖 `x/sys`）。同样是**有意识的破例**（PRD NFR-6）：Landlock 是内核 API，标准库没有绑定；自己手写 syscall 等于自己实现一遍内核 ABI——出错的后果不是“报错”，而是“没隔离的假装隔离”。官方绑定是这个边界的唯一可信来源。`psx` 是它“把策略套到所有 OS 线程”的依赖，纯 Go 回落（不引入 cgo）。Windows 侧的 `windows-sandbox` 同样是“内核 API 没有标准库绑定”的情形（低完整性 token + ACL + Job Object），且它把**临时 ACL 的申请与回收**封在一次调用里——自己实现这套东西，ACL 残留与并发竞态的坑很深。

## 文档

- [docs/PRD.md](docs/PRD.md) — 产品需求（要什么）
- [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) — 目标架构与不变式（怎么立），含每个子系统契约
- [docs/tutorial.html](docs/tutorial.html) — 从零上手教程（可复制可编译）
- [docs/release-v0.1.0.md](docs/release-v0.1.0.md) — v0.1.0 发布说明（首个公开版本）
- [docs/release-v0.2.0.md](docs/release-v0.2.0.md) — v0.2.0 发布说明（Skills 与 MCP 接入；含修正清单与迁移提示）
- [docs/s8.1-skills.md](docs/s8.1-skills.md) — S8.1 Skills 重做一页说明（M3a / FR-D11）
- [docs/s8.2-mcp.md](docs/s8.2-mcp.md) — S8.2/S8.3 MCP 接入一页说明（FR-D8；官方 SDK / 协议基线 2026-07-28）
- [docs/s8.4-usability.md](docs/s8.4-usability.md) — S8.4 可用性优化一页说明（A 服务器摘要 ✅ / B 认证可诊断 ✅ / C 技能正文现读 + 显式 reload ✅ / D `allowed-tools` 求交诊断 ✅ / E MCP 资源工具 ✅）
- [docs/s8.5-subagent.md](docs/s8.5-subagent.md) — S8.5 SubAgent（FR-D3）一页说明（**设计分析已出 + 六条拍板已定**：agents-as-tools + 声明式定义；A/B/C 已落地，实现待做 S8.5-D）
- [docs/s10.1-loop-upgrade.md](docs/s10.1-loop-upgrade.md) — S10.1 Agent Loop 升级一页说明（M3a / FR-D9：`turn/end` 新增 `aborted` / `max-tokens`，`tool/result` 新增 `code`，重复提醒档位制）
- [docs/s10.2-routing.md](docs/s10.2-routing.md) — S10.2 编排路由与三权分离一页说明（FR-D1 + FR-D2：成员表、决策三档来源、`turn/start.route`、按成员判事实）
- 旧实现与旧文档考古：`main_bak1015` 分支（如 `git show main_bak1015:README.md`）

## 示例

| 示例 | 演示内容 |
| --- | --- |
| [examples/minimal](examples/minimal/) | 装配层最小可跑示例：十几行装出一个真能跑的智能体 |
| [examples/chat](examples/chat/) | 完整演示：流式输出、多协议切换、会话持久化与恢复、策略与审批、shell 验证回路、压缩与截断、AGENTS.md 注入、会话中途授权目录 |
| [examples/agents](examples/agents/) | 多 Agent 协作：拆解 / 执行 / 验收三角色 + 任务列表驱动 |
| [examples/mcp](examples/mcp/) | MCP 接入：连一台服务器、工具经 `tool_search` 搜到才进清单、暴露档与连接方式怎么换 |
| [examples/skills](examples/skills/) | 技能：目录即授权边界、清单进提示词而正文现读、`/技能名` 手势展开 |
| [examples/subagent](examples/subagent/) | 子代理：子代理目录即声明源、每个子代理是一个 `subagent__<名字>` 工具、白名单收窄的工具面、独立子会话与固定结构回执 |
| [examples/router](examples/router/) | 编排路由与三权分离：成员表（Manager / Executor / Auditor）装配期校验、规则命中与 fallback 两路各走一遍、按成员收窄的工具面与审计信任 |
| [examples/recovery](examples/recovery/) | 挂起-恢复：真进程 kill -9 → 重开会话 → 派生未决审批与悬空调用 → 宿主显式续跑 → 本轮正常收尾（不需要 API Key） |

## 路线图

- ✅ **已交付**：统一 LLM 接入、工具系统、ReAct 循环、执行通道、安全纵深、上下文工程、装配层、联网工具、工具规模化（M2.10）
- ✅ **R（发布准备，P0）**：协议层脱离本地 replace，外部工程 `go get` 可构建（v0.1.0 已发布）
- ✅ **挂起-恢复**（FR-G3，2026-11-06 重裁 → **2026-11-07 收口**）：**「日志即 checkpoint」**——不另设 checkpoint 文件、不建 `agent/checkpoint` / `agent/handle` 包；从会话日志派生未决审批与悬空调用，**宿主显式指示后**续跑那一次调用（审批决定同一轮内复用，不重复问人）。G4 的另一半，M4「可恢复运行目录」的前置——见 [docs/PRD.md](docs/PRD.md) FR-G3。**S9.1 ✅**（2026-11-07）：`session` 四个纯读派生接口（未决审批 / 已决结果 / 同轮同调用的已决决定 / 悬空调用）+ 审批**先验复用**（命中就不再问人，复用记新 id + `reusedFrom`）；**S9.2 ✅**（2026-11-07）：装配层 `Agent.Resume` —— 宿主显式指示后续跑那一次调用（沿用原轮次号、原样重放载荷、走同一执行通道、回填真实结果；无可续则明确报错且不收尾）；**S9.3 ✅**（2026-11-07）：真进程 SIGKILL 演练通过（子进程卡在审批等待里被杀 → 重开会话 → 派生未决审批 + 悬空调用 → 显式续跑 → 本轮正常收尾）
- ✅ **Agent Loop 升级**（FR-D9，2026-11-15 完成）：`turn/end.reason` 补 `aborted`（取消 / 超时：外部叫停）与 `max-tokens`（触顶且 **sticky**，正文照旧交付），空回复优先于触顶（先判 `error`）；`tool/result.code` 落十五值闭集（执行侧 `execpath.Code*` 定义、`session` 只承载、**不进模型投影**），`tool` 加 `ErrUnknownTool` / `ErrInvalidArgs` 两哨兵；重复调用提醒改「参数归化 + 档位制 [3,5,8] + 两档文案」（装配期 fail-loud）。只新增可统计标记，不新增事件类型——一页说明见 [docs/s10.1-loop-upgrade.md](docs/s10.1-loop-upgrade.md)，PI/DSH 对账见 §3.19
- ✅ **编排路由与三权分离**（FR-D1 + FR-D2，2026-11-15 完成）：路由目标是**成员**（角色位 manager / executor / auditor）不是驱动；决策三档来源 `rule`（声明序关键词）→ `classifier`（可选兜底）→ `fallback`，落 `turn/start` 的 `route` 载荷（**不新增事件类型**）；三权分离靠结构——`auditor` 工具面必空、工具面与父可见集求交、审计信任只能收窄，`Agent.TaskState` 按轮次成员独立判事实。一页说明见 [docs/s10.2-routing.md](docs/s10.2-routing.md)，PI/DSH 对账见 §3.20
- ⬜ **M3** 多智能体：SubAgent（agents-as-tools）、AgentTeam、并行 DAG；其中 **S8 预切片**：Skills 重做 ✅（S8.1，2026-11-04）→ MCP 客户端 + 装配 ✅（S8.2 / S8.3，2026-11-04，官方 SDK）→ **S8.4 可用性优化** ✅（A 服务器摘要、B 认证可诊断 + TokenProvider、C 技能正文现读 + 显式 reload、D `allowed-tools` 求交诊断、E MCP 资源工具，2026-11-04 全部落地）→ SubAgent（先 MCP 后 SubAgent）：**设计分析已出 + 六条拍板已定**（2026-11-06，PI/DSH 对账见 [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) §3.18，一页说明见 [docs/s8.5-subagent.md](docs/s8.5-subagent.md)；Skills / MCP 的对账见 §3.16）；**S8.5-A/B/C/D 已落地**（2026-11-07：声明与接缝 → 工具形态与白名单子注册表 → 装配层接线（独立子会话 + 模型覆盖）→ 文档与示例）
- ⬜ **M4** 生产化：Docker 强隔离、模型分级路由、评估与监控、可恢复运行目录
- ⬜ **M5** 自我进化（实验性）

完整里程碑与验收标准见 [docs/PRD.md](docs/PRD.md) §7。M2.9（经验记忆）已决定不做（2026-10）。

## 构建

```bash
go build ./...   # 编译
go test ./...    # 测试（沙箱 / shell 类测试需允许 Seatbelt 授权的环境）
```

## 许可证

[MIT](LICENSE)

(End of file)
