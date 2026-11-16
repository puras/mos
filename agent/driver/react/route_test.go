package react

import (
	"context"
	"testing"

	"github.com/puras/mos/agent/driver"
	"github.com/puras/mos/planner"
	"github.com/puras/mos/session"
	"github.com/puras/mos/tool"
)

// 装了路由器时，本轮决策逐字落在 turn/start 上（FR-D1：日志即事实，
// 决策可回放）——驱动只搬运，不重算。
func TestTurnStartCarriesRoute(t *testing.T) {
	sess := session.New("t", nil)
	p := &scriptedPlanner{acts: []planner.Action{answer("好")}}
	route := &session.RouteEvent{Name: "coder", Role: "executor", Source: "rule", Rule: "重构"}
	a := driver.New(&driver.RunContext{Planner: p, Route: route}, New())

	if _, err := a.Run(context.Background(), sess, "帮我重构这段"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	events := sess.Events()
	if events[0].Kind != session.EventTurnStart {
		t.Fatalf("首事件 = %s", events[0].Kind)
	}
	if events[0].Route == nil {
		t.Fatal("turn/start 丢了路由决策")
	}
	if *events[0].Route != *route {
		t.Fatalf("route = %+v, want %+v", *events[0].Route, *route)
	}
	// 决策只写这一处：同轮其他事件不夹带 route（否则读日志要处理多处真值）。
	for _, ev := range events[1:] {
		if ev.Route != nil {
			t.Fatalf("%s 事件不该带 route", ev.Kind)
		}
	}
}

// 没装路由器（rt.Route == nil）时零开销：事件与旧版逐字一致。
func TestTurnStartWithoutRouteIsNil(t *testing.T) {
	sess := session.New("t", nil)
	p := &scriptedPlanner{acts: []planner.Action{answer("好")}}
	a := driver.New(&driver.RunContext{Planner: p}, New())

	if _, err := a.Run(context.Background(), sess, "你好"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := sess.Events()[0]; got.Route != nil {
		t.Fatalf("未装路由器却有 route: %+v", *got.Route)
	}
}

// 续跑不重路由：续跑那条路径不新开 turn/start（那一轮的决策早已在日志里，
// 重写会让同一轮出现两个决策），原决策一个字节都不动。
func TestResumeDoesNotRewriteRoute(t *testing.T) {
	sess := interruptedSession(t, "c1")
	findStart := func() *session.RouteEvent {
		for _, ev := range sess.Events() {
			if ev.Kind == session.EventTurnStart {
				return ev.Route
			}
		}
		return nil
	}
	// 前置条件：中断会话里还没有路由决策（本测试只验证续跑不凭空生成 route）。
	if got := findStart(); got != nil {
		t.Fatalf("前置条件：中断会话不该预先带 route，得到 %+v", got)
	}

	reg := tool.NewRegistry()
	if err := reg.Register(&recordingTool{}); err != nil {
		t.Fatalf("注册: %v", err)
	}
	p := &scriptedPlanner{acts: []planner.Action{answer("续完了")}}
	// 续跑时装配层不会再给 Route（重路由是错的）；这里给 nil，断言日志里
	// 没有新的 turn/start。
	a := driver.New(&driver.RunContext{Planner: p, Tools: reg, Resume: &driver.ResumeOptions{}}, New())
	before := len(sess.Events())
	if _, err := a.Run(context.Background(), sess, ""); err != nil {
		t.Fatalf("Run: %v", err)
	}
	for _, ev := range sess.Events()[before:] {
		if ev.Kind == session.EventTurnStart {
			t.Fatalf("续跑不该新开 turn/start: %+v", ev)
		}
	}
	if got := findStart(); got != nil {
		t.Fatalf("续跑凭空生成了 route: %+v", got)
	}
}