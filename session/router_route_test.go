package session

import (
	"encoding/json"
	"strings"
	"testing"
)

// turnStartEv 带本轮的路由决策（FR-D1 落在 turn/start 的载荷）。
func turnStartEv(turn int, route *RouteEvent) Event {
	return Event{Kind: EventTurnStart, Turn: turn, Route: route}
}

// turn/start.route 是**载荷字段**（不新增事件类型，治理规则 ②）：序列化后
// 只在有路由时出现，读回逐字一致。
func TestRouteEventRoundTrip(t *testing.T) {
	ev := turnStartEv(1, &RouteEvent{
		Name:   "coder",
		Role:   "executor",
		Source: "rule",
		Rule:   "重构",
		Detail: "",
	})
	raw, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var back Event
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if back.Route == nil {
		t.Fatalf("读回丢了 route: %s", raw)
	}
	if *back.Route != *ev.Route {
		t.Fatalf("route = %+v, want %+v", *back.Route, *ev.Route)
	}
	// 空字段不下发（旧日志逐字不变、新日志不夹带空壳）。
	if strings.Contains(string(raw), `"detail"`) {
		t.Fatalf("空 detail 不该下发: %s", raw)
	}
}

// 没有路由的 turn/start 与旧版逐字一致（append-only 兼容：旧日志照读）。
func TestRouteEventAbsentIsByteIdentical(t *testing.T) {
	raw, err := json.Marshal(turnStartEv(1, nil))
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if strings.Contains(string(raw), "route") {
		t.Fatalf("未装路由器时不该出现 route 字段: %s", raw)
	}
	var back Event
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if back.Route != nil {
		t.Fatalf("读回 Route = %+v, want nil", back.Route)
	}
}

// 审计不变式对每个成员独立生效（NFR-5）：同一工具在 A 成员名下算事实，
// 在 B 成员名下不算——事实按产生它的那一轮的成员判定。
func TestDeriveTaskStateScopedPerMember(t *testing.T) {
	events := []Event{
		turnStartEv(1, &RouteEvent{Name: "coder", Role: "executor", Source: "rule"}),
		userEv(1, "读一下配置"),
		callEv(1, "c1", "read"),
		resultEv(1, "c1", "配置内容", false),
		turnEnd(1, ReasonCompleted),
		// 第二轮派给 auditor：它工具面为空，但日志里若有回填一律不算数。
		turnStartEv(2, &RouteEvent{Name: "audit", Role: "auditor", Source: "fallback"}),
		userEv(2, "读一下日志"),
		callEv(2, "c2", "read"),
		resultEv(2, "c2", "日志内容", false),
		turnEnd(2, ReasonCompleted),
	}

	// 只信任 coder 的 read。
	st := DeriveTaskStateScoped(events, func(route, tool string) bool {
		return route == "coder" && tool == "read"
	})
	if len(st.Facts) != 1 || st.Facts[0].Evidence != "配置内容" {
		t.Fatalf("事实 = %+v，想只有 coder 那条", st.Facts)
	}

	// 只信任 audit：同样只有一条，但是另一条（证明判定确实按轮次走）。
	st = DeriveTaskStateScoped(events, func(route, tool string) bool {
		return route == "audit" && tool == "read"
	})
	if len(st.Facts) != 1 || st.Facts[0].Evidence != "日志内容" {
		t.Fatalf("事实 = %+v，想只有 audit 那条", st.Facts)
	}

	// 旧口径（不看成员）会把两条都算成事实——正是 NFR-5 要挡的。
	st = DeriveTaskState(events, func(string) bool { return true })
	if len(st.Facts) != 2 {
		t.Fatalf("旧口径应当两条都算，得到 %+v", st.Facts)
	}

	if st.Goal != "读一下日志" {
		t.Fatalf("Goal = %q, want 最后一条用户输入", st.Goal)
	}
	if st.Status != StatusCompleted {
		t.Fatalf("Status = %s", st.Status)
	}
}

// 老日志（turn/start 不带 route）+ 旧派生：行为与旧版逐字相同（空 route）。
func TestDeriveTaskStateScopedLegacyLog(t *testing.T) {
	events := []Event{
		turnStartEv(1, nil),
		userEv(1, "看下版本"),
		callEv(1, "c1", "read"),
		resultEv(1, "c1", "v0.3.0", false),
		turnEnd(1, ReasonCompleted),
	}
	var seenRoute string
	sawRoute := false
	st := DeriveTaskStateScoped(events, func(route, _ string) bool {
		seenRoute, sawRoute = route, true
		return true
	})
	if !sawRoute || seenRoute != "" {
		t.Fatalf("老日志的 route 应为空串，得到 %q（调用过=%v）", seenRoute, sawRoute)
	}
	if len(st.Facts) != 1 {
		t.Fatalf("事实 = %+v", st.Facts)
	}
}