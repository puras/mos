package react

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/puras/mos/agent/driver"
	"github.com/puras/mos/llm"
	"github.com/puras/mos/planner"
	"github.com/puras/mos/session"
	"github.com/puras/mos/tool"
)

// turnEndReason 取最后一条 turn/end 的分类。
func turnEndReason(t *testing.T, sess *session.Session) string {
	t.Helper()
	evs := sess.Events()
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind == session.EventTurnEnd {
			return evs[i].Reason
		}
	}
	t.Fatal("没有 turn/end 事件")
	return ""
}

// 正常作答 → completed。
func TestTurnEndReasonCompleted(t *testing.T) {
	sess := session.New("t", nil)
	a := driver.New(&driver.RunContext{Planner: &scriptedPlanner{acts: []planner.Action{answer("完")}}}, New())
	if _, err := a.Run(context.Background(), sess, "问"); err != nil {
		t.Fatal(err)
	}
	if got := turnEndReason(t, sess); got != session.ReasonCompleted {
		t.Fatalf("reason = %q，应为 %q", got, session.ReasonCompleted)
	}
}

// 外部取消 → aborted（不是 error：把用户点停止显示成「失败了」是不诚实的）。
// 取消原因不是被抹掉，而是进 Error 详情。
func TestTurnEndReasonAbortedOnCancel(t *testing.T) {
	sess := session.New("t", nil)
	a := driver.New(&driver.RunContext{Planner: &blockingPlanner{}}, New())

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()

	_, err := a.Run(ctx, sess, "问")
	if err == nil {
		t.Fatal("取消应以错误收尾")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("返回错误应仍是取消: %v", err)
	}
	if got := turnEndReason(t, sess); got != session.ReasonAborted {
		t.Fatalf("reason = %q，应为 %q", got, session.ReasonAborted)
	}
}

// 超时（DeadlineExceeded）同属「外部叫停」→ aborted。
func TestTurnEndReasonAbortedOnTimeout(t *testing.T) {
	sess := session.New("t", nil)
	a := driver.New(&driver.RunContext{Planner: &blockingPlanner{}}, New())

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	if _, err := a.Run(ctx, sess, "问"); err == nil {
		t.Fatal("超时应以错误收尾")
	}
	if got := turnEndReason(t, sess); got != session.ReasonAborted {
		t.Fatalf("reason = %q，应为 %q", got, session.ReasonAborted)
	}
}

// 别的失败（不是取消）→ error：分类说「谁结束了」，不能一律叫 aborted。
func TestTurnEndReasonErrorOnPlannerFailure(t *testing.T) {
	sess := session.New("t", nil)
	p := &scriptedPlanner{} // 剧本空 → 立即报错
	a := driver.New(&driver.RunContext{Planner: p}, New())

	if _, err := a.Run(context.Background(), sess, "问"); err == nil {
		t.Fatal("应报错")
	}
	if got := turnEndReason(t, sess); got != session.ReasonError {
		t.Fatalf("reason = %q，应为 %q", got, session.ReasonError)
	}
}

// 输出触顶 → max-tokens，**但正文照旧交付**（不是错误，是可观测事实）。
func TestTurnEndReasonMaxTokens(t *testing.T) {
	sess := session.New("t", nil)
	truncated := planner.Action{Content: "被切开的回答", FinishReason: "length"}
	a := driver.New(&driver.RunContext{Planner: &scriptedPlanner{acts: []planner.Action{truncated}}}, New())

	reply, err := a.Run(context.Background(), sess, "问")
	if err != nil {
		t.Fatalf("触顶不该报错: %v", err)
	}
	if reply != "被切开的回答" {
		t.Fatalf("正文应照旧交付: %q", reply)
	}
	evs := sess.Events()
	var end *session.Event
	for i := range evs {
		if evs[i].Kind == session.EventTurnEnd {
			end = &evs[i]
		}
	}
	if end == nil || end.Reason != session.ReasonMaxTokens {
		t.Fatalf("reason = %+v，应为 %q", end, session.ReasonMaxTokens)
	}
	if !strings.Contains(end.Error, "触到上限") {
		t.Fatalf("详情应说明触顶: %q", end.Error)
	}
}

// sticky：任一步触顶后，后续步正常完成也不得把本轮降级成 completed
// （照抄 DSH：一旦被切过，本轮结局就是「可能不完整」）。
func TestTurnEndReasonMaxTokensIsSticky(t *testing.T) {
	sess := session.New("t", nil)
	// 第一步：带工具调用且被截断 → 记 sticky；第二步：正常作答。
	truncatedCall := planner.Action{
		FinishReason: "length",
		ToolCalls:    []llm.ToolCall{{ID: "c1", Name: "probe", Args: `{}`}},
	}
	p := &scriptedPlanner{acts: []planner.Action{truncatedCall, answer("完")}}
	reg := tool.NewRegistry()
	if err := reg.Register(&fakeTool{name: "probe"}); err != nil {
		t.Fatal(err)
	}
	a := driver.New(&driver.RunContext{Planner: p, Tools: reg}, New())

	if _, err := a.Run(context.Background(), sess, "问"); err != nil {
		t.Fatal(err)
	}
	if got := turnEndReason(t, sess); got != session.ReasonMaxTokens {
		t.Fatalf("reason = %q，应为 sticky 的 %q", got, session.ReasonMaxTokens)
	}
}

// 空回复（只有思维链）优先于触顶：判成 error 而不是「被切开的完成」——
// 顺序反了会把「只写思维链就收手」掩盖成 max-tokens。
func TestTurnEndBlankAnswerBeatsMaxTokens(t *testing.T) {
	sess := session.New("t", nil)
	blank := planner.Action{ReasoningContent: "想了半天", FinishReason: "length"}
	a := driver.New(&driver.RunContext{Planner: &scriptedPlanner{acts: []planner.Action{blank}}}, New())

	if _, err := a.Run(context.Background(), sess, "问"); err == nil {
		t.Fatal("空回复应报错")
	}
	if got := turnEndReason(t, sess); got != session.ReasonError {
		t.Fatalf("reason = %q，应为 %q", got, session.ReasonError)
	}
}

// 截断的工具调用不执行，回填带 truncated-output 分类（模型据此重新发起）。
func TestTruncatedToolCallCarriesCode(t *testing.T) {
	sess := session.New("t", nil)
	truncatedCall := planner.Action{
		FinishReason: "length",
		ToolCalls:    []llm.ToolCall{{ID: "c1", Name: "probe", Args: `{"半截`}},
	}
	ft := &fakeTool{name: "probe"}
	reg := tool.NewRegistry()
	if err := reg.Register(ft); err != nil {
		t.Fatal(err)
	}
	p := &scriptedPlanner{acts: []planner.Action{truncatedCall, answer("完")}}
	a := driver.New(&driver.RunContext{Planner: p, Tools: reg}, New())

	if _, err := a.Run(context.Background(), sess, "问"); err != nil {
		t.Fatal(err)
	}
	if ft.calls != 0 {
		t.Fatalf("截断的工具调用不该执行（执行了 %d 次）", ft.calls)
	}
	found := false
	for _, ev := range sess.Events() {
		if ev.Kind == session.EventToolResult && ev.ToolResult != nil && ev.ToolResult.Code == "truncated-output" {
			found = true
		}
	}
	if !found {
		t.Fatal("截断回填应带 code=truncated-output")
	}
}