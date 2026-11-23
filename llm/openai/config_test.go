package openai

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/puras/mos/llm"
)

// 宿主显式配置的输出上限与推理投入档：**之前这两个键被忽略**
// （宿主配了等于没配——mos-web 页面上的 maxTokens 对 openai 协议模型
// 就是死配置）。

// max_tokens 落到请求体里。
func TestChatMaxTokensFromConfig(t *testing.T) {
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	p, err := New(llm.Config{
		"api_key":    "k",
		"base_url":   srv.URL,
		"model":      "gpt-4o-mini",
		"max_tokens": "4096",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := p.Chat(t.Context(), &llm.Request{Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}}); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if !strings.Contains(gotBody, `"max_tokens":4096`) {
		t.Fatalf("请求体该带 max_tokens:\n%s", gotBody)
	}
}

// 请求自己带了 MaxTokens → 以请求为准（宿主的显式决定优先于配置默认值）。
func TestChatMaxTokensRequestWins(t *testing.T) {
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	p, err := New(llm.Config{"api_key": "k", "base_url": srv.URL, "model": "m", "max_tokens": "4096"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	n := 128
	if _, err := p.Chat(t.Context(), &llm.Request{
		Messages:  []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		MaxTokens: &n,
	}); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if !strings.Contains(gotBody, `"max_tokens":128`) {
		t.Fatalf("请求里的 max_tokens 该优先:\n%s", gotBody)
	}
}

// reasoning_effort 落到请求体里（宿主能调推理模型的思考量）。
func TestChatReasoningEffortFromConfig(t *testing.T) {
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	p, err := New(llm.Config{"api_key": "k", "base_url": srv.URL, "model": "m", "reasoning_effort": "low"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := p.Chat(t.Context(), &llm.Request{Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}}); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if !strings.Contains(gotBody, `"reasoning_effort":"low"`) {
		t.Fatalf("请求体该带 reasoning_effort:\n%s", gotBody)
	}
}

// 配置写错要当场报错（fail-closed）：悄悄忽略 = 宿主以为调了、其实没调。
func TestChatInvalidConfigFailsClosed(t *testing.T) {
	for _, cfg := range []llm.Config{
		{"api_key": "k", "model": "m", "max_tokens": "abc"},
		{"api_key": "k", "model": "m", "max_tokens": "0"},
		{"api_key": "k", "model": "m", "reasoning_effort": "extreme"},
	} {
		if _, err := New(cfg); err == nil {
			t.Fatalf("非法配置该报错: %v", cfg)
		}
	}
}

// 没配就不带这两个参数（别替服务端做主）。
func TestChatNoConfigOmitsParams(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	p, err := New(llm.Config{"api_key": "k", "base_url": srv.URL, "model": "m"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := p.Chat(t.Context(), &llm.Request{Messages: []llm.Message{{Role: llm.RoleUser, Content: "hi"}}}); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if _, ok := body["max_tokens"]; ok {
		t.Fatalf("没配就不该带 max_tokens: %v", body)
	}
	if _, ok := body["reasoning_effort"]; ok {
		t.Fatalf("没配就不该带 reasoning_effort: %v", body)
	}
}
