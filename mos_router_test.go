package mos_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	mos "github.com/puras/mos"
	"github.com/puras/mos/agent/router"
	"github.com/puras/mos/llm"
	"github.com/puras/mos/session"
	"github.com/puras/mos/tool"
)

// routerTestTool 是最小工具实现（路由测试只需要「名字 + 一段输出」）。
type routerTestTool struct{ name, out string }

func (t *routerTestTool) Name() string        { return t.name }
func (t *routerTestTool) Description() string { return "测试工具 " + t.name }
func (t *routerTestTool) Parameters() any     { return &struct{}{} }
func (t *routerTestTool) Execute(context.Context, json.RawMessage) (any, error) {
	if t.out == "" {
		return "ok", nil
	}
	return t.out, nil
}

// routerRegistry 造一个装着若干假工具的注册表。
func routerRegistry(t *testing.T, names ...string) *tool.Registry {
	t.Helper()
	reg := tool.NewRegistry()
	for _, name := range names {
		if err := reg.Register(&routerTestTool{name: name, out: name + " 的输出"}); err != nil {
			t.Fatalf("注册 %s: %v", name, err)
		}
	}
	return reg
}

// failingClassifier 恒定报错（验证「分类器失败不阻塞路由」）。
type failingClassifier struct{}

func (failingClassifier) Classify(context.Context, string, []llm.Message) (string, error) {
	return "", errors.New("分类上游 500")
}

