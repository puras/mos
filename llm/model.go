// Package llm 提供统一的 LLM 接入抽象，支持多协议适配器（OpenAI 兼容 / Anthropic 等）。
package llm

import (
	"context"
	"encoding/json"
	"errors"
)

// Capability 表示协议能力位标志。
type Capability uint32

const (
	// CapFunctionCalling 支持函数调用（工具）。
	CapFunctionCalling Capability = 1 << iota
	// CapStreaming 支持流式输出。
	CapStreaming
	// CapStructuredOutput 支持结构化输出（response_format）。
	CapStructuredOutput
	// CapMultimodal 支持多模态输入（图片/音频内容块）。
	CapMultimodal
	// CapReasoning 支持推理模型参数（reasoning_effort）与推理 token 统计。
	CapReasoning
)

// Role 表示消息角色。
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// ToolCall 表示模型请求调用某个工具。
type ToolCall struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Args string `json:"args"` // JSON 编码的参数
}

// ContentPart 表示消息中的一个内容块，支持多模态输入（文本/图片/音频/文件）。
// 与 Message.Content 的关系：Content 是纯文本快捷方式；当 ContentParts 非空时，
// 适配器应优先将其展开为协议的多模态格式。
type ContentPart struct {
	// Type 是内容块类型：text | image | audio | file。
	Type string `json:"type"`
	// Text 是 text 类型块的文本内容。
	Text string `json:"text,omitempty"`
	// URL 是 image/audio 类型块的远程地址。
	URL string `json:"url,omitempty"`
	// Data 是 image/audio 类型块的 base64 数据。
	Data string `json:"data,omitempty"`
	// MIME 是 image/audio 类型块的媒体类型（如 image/png、audio/mpeg）。
	MIME string `json:"mime_type,omitempty"`
}

// Message 是对话中的一条消息。
type Message struct {
	Role         Role          `json:"role"`
	Content      string        `json:"content,omitempty"`
	ContentParts []ContentPart `json:"content_parts,omitempty"` // 多模态内容块，优先于 Content
	ToolCalls    []ToolCall    `json:"tool_calls,omitempty"`    // 仅 assistant 消息
	ToolCallID   string        `json:"tool_call_id,omitempty"`  // 仅 tool 消息，关联 ToolCalls 中的 ID
	Name         string        `json:"name,omitempty"`          // 仅 tool 消息，工具名
	// ReasoningContent 是推理内容（思维链，DeepSeek/Qwen 等厂商扩展）。
	// 仅 assistant 消息；thinking 模式多轮对话须原样回传，否则服务端报错。
	ReasoningContent string `json:"reasoning_content,omitempty"`
}

// Tool 描述一个可供模型调用的函数。
type Tool struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Parameters  any    `json:"parameters"` // JSON Schema 对象（map[string]any 或结构体）
}

// EstimateToolTokens 估算**工具声明**的 token 数（名字 + 描述 + JSON schema）。
//
// 为什么要有：工具声明**每轮都随请求重发**，它占着上下文；但会话侧的
// 上下文估算（session.ContextTokens）只算对话投影，不算声明——于是按那个
// 口径定的压缩触发线，比真实请求窄 1–3k token（实测 mos-web 装 7 个内置
// 工具 ≈ 1228 token；装上 shell / grant_access / ask_user 更多）。而 reserve
// 本来是要给「工具声明 + 响应」留的，声明把其中一块吃掉了。
//
// 口径与 session.EstimateTokens 同款（chars/4，保守高估）：schema 是
// JSON/英文，chars/4 相当贴。
func EstimateToolTokens(defs []Tool) int {
	n := 0
	for _, d := range defs {
		n += len(d.Name) + len(d.Description)
		if b, err := json.Marshal(d.Parameters); err == nil {
			n += len(b)
		}
	}
	if n == 0 {
		return 0
	}
	return (n + 3) / 4
}

// Usage 表示一次请求的 token 用量。
//
// **口径提醒**：PromptTokens 是**协议原始值**——OpenAI/Gemini 的 prompt 含
// 缓存命中，Anthropic 的 input_tokens 不含。跨协议比较请用 FreshInputTokens
// （去缓存后的计费输入，各协议同口径）。
type Usage struct {
	// PromptTokens 是协议原始的输入 token（含不含缓存随协议而定，见上）。
	PromptTokens int `json:"prompt_tokens"`
	// FreshInputTokens 是**去缓存命中后**的输入 token（计费口径，跨协议可比）。
	// 0 且 PromptTokens > 0 表示该提供商未提供此口径——此时按 PromptTokens 用。
	FreshInputTokens int `json:"fresh_input_tokens,omitempty"`
	// CompletionTokens 是输出 token 数。
	CompletionTokens int `json:"completion_tokens"`
	// TotalTokens 是本次调用的总 token（Anthropic 口径含缓存；OpenAI/Gemini
	// 透传上游值）。
	TotalTokens int `json:"total_tokens"`
	// Details 是提供商返回的细分明细（缓存命中/写入、推理 token 等），缺失时为零值。
	Details UsageDetails `json:"details,omitempty"`
}

// FreshInput 返回去缓存后的输入 token（未提供该口径时退回 PromptTokens）。
func (u Usage) FreshInput() int {
	if u.FreshInputTokens > 0 {
		return u.FreshInputTokens
	}
	return u.PromptTokens
}

// CacheHitRatio 是**缓存命中率**（自算指标，提供商不直接给）：
// cache_read / (新鲜输入 + cache_read)。
//
// 分母用去缓存口径的输入：Anthropic 的 input_tokens 本就不含缓存命中，
// OpenAI/Gemini 的 prompt 含——不统一口径，同一个百分比在两个协议下含义
// 不同。缓存写入（cache_write）不算命中，不进分母。
//
// 无输入时返回 0。
func (u Usage) CacheHitRatio() float64 {
	den := u.FreshInput() + u.Details.Input.CacheRead
	if den <= 0 {
		return 0
	}
	return float64(u.Details.Input.CacheRead) / float64(den)
}

