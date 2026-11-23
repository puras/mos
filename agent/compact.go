package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/puras/mos/llm"
	"github.com/puras/mos/session"
)

// Compactor 是上下文压缩器（PI 的 compaction 契约对位）：
//
//	超预算（ShouldCompact）→ 定切割点（Plan）→ 模型生成摘要（Summarize）
//	→ 调用方把摘要作为 compaction 事件落会话日志 → 投影遮蔽旧历史。
//
// 切割点永不落在 tool 结果上（与调用方成对——三家共识的不变式）；
// 摘要由**模型**按结构化清单生成（Goal/Progress/Key Decisions/Next Steps），
// 迭代压缩时把旧摘要作为 previous-summary 传回让它更新而非重写。
type Compactor interface {
	// ShouldCompact 报告给定上下文规模是否超过预算。
	ShouldCompact(contextTokens int) bool
	// Plan 在投影视图上定切割方案：Cut 是保留段首条消息在 view 中的下标
	//（其 Seq 即压缩事件的 FirstKeptSeq），Previous 是被折叠的旧摘要文本
	//（无则空）。ok=false 表示无需或无法压缩（未超预算 / 无可摘要段）。
	Plan(view []session.SeqMessage, contextTokens int) (plan CutPlan, ok bool)
	// Summarize 把被压缩的消息序列写成结构化摘要；previous 非空时走
	// "更新既有摘要"提示词（PI 的 UPDATE_SUMMARIZATION 路径）。
	// usage 是这次摘要调用的用量（随压缩事件落日志、计入会话总量）。
	Summarize(ctx context.Context, msgs []llm.Message, previous string) (text string, usage llm.Usage, err error)
}

// CutPlan 是一次压缩切割方案。
type CutPlan struct {
	// Cut 是保留段首条消息在 view 中的下标（view[Cut:] 保留）。
	Cut int
	// Previous 是 view[:Cut] 中检出的旧摘要文本（迭代压缩的上下文）。
	Previous string
}

// LLMCompactor 是基于模型调用的默认压缩器（PI compaction.ts 的移植）。
type LLMCompactor struct {
	model llm.ChatModel
	cfg   CompactorConfig
}

// CompactorConfig 是 LLMCompactor 的配置（零值字段取 PI 的默认值）。
type CompactorConfig struct {
	// ContextWindow 是模型的上下文窗口（token）。<=0 时取默认值
	// DefaultContextWindow（128K）：现代模型普遍 ≥128K，宁早勿溢出；
	// 知道确切窗口时显式配置（小窗口模型必须配，否则会在溢出后才触发）。
	// 要完全关闭压缩，不装配 Compactor（nil），而不是把窗口设为 0。
	ContextWindow int
	// ReserveTokens 是为模型响应预留的空间（默认 16384，PI 同款）：
	// 超过 contextWindow-reserveTokens 即触发压缩。
	ReserveTokens int
	// KeepRecentTokens 是压缩后保留的近期上下文预算（默认 20000，PI 同款）：
	// 切割点从尾部往前按 token 估算累计到该值为止。
	KeepRecentTokens int
	// MaxToolResultChars 是序列化被压缩历史时单条工具结果的截断长度
	//（默认 2000，PI 的 TOOL_RESULT_MAX_CHARS）：摘要不需要全文。
	MaxToolResultChars int
	// MaxSummaryChars 是**摘要正文**的字符上限（<=0 取 DefaultMaxSummaryChars）。
	//
	// 为什么必须有上限：迭代压缩把旧摘要作为 previous-summary 传回让模型
	// 「更新」，而模型的自然倾向是**保留全部旧内容再追加新的**——摘要于是
	// 一轮轮变大（实测同一会话 16 次压缩：4.9k → 33.5k token）。摘要越大：
	// ① 每次压缩的生成时间线性变长（4.9k token ≈ 30s，33.5k ≈ 83s）；
	// ② 压缩后的上下文「地板」抬高（摘要 + 保留段），离触发线更近 → 压缩
	// 更频繁 → 摘要更大，形成正反馈。
	//
	// 上限是**硬约束**：超了先砍清单里最旧的条目，再砍字符（见 limitSummary）。
	// 提示词里也会写明长度要求（让模型自己收着写），这里是兜底。
	MaxSummaryChars int
	// SummaryTimeout 是**摘要调用**自己的超时（0 = DefaultSummaryTimeout
	//（3m）；**负数 = 不限**，留给自担挂住风险的宿主）。
	//
	// 为什么必须有：宿主的轮次 ctx 通常只有 cancel、没有 deadline
	//（例：`context.WithCancel(context.Background())`）。网关半开（上游挂起）
	// 时摘要请求会永远等下去，`driver.Run` 不返回，宿主拿不到 turn/end，
	// 界面只能显示"正在处理"——用户分不清是模型在思考、在限流重试，
	// 还是连接已经死了。摘要是**非流式、短、可重复**的调用，自带超时才能
	// 让这一轮**确定性地收尾**。
	//
	// 用 ctx 超时而不是 http.Client.Timeout：后者管整个 body，会把主对话的
	// 长流式回答一起砍掉；这里只包住摘要这一次调用，与宿主显式配置的
	// http_timeout 相互独立（ctx 超时在内层，先到先算）。
	SummaryTimeout time.Duration
}

