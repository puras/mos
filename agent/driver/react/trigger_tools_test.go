package react

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/puras/mos/agent/driver"
	"github.com/puras/mos/llm"
	"github.com/puras/mos/planner"
	"github.com/puras/mos/session"
	"github.com/puras/mos/tool"
)

// 工具声明**每轮都随请求重发**：它占着上下文，却不在 sess.ContextTokens()
// 的估算里 → 不算它，压缩触发线就比真实请求窄 1–3k token。
//
// 这条测试盯住「触发口径里含工具声明」：声明变大 → 更早触发。

// 声明大的工具（描述很长）。
type fatTool struct{ desc string }

func (f *fatTool) Name() string        { return "fat" }
func (f *fatTool) Description() string { return f.desc }
func (f *fatTool) Parameters() any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path": map[string]any{"type": "string", "description": "文件路径"},
		},
	}
}
func (f *fatTool) Execute(_ context.Context, _ json.RawMessage) (any, error) {
	return map[string]any{"ok": true}, nil
}

// 触发口径里含工具声明：声明越大，触发得越早。
func TestCompactionTriggerCountsToolDeclarations(t *testing.T) {
	run := func(desc string) int {
		sess := session.New("t", nil)
		prefillSessions(t, sess, 3)
		comp := &stubCompactor{planOK: true, cut: 2, text: "摘要"}
		reg := tool.NewRegistry()
		if err := reg.Register(&fatTool{desc: desc}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		rt := &driver.RunContext{
			Planner:      &scriptedPlanner{acts: []planner.Action{answer("好了")}},
			Compactor:    comp,
			Tools:        reg,
			SystemPrompt: "sys",
		}
		a := driver.New(rt, New())
		if _, err := a.Run(context.Background(), sess, "问题"); err != nil {
			t.Fatalf("Run: %v", err)
		}
		return comp.gotTokens
	}

	small := run("短描述")
	big := run(strings.Repeat("很长的工具描述。", 200))

	if big <= small {
		t.Fatalf("工具声明变大后触发口径该变大: small=%d big=%d", small, big)
	}
	// 差额至少等于多出来的描述长度（chars/4 口径）。
	declared := llm.EstimateToolTokens([]llm.Tool{{
		Name:        "fat",
		Description: strings.Repeat("很长的工具描述。", 200),
	}})
	if big-small < declared-8 {
		t.Fatalf("差额该覆盖声明的 token 数: 差 %d，声明 %d", big-small, declared)
	}
}

// 估算函数本身：空清单 = 0；名字 + 描述 + schema 都算进去。
func TestEstimateToolTokens(t *testing.T) {
	if got := llm.EstimateToolTokens(nil); got != 0 {
		t.Fatalf("空清单该是 0: %d", got)
	}
	defs := []llm.Tool{{
		Name:        "read",
		Description: "读文件",
		Parameters:  map[string]any{"type": "object"},
	}}
	got := llm.EstimateToolTokens(defs)
	if got <= 0 {
		t.Fatalf("该估出正数: %d", got)
	}
	// 描述翻倍 → 估算至少翻倍（schema 那部分不变，所以是"至少"）。
	bigger := []llm.Tool{{
		Name:        "read",
		Description: "读文件读文件读文件读文件",
		Parameters:  map[string]any{"type": "object"},
	}}
	if llm.EstimateToolTokens(bigger) <= got {
		t.Fatalf("描述变大后估算该变大: %d vs %d", llm.EstimateToolTokens(bigger), got)
	}
}
