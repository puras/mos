package react

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/puras/mos/agent/driver"
	"github.com/puras/mos/agent/execpath"
	"github.com/puras/mos/llm"
	"github.com/puras/mos/planner"
	"github.com/puras/mos/session"
)

// 网关把工具参数截断（实测：tool_use 的 input JSON 末尾少一个 `}`）时：
//
//   - 坏参数**不进历史**（assistant 事件里换成 `{}`）——原样落库会让后续每次
//     请求都被上游拒收，或者整条 assistant 消息在序列化时被丢弃、tool_result
//     全部悬空（上游报 "tool result's tool id(...) not found"）；
//   - 本次调用不执行，回填一条明确的失败回执（Code=invalid-args）；
//   - 同一批里合法的调用照常执行，结果按模型序回填；
//   - 投影仍是协议能表达的历史：assistant.ToolCalls 与 tool 消息按 CallID 成对。
func TestInvalidToolArgsRejectedButHistoryStaysValid(t *testing.T) {
	good := &fakeTool{name: "good"}
	bad := &fakeTool{name: "bad"}
	sess := session.New("t", nil)
	p := &scriptedPlanner{acts: []planner.Action{
		{
			Content:      "调用中",
			FinishReason: "tool_use",
			ToolCalls: []llm.ToolCall{
				{ID: "c1", Name: "good", Args: `{"what":"x"}`},
				{ID: "c2", Name: "bad", Args: `{"what":"被截断`}, // 缺 `}`
			},
		},
		answer("收到"),
	}}
	d := driver.New(&driver.RunContext{Planner: p, Tools: registryOf(t, good, bad)}, New())

	if _, err := d.Run(context.Background(), sess, "干活"); err != nil {
		t.Fatalf("坏参数不应中断 turn: %v", err)
	}
	if bad.calls != 0 {
		t.Fatalf("参数非法的调用不应被执行, got %d 次", bad.calls)
	}
	if good.calls != 1 {
		t.Fatalf("合法调用应照常执行, got %d 次", good.calls)
	}

	evs := sess.Events()
	var asst *session.Event
	for i := range evs {
		if evs[i].Kind == session.EventAssistant {
			asst = &evs[i]
			break
		}
	}
	if asst == nil || len(asst.ToolCalls) != 2 {
		t.Fatalf("assistant 事件 = %+v", asst)
	}
	for _, c := range asst.ToolCalls {
		if !json.Valid([]byte(c.Args)) {
			t.Fatalf("落库的工具参数必须是合法 JSON: %s=%q", c.Name, c.Args)
		}
	}

	// 结果按模型序回填：c1（合法，真执行）在前，c2（非法，合成失败）在后。
	var results []*session.ToolResult
	for i := range evs {
		if evs[i].Kind == session.EventToolResult {
			results = append(results, evs[i].ToolResult)
		}
	}
	if len(results) != 2 || results[0].CallID != "c1" || results[1].CallID != "c2" {
		t.Fatalf("结果顺序 = %+v", results)
	}
	r := results[1]
	if !r.IsError || r.Code != string(execpath.CodeInvalidArgs) {
		t.Fatalf("失败回执 = %+v", r)
	}
	if !strings.Contains(r.Content, "不是合法 JSON") || !strings.Contains(r.Content, `{"what":"被截断`) {
		t.Fatalf("回执应说明原因并带原始参数: %q", r.Content)
	}

	// 投影合法：assistant 的两个 tool_use 都在，tool 消息按 CallID 对上。
	msgs := sess.Messages()
	var asstMsg *llm.Message
	for i := range msgs {
		if msgs[i].Role == llm.RoleAssistant && len(msgs[i].ToolCalls) == 2 {
			asstMsg = &msgs[i]
		}
	}
	if asstMsg == nil {
		t.Fatalf("投影缺带调用的 assistant: %+v", msgs)
	}
	// 第二次决策收到的历史里，assistant 的参数同样是合法 JSON（模型看得见）。
	seen := p.seen[len(p.seen)-1]
	for _, m := range seen {
		for _, c := range m.ToolCalls {
			if !json.Valid([]byte(c.Args)) {
				t.Fatalf("投给模型的参数必须合法: %s=%q", c.Name, c.Args)
			}
		}
	}
}

// 全部调用参数都非法时也要正常收尾：不执行、逐条回填，下一轮照常决策。
func TestAllInvalidToolArgsStillClosesTurn(t *testing.T) {
	sess := session.New("t", nil)
	p := &scriptedPlanner{acts: []planner.Action{
		{
			Content:      "调用中",
			FinishReason: "tool_use",
			ToolCalls:    []llm.ToolCall{{ID: "c1", Name: "probe", Args: `{"what"`}},
		},
		answer("重来了"),
	}}
	ft := &fakeTool{name: "probe"}
	d := driver.New(&driver.RunContext{Planner: p, Tools: registryOf(t, ft)}, New())

	if _, err := d.Run(context.Background(), sess, "干活"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if ft.calls != 0 {
		t.Fatalf("不应执行, got %d 次", ft.calls)
	}
	if got := kinds(sess.Events()); got != "turn/start,user,assistant,tool/call,tool/result,assistant,turn/end" {
		t.Fatalf("事件序列 = %s", got)
	}
	if last := sess.Events()[len(sess.Events())-1]; last.Reason != session.ReasonCompleted {
		t.Fatalf("turn/end = %+v", last)
	}
}

// 参数为空串（模型根本没给参数）按 `{}` 处理：空串不是合法 JSON，但它不是
// 「被截断」，不该让整轮失败——换成空对象让工具自己判缺参。
func TestEmptyToolArgsBecomesEmptyObject(t *testing.T) {
	calls := []llm.ToolCall{{ID: "c1", Name: "probe", Args: ""}}
	bad := sanitizeToolArgs(calls)
	if _, ok := bad[0]; !ok {
		t.Fatal("空参数应被识别为非法")
	}
	if calls[0].Args != "{}" || !json.Valid([]byte(calls[0].Args)) {
		t.Fatalf("Args = %q", calls[0].Args)
	}
}

// 合法参数原样保留（不做任何改写：prompt cache 依赖请求字节稳定）。
func TestValidToolArgsUntouched(t *testing.T) {
	calls := []llm.ToolCall{
		{ID: "c1", Name: "a", Args: `{"what":"x"}`},
		{ID: "c2", Name: "b", Args: `{}`},
	}
	if bad := sanitizeToolArgs(calls); len(bad) != 0 {
		t.Fatalf("合法参数被误判: %+v", bad)
	}
	if calls[0].Args != `{"what":"x"}` || calls[1].Args != `{}` {
		t.Fatalf("参数被改写: %+v", calls)
	}
}