// PI 的默认值（compaction.ts 的 DEFAULT_COMPACTION_SETTINGS）。
const (
	DefaultReserveTokens      = 16384
	DefaultKeepRecentTokens   = 20000
	DefaultMaxToolResultChars = 2000
)

// DefaultMaxSummaryChars 是摘要正文的默认字符上限（8000 字符 ≈ 2k token）。
//
// 取值理由：摘要要装下的是「目标 / 约束 / 关键决定 / 下一步 / 关键路径」——
// 2k token 足够；再大只是把被压缩的历史换个形式再存一遍。
// 现场（mos-web 实测）：不设上限时同一会话的摘要从 4.9k token 一路涨到
// 33.5k token，单次压缩耗时从 30s 涨到 83s，且压缩后的上下文地板从 35k
// 抬到 60k（离触发线更近 → 压缩更频繁）。
const DefaultMaxSummaryChars = 8000

// DefaultContextWindow 是上下文窗口的默认值（128K）：现代模型普遍 ≥128K，
// 在窗口−预留处触发宁早勿溢出；确切窗口更小的模型必须显式配置，
// 更大的配了也只在更晚才压（不损失正确性，只省了不必要的压缩）。
const DefaultContextWindow = 128 * 1024

// DefaultSummaryTimeout 是摘要调用的默认超时（3 分钟）。
//
// 取 3m 的理由：摘要是**非流式、短、可重复**的调用——正常几十秒内完成；
// 3 分钟足够覆盖慢网关与重试，又不至于让用户面对"整轮挂住"而毫无提示。
// 上游确实更慢时宿主可调大（CompactorConfig.SummaryTimeout），或置负数不限。
const DefaultSummaryTimeout = 3 * time.Minute

// NewLLMCompactor 创建默认压缩器。model 为 nil 时 Summarize 报错（fail-closed）。
// ContextWindow <=0 时取 DefaultContextWindow（128K）。
// SummaryTimeout == 0 时取 DefaultSummaryTimeout（3m）；**负数 = 不限**。
func NewLLMCompactor(model llm.ChatModel, cfg CompactorConfig) *LLMCompactor {
	if cfg.ReserveTokens <= 0 {
		cfg.ReserveTokens = DefaultReserveTokens
	}
	if cfg.KeepRecentTokens <= 0 {
		cfg.KeepRecentTokens = DefaultKeepRecentTokens
	}
	if cfg.MaxToolResultChars <= 0 {
		cfg.MaxToolResultChars = DefaultMaxToolResultChars
	}
	if cfg.MaxSummaryChars <= 0 {
		cfg.MaxSummaryChars = DefaultMaxSummaryChars
	}
	if cfg.ContextWindow <= 0 {
		cfg.ContextWindow = DefaultContextWindow
	}
	// 摘要超时：0 = 默认（3m）；**负数 = 不限**（宿主显式说"别掐"）。
	if cfg.SummaryTimeout == 0 {
		cfg.SummaryTimeout = DefaultSummaryTimeout
	}
	return &LLMCompactor{model: model, cfg: cfg}
}