// 规则命中的成员：模型看到的工具面只剩成员声明的那些，系统提示词追加了
// 职责说明，决策落进 turn/start.route（FR-D1）。
func TestRouterRuleNarrowsToolsAndRecordsDecision(t *testing.T) {
	reg := routerRegistry(t, "edit_code", "search_web")
	var sysPrompt string
	model := &scriptedModel{steps: []scriptStep{
		func(req *llm.Request) *llm.Response {
			for _, m := range req.Messages {
				if m.Role == llm.RoleSystem {
					sysPrompt = m.Content
				}
			}
			return textResponse("改好了")
		},
	}}
	a, err := mos.New(mos.Config{
		Model: model,
		Tools: reg,
		Router: &mos.RouterConfig{
			Members: []router.Member{{
				Name:         "coder",
				Role:         router.RoleExecutor,
				Description:  "改代码",
				Instructions: "你这一轮负责改代码，不要搜网页。",
				Tools:        []string{"edit_code"},
				Keywords:     []string{"改代码"},
			}},
			Fallback: "coder",
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	sess := session.New("t", nil)
	if _, err := a.Run(context.Background(), sess, "帮我改代码"); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// 工具面：只有成员声明的那个。
	seen := model.seenAt(0)
	if !hasToolName(seen, "edit_code") || hasToolName(seen, "search_web") {
		t.Fatalf("成员工具面 = %v，想只有 edit_code", seen)
	}
	if len(seen) != 1 {
		t.Fatalf("工具数 = %d, want 1: %v", len(seen), seen)
	}
	// 提示词：基础提示词照旧 + 追加职责说明。
	if !strings.Contains(sysPrompt, "本轮职责：coder") || !strings.Contains(sysPrompt, "不要搜网页") {
		t.Fatalf("系统提示词没带成员职责:\n%s", sysPrompt)
	}
	// 日志：决策逐字落在 turn/start 上，来源是规则。
	var route *session.RouteEvent
	for _, ev := range sess.Events() {
		if ev.Kind == session.EventTurnStart {
			route = ev.Route
		}
	}
	if route == nil {
		t.Fatal("turn/start 没有 route")
	}
	if route.Name != "coder" || route.Role != "executor" || route.Source != "rule" || route.Rule != "改代码" {
		t.Fatalf("route = %+v", *route)
	}
}

// 规则没命中且分类器失败 → 回落 fallback 成员，原因写进决策（可查），且
// fallback 成员继承父可见集（没声明工具面 = 不收窄）。
func TestRouterClassifierFailureFallsBack(t *testing.T) {
	reg := routerRegistry(t, "edit_code", "search_web")
	model := &scriptedModel{steps: []scriptStep{
		func(*llm.Request) *llm.Response { return textResponse("随便聊聊") },
	}}
	a, err := mos.New(mos.Config{
		Model: model,
		Tools: reg,
		Router: &mos.RouterConfig{
			Members: []router.Member{
				{Name: "coder", Role: router.RoleExecutor, Description: "改代码", Tools: []string{"edit_code"}, Keywords: []string{"改代码"}},
				{Name: "chat", Role: router.RoleExecutor, Description: "闲聊"},
			},
			Fallback:   "chat",
			Classifier: failingClassifier{},
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	sess := session.New("t", nil)
	if _, err := a.Run(context.Background(), sess, "今天天气如何"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if seen := model.seenAt(0); len(seen) != 2 {
		t.Fatalf("fallback 成员应继承父可见集，看到 %v", seen)
	}
	var route *session.RouteEvent
	for _, ev := range sess.Events() {
		if ev.Kind == session.EventTurnStart {
			route = ev.Route
		}
	}
	if route == nil || route.Name != "chat" || route.Source != "fallback" {
		t.Fatalf("route = %+v，想 chat/fallback", route)
	}
	if !strings.Contains(route.Detail, "分类器调用失败") {
		t.Fatalf("Detail = %q，想写明分类器失败", route.Detail)
	}
}

// Describe 写清装了什么、以及宿主声明没生效的那部分（工具被挡 / 信任被收窄）。
func TestRouterDescribeReportsIneffectiveDeclarations(t *testing.T) {
	reg := routerRegistry(t, "edit_code")
	a, err := mos.New(mos.Config{
		Model: &stubModel{reply: "ok"},
		Tools: reg,
		Router: &mos.RouterConfig{
			Members: []router.Member{{
				Name:        "coder",
				Role:        router.RoleExecutor,
				Description: "改代码",
				Tools:       []string{"edit_code", "ghost_tool"},
				Trust:       []string{"ghost_tool"},
			}},
			Fallback: "coder",
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	d := a.Describe()
	for _, want := range []string{
		"路由: 已装配 1 个成员",
		"coder [executor] 改代码",
		"分类器: 未装",
		"审计门: 框架默认只读白名单",
		`成员 "coder" 声明的工具 "ghost_tool" 不在当前可见集里`,
		`成员 "coder" 声明的审计信任 "ghost_tool" 被审计门挡下`,
	} {
		if !strings.Contains(d, want) {
			t.Fatalf("Describe 缺 %q:\n%s", want, d)
		}
	}
}

// 没装路由时 Describe 明说，且不出现路由段里的成员信息（零成本默认）。
func TestRouterAbsentDescribed(t *testing.T) {
	a, err := mos.New(mos.Config{Model: &stubModel{reply: "ok"}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	d := a.Describe()
	if !strings.Contains(d, "路由: 未装配") {
		t.Fatalf("Describe 应写明未装配:\n%s", d)
	}
}

// 非法成员表在装配期就报错（fail-closed，不等到第一轮才发现路由不生效）。
func TestRouterInvalidConfigFailsAssembly(t *testing.T) {
	cases := []struct {
		name string
		cfg  *mos.RouterConfig
		want string
	}{
		{"没有成员", &mos.RouterConfig{}, "至少需要一个成员"},
		{"审计成员带工具", &mos.RouterConfig{Members: []router.Member{
			{Name: "audit", Role: router.RoleAuditor, Tools: []string{"read"}},
		}}, "审计只读评判"},
		{"fallback 未声明", &mos.RouterConfig{
			Members:  []router.Member{{Name: "a", Role: router.RoleExecutor}},
			Fallback: "nobody",
		}, "fallback 成员"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := mos.New(mos.Config{Model: &stubModel{reply: "ok"}, Router: c.cfg})
			if err == nil {
				t.Fatal("应当装配失败")
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("错误 = %v, 想包含 %q", err, c.want)
			}
		})
	}
}

// 审计不变式对每个成员独立生效（NFR-5）：同一个工具在声明了信任范围的成员
// 名下按收窄后的范围判定——默认审计门信任 glob，但成员只信任 read。
func TestTaskStateRespectsMemberTrust(t *testing.T) {
	cases := []struct {
		tool string
		want int
	}{
		{"read", 1},
		{"glob", 0},
	}
	for _, c := range cases {
		t.Run(c.tool, func(t *testing.T) {
			reg := routerRegistry(t, "read", "glob")
			model := &scriptedModel{steps: []scriptStep{
				func(*llm.Request) *llm.Response {
					return toolCallResponse("c1", c.tool, `{}`)
				},
				func(*llm.Request) *llm.Response { return textResponse("好了") },
			}}
			a, err := mos.New(mos.Config{
				Model: model,
				Tools: reg,
				Router: &mos.RouterConfig{
					Members: []router.Member{{
						Name:     "coder",
						Role:     router.RoleExecutor,
						Tools:    []string{"read", "glob"},
						Trust:    []string{"read"},
						Keywords: []string{"看一下"},
					}},
					Fallback: "coder",
				},
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			sess := session.New("t", nil)
			if _, err := a.Run(context.Background(), sess, "看一下"); err != nil {
				t.Fatalf("Run: %v", err)
			}
			st := a.TaskState(sess)
			if st == nil {
				t.Fatal("TaskState 为 nil")
			}
			if len(st.Facts) != c.want {
				t.Fatalf("%s 的事实数 = %d, want %d: %+v", c.tool, len(st.Facts), c.want, st.Facts)
			}
		})
	}
}

// 装了路由器但没声明信任范围：与旧口径逐字等价（审计门原样判定）。
func TestTaskStateWithoutMemberTrustKeepsLegacyBehavior(t *testing.T) {
	reg := routerRegistry(t, "read")
	model := &scriptedModel{steps: []scriptStep{
		func(*llm.Request) *llm.Response { return toolCallResponse("c1", "read", `{}`) },
		func(*llm.Request) *llm.Response { return textResponse("好了") },
	}}
	a, err := mos.New(mos.Config{
		Model: model,
		Tools: reg,
		Router: &mos.RouterConfig{
			Members: []router.Member{{
				Name:     "coder",
				Role:     router.RoleExecutor,
				Tools:    []string{"read"},
				Keywords: []string{"看一下"},
			}},
			Fallback: "coder",
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	sess := session.New("t", nil)
	if _, err := a.Run(context.Background(), sess, "看一下"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	st := a.TaskState(sess)
	if len(st.Facts) != 1 || st.Facts[0].Tool != "read" {
		t.Fatalf("事实 = %+v，想 1 条 read", st.Facts)
	}
	// 与 session 侧派生逐字一致（同一份日志，同一套审计门）。
	legacy := session.DeriveTaskState(sess.Events(), func(name string) bool { return name == "read" })
	if len(legacy.Facts) != len(st.Facts) {
		t.Fatalf("与旧口径不一致: %+v vs %+v", legacy.Facts, st.Facts)
	}
}