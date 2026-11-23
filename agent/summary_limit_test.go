package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/puras/mos/llm"
)

// 摘要长度上限：迭代压缩膨胀的兜底。
//
// 现场（mos-web 实测）：同一会话 16 次压缩，摘要从 4.9k token 一路涨到
// 33.5k token——单次压缩越来越贵，压缩后的上下文地板也越来越高。

// 模型不收着写时：摘要被裁到上限内，并**写明裁过**。
func TestSummarizeTrimsOverlongSummary(t *testing.T) {
	m := &fakeModel{text: "## Goal\n" + strings.Repeat("很长的内容", 5000)}
	c := NewLLMCompactor(m, CompactorConfig{ContextWindow: 1000, MaxSummaryChars: 1000})
	text, _, err := c.Summarize(context.Background(), []llm.Message{u("x")}, "")
	if err != nil {
		t.Fatalf("Summarize: %v", err)
	}
	if n := len([]rune(text)); n > 1000 {
		t.Fatalf("摘要没被裁到上限内: %d 字符", n)
	}
	if !strings.Contains(text, "裁") {
		t.Fatalf("裁过要写明（被裁掉的事实不该被当成本来就没有）: %q", text[:min(len(text), 200)])
	}
}

// 上限之内：原样返回，不添任何标注。
func TestSummarizeKeepsShortSummary(t *testing.T) {
	m := &fakeModel{text: "## Goal\n做一件事"}
	c := NewLLMCompactor(m, CompactorConfig{ContextWindow: 1000, MaxSummaryChars: 1000})
	text, _, err := c.Summarize(context.Background(), []llm.Message{u("x")}, "")
	if err != nil {
		t.Fatalf("Summarize: %v", err)
	}
	if text != "## Goal\n做一件事" {
		t.Fatalf("不该动不该动的摘要: %q", text)
	}
}

// 清单限量：Done 列表只留最近几条（旧条目先砍——膨胀的主要来源）。
func TestLimitSummaryTrimsDoneList(t *testing.T) {
	var b strings.Builder
	b.WriteString("## Goal\n目标\n\n## Progress\n### Done\n")
	for i := 0; i < 40; i++ {
		b.WriteString("- [x] 第")
		b.WriteString(strings.Repeat("0", 1))
		b.WriteString(itoa(i))
		b.WriteString("件事\n")
	}
	b.WriteString("\n### In Progress\n- [ ] 在做的事\n\n## Next Steps\n1. 下一步\n")
	text := b.String()
	out, trimmed := limitSummary(text, 400)
	if !trimmed {
		t.Fatal("超长摘要应报裁过")
	}
	if n := len([]rune(out)); n > 400 {
		t.Fatalf("没裁到上限内: %d", n)
	}
	if strings.Contains(out, "第0件事") {
		t.Fatal("最旧的 Done 条目该被砍掉")
	}
	if !strings.Contains(out, "在做的事") {
		t.Fatal("In Progress 不该被砍")
	}
}

// 字符裁剪：头尾保留，中间标记省略（按行切，不切碎行）。
func TestLimitSummaryKeepsHeadAndTail(t *testing.T) {
	var b strings.Builder
	b.WriteString("## Goal\n把网关的用量口径改对\n\n## Progress\n### Done\n")
	for i := 0; i < 60; i++ {
		b.WriteString("- [x] 改完了第")
		b.WriteString(itoa(i))
		b.WriteString("处：")
		b.WriteString(strings.Repeat("细节", 40))
		b.WriteString("\n")
	}
	b.WriteString("\n## Next Steps\n1. 补一条用例\n2. 跑一遍全量测试\n")
	out, trimmed := limitSummary(b.String(), 500)
	if !trimmed {
		t.Fatal("超长摘要应报裁过")
	}
	if n := len([]rune(out)); n > 500 {
		t.Fatalf("没裁到上限内: %d", n)
	}
	if !strings.Contains(out, "## Goal") {
		t.Fatalf("头部该保留: %q", out[:min(len(out), 80)])
	}
	if !strings.Contains(out, "## Next Steps") {
		t.Fatalf("尾部该保留: %q", out[max(0, len(out)-120):])
	}
	if !strings.Contains(out, "裁剪") {
		t.Fatalf("中间裁剪要有标记（被裁掉的事实不该被当成本来就没有）: %q", out)
	}
}

// 提示词里带长度要求（模型自己收着写，硬裁只是兜底）。
func TestSummarizePromptCarriesLengthLimit(t *testing.T) {
	m := &fakeModel{text: "## Goal\nx"}
	c := NewLLMCompactor(m, CompactorConfig{ContextWindow: 100000, MaxSummaryChars: 4000})
	if _, _, err := c.Summarize(context.Background(), []llm.Message{u("x")}, ""); err != nil {
		t.Fatalf("Summarize: %v", err)
	}
	body := m.req.Messages[1].Content
	if !strings.Contains(body, "4000 characters") {
		t.Fatalf("提示词应带长度上限: %q", body[max(0, len(body)-300):])
	}
}

// itoa 是测试里用的小工具（避免为一个断言引入 strconv 的噪音）。
func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var buf [8]byte
	pos := len(buf)
	for i > 0 {
		pos--
		buf[pos] = byte('0' + i%10)
		i /= 10
	}
	return string(buf[pos:])
}