// ShouldCompact 实现 Compactor：contextTokens > contextWindow - reserveTokens
// （PI 的 shouldCompact）。
func (c *LLMCompactor) ShouldCompact(contextTokens int) bool {
	if c == nil {
		return false
	}
	return contextTokens > c.cfg.ContextWindow-c.cfg.ReserveTokens
}

// Plan 实现 Compactor：PI 的 findCutPoint 移植。
//
// 从尾部往前按 chars/4 估算累计消息 token，累计到 KeepRecentTokens 为止；
// 切割点取**该位置之后最近的合法切割点**（user / assistant 消息——绝不
// 是 tool 结果，否则保留段开头就是孤儿回执，投影对服务商非法）。走完全程
// 都没超预算、或切割点落在开头（没有可摘要段）时返回 ok=false。
func (c *LLMCompactor) Plan(view []session.SeqMessage, _ int) (CutPlan, bool) {
	if len(view) == 0 {
		return CutPlan{}, false
	}
	// 合法切割点：user / assistant 消息的下标（0 除外——那是无可摘要段）。
	valid := make([]int, 0, len(view))
	for i, sm := range view {
		if i > 0 && (sm.Message.Role == llm.RoleUser || sm.Message.Role == llm.RoleAssistant) {
			valid = append(valid, i)
		}
	}
	if len(valid) == 0 {
		return CutPlan{}, false
	}

	accumulated := 0
	cut := -1
	for i := len(view) - 1; i >= 0; i-- {
		tokens := estimateMessageTokens(view[i].Message)
		if tokens == 0 {
			continue
		}
		accumulated += tokens
		if accumulated >= c.cfg.KeepRecentTokens {
			// 取该位置之后最近的合法切割点（保留段多一点没事，
			// 少一点就会把成对的历史切散）。
			for _, v := range valid {
				if v >= i {
					cut = v
					break
				}
			}
			if cut < 0 {
				cut = valid[len(valid)-1]
			}
			break
		}
	}
	if cut <= 0 {
		return CutPlan{}, false // 没攒到预算 / 无可摘要段
	}
	// 检出旧摘要（迭代压缩的 previous-summary，PI 同款）。
	previous := ""
	for _, sm := range view[:cut] {
		if sm.Message.Role == llm.RoleUser && strings.HasPrefix(sm.Message.Content, session.CompactionSummaryPrefix) {
			previous = strings.TrimPrefix(strings.TrimPrefix(sm.Message.Content, session.CompactionSummaryPrefix), "\n")
			break
		}
	}
	return CutPlan{Cut: cut, Previous: previous}, true
}

