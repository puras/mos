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

// 思维链回灌口径（cfg["reasoning_echo"]）：
//
//   all（默认，现状）：每条 assistant 都回灌；
//   last：只回灌最近一条；
//   none：一条不回灌。
//
// 现场（mos-web 实测）：思维链每轮回灌一次，一次会话回灌 468KB ≈ 120k
// token（每轮约 470，占上下文增长 15%）。而**端点是否要求回灌是端点的事**
// （实测 token.106hz.com 三种口径全接受，DeepSeek 官方 API 文档要求回传）——
// 所以这档由宿主按端点选，默认保持全量。

// 造一段带思维链的历史，返回请求体。
func echoProbe(t *testing.T, mode string) string {
	t.Helper()
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	cfg := llm.Config{"api_key": "k", "base_url": srv.URL, "model": "m"}
	if mode != "" {
		cfg["reasoning_echo"] = mode
	}
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, err = p.Chat(t.Context(), &llm.Request{Messages: []llm.Message{
		{Role: llm.RoleUser, Content: "第一个问题"},
		{Role: llm.RoleAssistant, Content: "答一", ReasoningContent: "想一"},
		{Role: llm.RoleUser, Content: "第二个问题"},
		{Role: llm.RoleAssistant, Content: "答二", ReasoningContent: "想二"},
	}})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	return gotBody
}

// 统计请求体里注了几条 reasoning_content。
func countEcho(body string) int {
	var req struct {
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		return -1
	}
	n := 0
	for _, m := range req.Messages {
		if _, ok := m["reasoning_content"]; ok {
			n++
		}
	}
	return n
}

func TestReasoningEchoModes(t *testing.T) {
	cases := []struct {
		mode string
		want int
	}{
		{"", 2}, // 默认：全量
		{"all", 2},
		{"last", 1}, // 只最近一条
		{"none", 0},
	}
	for _, c := range cases {
		body := echoProbe(t, c.mode)
		if got := countEcho(body); got != c.want {
			t.Fatalf("口径 %q：回灌了 %d 条，期望 %d\n%s", c.mode, got, c.want, body)
		}
	}
}

// 「last」注的那一条必须是**最近**那条（链的连续性靠它）。
func TestReasoningEchoLastKeepsNewest(t *testing.T) {
	body := echoProbe(t, "last")
	if !strings.Contains(body, "想二") {
		t.Fatalf("该回灌最近一条的思维链:\n%s", body)
	}
	if strings.Contains(body, "想一") {
		t.Fatalf("不该回灌更早那条的思维链:\n%s", body)
	}
}

// 口径写错要当场报错（fail-closed）：悄悄忽略 = 宿主以为省了、其实没省。
func TestReasoningEchoInvalidFailsClosed(t *testing.T) {
	if _, err := New(llm.Config{"api_key": "k", "model": "m", "reasoning_echo": "sometimes"}); err == nil {
		t.Fatal("非法口径该报错")
	}
}
