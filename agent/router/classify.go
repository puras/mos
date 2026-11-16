package router

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/puras/mos/llm"
)

// Classifier 是意图分类器：把这一轮的输入判给某个成员名。
//
// 契约是**fail-open on routing**：返回未声明的名字、空串或 error 都不阻塞
// 路由——路由有确定性的 fallback，分类只是「规则没覆盖时的兜底」。但失败
// 原因会进决策的 Detail（日志里查得到），不静默。
//
// history 是会话历史（只读）：只按当前输入分类的实现可以忽略它；传进来是
// 为了让需要上下文才能判断的实现（如「用户说的是继续上一个任务」）有据可依。
type Classifier interface {
	Classify(ctx context.Context, input string, history []llm.Message) (string, error)
}

// LLMClassifier 用模型做意图分类：把成员表（名字 + 角色 + 一句话职责）喂给
// 模型，要求它只输出 JSON `{"route":"<成员名>"}`。
//
// 提示词在装配期渲染一次、逐字节固定（prompt cache）；每轮只把输入追加成
// 一条 user 消息——路由不该因为会话变长而越来越贵。
type LLMClassifier struct {
	model llm.ChatModel
	// names 是合法成员名集合（用于解析期校验，防止拼写漂移）。
	names map[string]bool
	// prompt 是固定的成员表说明（装配期渲染）。
	prompt string
}

// NewLLMClassifier 创建 LLM 分类器。
//
// 装配期校验（同时在 `New` 之前调用它，非法配置在装配期报错而不是等第一轮
// 路由时表现为「永远 fallback」）。
func NewLLMClassifier(model llm.ChatModel, members []Member) (*LLMClassifier, error) {
	if model == nil {
		return nil, fmt.Errorf("router: 分类器缺少模型")
	}
	if len(members) == 0 {
		return nil, fmt.Errorf("router: 分类器至少需要一个成员")
	}
	names := make(map[string]bool, len(members))
	var b strings.Builder
	b.WriteString("你是任务路由分类器。根据用户这一轮的任务，从下列成员里选**一个**最合适的。\n\n成员：\n")
	for _, m := range members {
		name := strings.TrimSpace(m.Name)
		if name == "" {
			return nil, fmt.Errorf("router: 分类器拿到的成员表里有空名字")
		}
		names[name] = true
		b.WriteString("- ")
		b.WriteString(name)
		if m.Role != "" {
			b.WriteString("（")
			b.WriteString(string(m.Role))
			b.WriteString("）")
		}
		if desc := strings.TrimSpace(m.Description); desc != "" {
			b.WriteString("：")
			b.WriteString(desc)
		}
		b.WriteString("\n")
	}
	b.WriteString("\n只输出 JSON，不要解释，不要代码围栏：{\"route\":\"<成员名>\"}\n")
	return &LLMClassifier{model: model, names: names, prompt: b.String()}, nil
}

// Classify 实现 Classifier。
func (c *LLMClassifier) Classify(ctx context.Context, input string, _ []llm.Message) (string, error) {
	if c == nil || c.model == nil {
		return "", fmt.Errorf("router: 分类器没有模型")
	}
	temperature := 0.0
	maxTokens := 64
	resp, err := c.model.Chat(ctx, &llm.Request{
		Messages: []llm.Message{
			{Role: llm.RoleSystem, Content: c.prompt},
			{Role: llm.RoleUser, Content: strings.TrimSpace(input)},
		},
		Temperature: &temperature,
		MaxTokens:   &maxTokens,
	})
	if err != nil {
		return "", fmt.Errorf("router: 分类请求失败: %w", err)
	}
	if resp == nil {
		return "", fmt.Errorf("router: 分类请求返回空响应")
	}
	// 解析不出名字不是错误：模型偶尔会加解释，路由层走 fallback 更稳。
	name := parseRoute(resp.Message.Content)
	if name == "" || !c.names[name] {
		return "", nil
	}
	return name, nil
}

// parseRoute 从模型输出里抠出成员名，逐级放宽：
//
//  1. 直接按 JSON 解析；
//  2. 剥掉 ```json / ``` 围栏后再解析；
//  3. 取第一个 `{` 到最后一个 `}` 之间的片段再解析（模型前后加了客套话）。
//
// 三级都失败返回空串（路由层按「分类器未给出可识别成员」回落 fallback）。
func parseRoute(raw string) string {
	for _, candidate := range routeCandidates(raw) {
		var got struct {
			Route string `json:"route"`
		}
		if err := json.Unmarshal([]byte(candidate), &got); err != nil {
			continue
		}
		if name := strings.TrimSpace(got.Route); name != "" {
			return name
		}
	}
	return ""
}

// routeCandidates 按放宽顺序给出待解析片段（去重、去空）。
func routeCandidates(raw string) []string {
	text := strings.TrimSpace(raw)
	if text == "" {
		return nil
	}
	out := []string{text}
	if stripped := stripFence(text); stripped != "" && stripped != text {
		out = append(out, stripped)
	}
	if obj := braceSpan(strippedOr(text)); obj != "" {
		for _, existing := range out {
			if existing == obj {
				return out
			}
		}
		out = append(out, obj)
	}
	return out
}

// strippedOr 优先返回去围栏后的文本（没有围栏就用原文）。
func strippedOr(text string) string {
	if s := stripFence(text); s != "" {
		return s
	}
	return text
}

// stripFence 剥掉 markdown 代码围栏（```json … ``` / ``` … ```）。
func stripFence(text string) string {
	if !strings.HasPrefix(text, "```") {
		return ""
	}
	body := strings.TrimPrefix(text, "```")
	// 去掉语言标记那一行（json / JSON / 空）。
	if i := strings.IndexByte(body, '\n'); i >= 0 {
		body = body[i+1:]
	} else {
		return ""
	}
	if i := strings.LastIndex(body, "```"); i >= 0 {
		body = body[:i]
	}
	return strings.TrimSpace(body)
}

// braceSpan 取首个 `{` 到末个 `}` 之间的片段（未找到返回空串）。
func braceSpan(text string) string {
	start := strings.IndexByte(text, '{')
	end := strings.LastIndexByte(text, '}')
	if start < 0 || end <= start {
		return ""
	}
	return strings.TrimSpace(text[start : end+1])
}