// Summarize 实现 Compactor：PI 的 generateSummaryWithUsage 移植——
// 序列化被压缩历史（工具结果截到 MaxToolResultChars、思维链省略），包进
// <conversation> 标签，有旧摘要时附 <previous-summary> 并换用"更新"提示词；
// 模型若试图调用工具则直接报错（摘要是纯文本产出）。
//
// 摘要调用**自带超时**（CompactorConfig.SummaryTimeout，默认 3m）：宿主的
// 轮次 ctx 往往只有 cancel 没有 deadline，网关半开时不能让它永远挂着。
// 超时以明确的错误文案收尾（"摘要调用超时（… 内没有响应…）"），宿主一眼
// 能分辨"上游挂了"与"用户点了停止"。
func (c *LLMCompactor) Summarize(ctx context.Context, msgs []llm.Message, previous string) (string, llm.Usage, error) {
	if c == nil || c.model == nil {
		return "", llm.Usage{}, fmt.Errorf("compactor: 未装配模型（fail-closed）")
	}

	var b strings.Builder
	b.WriteString("<conversation>\n")
	b.WriteString(serializeConversation(msgs, c.cfg.MaxToolResultChars))
	b.WriteString("\n</conversation>\n\n")
	prompt := summarizationPrompt
	if previous != "" {
		b.WriteString("<previous-summary>\n" + previous + "\n</previous-summary>\n\n")
		prompt = updateSummarizationPrompt
	}
	b.WriteString(prompt)
	// 长度要求随配置走（上限可调）：写进提示词让模型自己收着写，
	// limitSummary 只是兜底（硬裁会砍得参差不齐）。
	if instr := summaryLengthInstruction(c.cfg.MaxSummaryChars); instr != "" {
		b.WriteString("\n\n" + instr)
	}

	// 摘要调用自带超时：只包住这一次调用（主对话的流式回答不受影响），
	// 与宿主显式配置的 http_timeout 相互独立（ctx 超时在内层，先到先算）。
	parent := ctx
	timeout := c.cfg.SummaryTimeout
	callCtx := ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		callCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	resp, err := c.model.Chat(callCtx, &llm.Request{Messages: []llm.Message{
		{Role: llm.RoleSystem, Content: summarizationSystemPrompt},
		{Role: llm.RoleUser, Content: b.String()},
	}})
	if err != nil {
		// 超时要说清"是什么超时、可能是什么原因"：宿主日志里一眼能分辨，
		// 不用再从裸的 context canceled 反推是谁掐的。
		//
		// 只有**我们自己**的 deadline 生效时才报超时（调用方 ctx 取消 /
		// 调用方自带 deadline 过期都走"失败"分支——那是宿主的决定，不是超时）。
		if timeout > 0 && errors.Is(err, context.DeadlineExceeded) && parent.Err() == nil {
			return "", llm.Usage{}, fmt.Errorf(
				"compactor: 摘要调用超时（%s 内没有响应，可能是上游限流或网关挂起）: %w", timeout, err)
		}
		return "", llm.Usage{}, fmt.Errorf("compactor: 摘要调用失败: %w", err)
	}
	if len(resp.Message.ToolCalls) > 0 {
		return "", llm.Usage{}, fmt.Errorf("compactor: 摘要调用试图调用工具（摘要只能是文本）")
	}
	// 长度上限（兜底）：模型没收住时裁到上限内，并**写明裁过**——
	// 被裁掉的事实不该被当成「本来就没有」。
	text, trimmed := limitSummary(resp.Message.Content, c.cfg.MaxSummaryChars)
	if trimmed {
		text = strings.TrimRight(text, "\n") + "\n"
	}
	return text, resp.Usage, nil
}

// estimateMessageTokens 估算单条消息的 token（chars/4，PI 的 estimateTokens
// 同款启发式；工具调用按 名字+参数 计）。
func estimateMessageTokens(m llm.Message) int {
	n := len(m.Content) + len(m.ReasoningContent)
	for _, tc := range m.ToolCalls {
		n += len(tc.Name) + len(tc.Args)
	}
	return (n + 3) / 4
}

// extractSummary 已内联进 Plan（检出旧摘要即从序列化输入中排除——它作为
// previous-summary 单独传给模型，PI：迭代压缩不把旧摘要当普通对话序列化）。

// serializeConversation 把消息序列序列化为纯文本（PI 的 serializeConversation
// 同构）：模型据此知道这是要总结的记录，不是要续写的对话。
//
//	[User]: …
//	[Assistant]: …
//	[Assistant tool calls]: read(path="a.go"); …
//	[Tool result]: …（超长截到 maxChars）
//
// 思维链一律省略：被压缩的历史里，思维链通常已不在模型的活跃上下文中，
// 带上只会让摘要请求比它要总结的上下文还大。
func serializeConversation(msgs []llm.Message, maxChars int) string {
	parts := make([]string, 0, len(msgs))
	for _, m := range msgs {
		switch m.Role {
		case llm.RoleUser:
			if m.Content != "" {
				parts = append(parts, "[User]: "+m.Content)
			}
		case llm.RoleAssistant:
			if m.Content != "" {
				parts = append(parts, "[Assistant]: "+m.Content)
			}
			if len(m.ToolCalls) > 0 {
				calls := make([]string, 0, len(m.ToolCalls))
				for _, tc := range m.ToolCalls {
					calls = append(calls, tc.Name+"("+string(tc.Args)+")")
				}
				parts = append(parts, "[Assistant tool calls]: "+strings.Join(calls, "; "))
			}
		case llm.RoleTool:
			if m.Content != "" {
				parts = append(parts, "[Tool result]: "+truncateForSummary(m.Content, maxChars))
			}
		}
	}
	return strings.Join(parts, "\n\n")
}

