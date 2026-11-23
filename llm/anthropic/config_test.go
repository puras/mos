package anthropic

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/puras/mos/llm"
)

// 宿主显式配置的推理投入档 → extended thinking（enabled + budget_tokens）。
//
// 「少想一点」是宿主能给推理模型的最有效的一档：实测单轮时延的 95% 是
// 思考生成时间。
func TestChatReasoningEffortFromConfig(t *testing.T) {
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn",
			"usage":{"input_tokens":10,"output_tokens":5}}`)
	}))
	defer srv.Close()
	p, err := New(llm.Config{"api_key": "k", "base_url": srv.URL, "model": "m", "reasoning_effort": "low"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := p.Chat(t.Context(), &llm.Request{Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}}); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if !strings.Contains(gotBody, `"thinking"`) {
		t.Fatalf("请求体该带 thinking:\n%s", gotBody)
	}
	var body struct {
		Thinking struct {
			Type         string `json:"type"`
			BudgetTokens int    `json:"budget_tokens"`
		} `json:"thinking"`
	}
	if err := json.Unmarshal([]byte(gotBody), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Thinking.Type != "enabled" {
		t.Fatalf("thinking 该启用: %+v", body.Thinking)
	}
	if body.Thinking.BudgetTokens <= 0 {
		t.Fatalf("budget_tokens 该为正: %+v", body.Thinking)
	}
}

// 配置写错要当场报错（fail-closed）。
func TestChatInvalidReasoningEffortFailsClosed(t *testing.T) {
	if _, err := New(llm.Config{"api_key": "k", "model": "m", "reasoning_effort": "extreme"}); err == nil {
		t.Fatal("非法 reasoning_effort 该报错")
	}
}