// MarshalJSON 省略空的 details。
//
// **omitempty 对结构体无效**（encoding/json 只对基本类型/切片/映射判空），
// 否则每条 usage 都会拖一个空壳 {"details":{"input":{},"output":{}}}——
// 那是噪声，不是信息。
func (u Usage) MarshalJSON() ([]byte, error) {
	type usageNoMethod Usage // 去掉方法，避免递归
	aux := struct {
		usageNoMethod
		Details *UsageDetails `json:"details,omitempty"`
	}{usageNoMethod: usageNoMethod(u)}
	if u.Details != (UsageDetails{}) {
		aux.Details = &u.Details
	}
	return json.Marshal(aux)
}

// UsageDetails 是 token 用量的细分明细。
type UsageDetails struct {
	Input  InputTokenDetails  `json:"input,omitempty"`
	Output OutputTokenDetails `json:"output,omitempty"`
}

// MarshalJSON 省略空的 input / output（道理同 Usage.MarshalJSON）。
func (d UsageDetails) MarshalJSON() ([]byte, error) {
	type detailsNoMethod UsageDetails
	aux := struct {
		detailsNoMethod
		Input  *InputTokenDetails  `json:"input,omitempty"`
		Output *OutputTokenDetails `json:"output,omitempty"`
	}{detailsNoMethod: detailsNoMethod(d)}
	if d.Input != (InputTokenDetails{}) {
		aux.Input = &d.Input
	}
	if d.Output != (OutputTokenDetails{}) {
		aux.Output = &d.Output
	}
	return json.Marshal(aux)
}

// InputTokenDetails 是输入侧 token 明细。
type InputTokenDetails struct {
	// CacheRead 是命中缓存的输入 token 数（缓存命中）。
	CacheRead int `json:"cache_read,omitempty"`
	// CacheWrite 是新写入缓存的输入 token 数（缓存未命中，创建缓存）。
	CacheWrite int `json:"cache_write,omitempty"`
	// Audio 是音频输入 token 数。
	Audio int `json:"audio,omitempty"`
}

// OutputTokenDetails 是输出侧 token 明细。
type OutputTokenDetails struct {
	// Reasoning 是推理（思维链）token 数，不直接出现在模型输出中。
	Reasoning int `json:"reasoning,omitempty"`
	// Audio 是音频输出 token 数。
	Audio int `json:"audio,omitempty"`
}

// ResponseFormat 指定模型输出的期望格式（结构化输出）。
type ResponseFormat struct {
	// Type 是格式类型：json_schema | json_object | text。
	Type string `json:"type"`
	// Name 是 json_schema 模式的名称。
	Name string `json:"name,omitempty"`
	// Schema 是 json_schema 模式定义（JSON Schema 对象或结构体）。
	Schema any `json:"schema,omitempty"`
}

// Request 是一次对话请求。
type Request struct {
	Messages    []Message `json:"messages"`
	Tools       []Tool    `json:"tools,omitempty"`
	Temperature *float64  `json:"temperature,omitempty"`
	MaxTokens   *int      `json:"max_tokens,omitempty"`
	// ResponseFormat 请求结构化输出；不支持该能力的协议应忽略。
	ResponseFormat *ResponseFormat `json:"response_format,omitempty"`
	// Modalities 期望的输出模态（如 text、audio、image），空表示协议默认。
	Modalities []string `json:"modalities,omitempty"`
	// ReasoningEffort 推理模型的思考投入（low | medium | high），仅支持推理能力的协议生效。
	ReasoningEffort *string `json:"reasoning_effort,omitempty"`
}

// Response 是对话响应。
type Response struct {
	Message Message `json:"message"`
	Usage   Usage   `json:"usage"`
	// FinishReason 是模型停止原因（openai: stop/length/tool_calls；anthropic: end_turn/max_tokens/tool_use；
	// gemini: STOP/MAX_TOKENS/... 已转小写）。length/max_tokens 表示输出被截断，
	// 循环层据此对未执行完的工具调用做 fail-closed 处理（见 agent/driver/react.ReActDriver）。
	FinishReason string `json:"finish_reason,omitempty"`
}

// StreamChunk 是流式输出的增量块。
type StreamChunk struct {
	Delta        string // 增量文本
	Reasoning    string // 推理内容增量（思维链，DeepSeek 等厂商扩展）
	ToolCall     *ToolCall
	FinishReason string
}

// ChatModel 是统一的聊天模型抽象（模型对象）。
// 仅包含对话能力（Chat/ChatStream）；后续其他能力（如 Embedding/Image）
// 以并列接口（EmbeddingModel 等）扩展，需要全能力时再组合。
type ChatModel interface {
	// Chat 发起一次非流式对话。
	Chat(ctx context.Context, req *Request) (*Response, error)
	// ChatStream 发起流式对话，增量块通过 emit 推送；emit 返回 error 可中断输出。
	// 返回值为聚合后的完整响应。
	ChatStream(ctx context.Context, req *Request, emit func(StreamChunk) error) (*Response, error)
	// Capabilities 返回模型支持的能力位。
	Capabilities() Capability
}

// HasCapability 判断能力位是否包含指定能力。
func (c Capability) HasCapability(cap Capability) bool {
	return c&cap != 0
}

// ErrUnsupported 表示协议不支持所请求的能力。
var ErrUnsupported = errors.New("llm: capability not supported")