// truncateForSummary 按 rune 截断并标注省略量（PI 的 truncateForSummary 同款）。
func truncateForSummary(s string, maxChars int) string {
	r := []rune(s)
	if len(r) <= maxChars {
		return s
	}
	return string(r[:maxChars]) + fmt.Sprintf("…[%d chars truncated]", len(r)-maxChars)
}

// 提示词移植自 PI 的 compaction.ts（SUMMARIZATION_SYSTEM_PROMPT /
// SUMMARIZATION_PROMPT / UPDATE_SUMMARIZATION_PROMPT）：结构化清单保证摘要
// 可吊点检索，"Preserve exact file paths..." 守住细节。
//
// **与 PI 的差异（有意为之）**：PI 的 UPDATE 提示词写的是
// "PRESERVE all existing information from the previous summary"——那是**只增不减**
// 的指令，迭代压缩时摘要一轮轮变大（实测 4.9k → 33.5k token），进而抬高
// 压缩后的上下文地板、让压缩更频繁（正反馈）。这里改成「重写、只留仍然
// 有效的内容」，并给每个清单条目数上限；长度另有硬上限兜底
// （CompactorConfig.MaxSummaryChars）。
const summarizationSystemPrompt = `You are a context summarization assistant. Your task is to read a conversation between a user and an AI assistant, then produce a structured summary following the exact format specified.

Do NOT continue the conversation. Do NOT respond to any questions in the conversation. ONLY output the structured summary.`

const summarizationPrompt = `The messages above are a conversation to summarize. Create a structured context checkpoint summary that another LLM will use to continue the work.

Use this EXACT format:

## Goal
[What is the user trying to accomplish? Can be multiple items if the session covers different tasks.]

## Constraints & Preferences
- [Any constraints, preferences, or requirements mentioned by user]
- [Or "(none)" if none were mentioned]

## Progress
### Done
- [x] [Completed tasks/changes — at most 8 items, keep only the ones that still matter]

### In Progress
- [ ] [Current work — at most 6 items]

### Blocked
- [Issues preventing progress, if any]

## Key Decisions
- **[Decision]**: [Brief rationale — at most 10 items]

## Next Steps
1. [Ordered list of what should happen next — at most 8 items]

## Critical Context
- [Any data, examples, or references needed to continue — at most 10 items]
- [Or "(none)" if not applicable]

Keep each section concise. Preserve exact file paths, function names, and error messages. Never exceed the length limit given below.`

const updateSummarizationPrompt = `The messages above are a conversation to summarize, and there is also an existing summary from a previous compaction. Produce an UPDATED summary that stands on its own — it replaces the previous summary, it does not extend it. RULES:
- REWRITE, do not append: the result is a fresh summary, never "the previous summary plus new lines"
- KEEP only what still matters for the work that is left: drop conclusions that have been superseded, and drop details that are already visible in the recent messages
- ONE fact, ONE place: never repeat the same fact across sections
- When the previous summary contradicts the new messages, the new messages win
- UPDATE the Progress section: move items from "In Progress" to "Done" when completed, and drop items that are no longer relevant
- Cap every list: "### Done" at most 8 items, "### In Progress" at most 6, "## Key Decisions" at most 10, "## Next Steps" at most 8, "## Critical Context" at most 10
- PRESERVE exact file paths, function names, and error messages

Use this EXACT format:

## Goal
[Keep existing goals, add new ones if the task expanded]

## Constraints & Preferences
- [Keep existing, add new ones discovered]

## Progress
### Done
- [x] [Most recent completed items only — at most 8]

### In Progress
- [ ] [Current work — at most 6]

### Blocked
- [Issues preventing progress, if any]

## Key Decisions
- **[Decision]**: [Brief rationale — at most 10, decisions that still constrain future work]

## Next Steps
1. [Ordered list of what should happen next — at most 8]

## Critical Context
- [Data, examples, or references needed to continue — at most 10]
- [Or "(none)" if not applicable]`
