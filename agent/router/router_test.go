package router

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/puras/mos/llm"
	"github.com/puras/mos/tool"
)

// fakeTool 是最小工具实现（Resolve 测试用）。
type fakeTool struct{ name string }

func (t fakeTool) Name() string        { return t.name }
func (t fakeTool) Description() string { return t.name }
func (t fakeTool) Parameters() any     { return struct{}{} }
func (t fakeTool) Execute(context.Context, json.RawMessage) (any, error) {
	return "ok", nil
}

// fakeClassifier 是可预设答案的分类器，记录调用次数。
type fakeClassifier struct {
	name  string
	err   error
	calls int
}

func (c *fakeClassifier) Classify(context.Context, string, []llm.Message) (string, error) {
	c.calls++
	return c.name, c.err
}

func testMembers() []Member {
	return []Member{
		{Name: "chat", Role: RoleExecutor, Description: "闲聊"},
		{Name: "coder", Role: RoleExecutor, Description: "改代码", Keywords: []string{"写代码", "重构"}},
		{Name: "boss", Role: RoleManager, Description: "派发", Keywords: []string{"先规划"}},
	}
}

func mustNew(t *testing.T, cfg Config) *Router {
	t.Helper()
	r, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return r
}

// 非法成员表在装配期就报错（fail-closed）：运行期才发现只会表现成「路由
// 静默不生效」。
func TestNewRejectsInvalidConfig(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
		want string
	}{
		{"没有成员", Config{}, "至少需要一个成员"},
		{"成员没名字", Config{Members: []Member{{Role: RoleExecutor}}}, "没有名字"},
		{"重名", Config{Members: []Member{
			{Name: "a", Role: RoleExecutor}, {Name: "a", Role: RoleExecutor},
		}}, "重复"},
		{"没声明角色位", Config{Members: []Member{{Name: "a"}}}, "没有声明角色位"},
		{"角色位未知", Config{Members: []Member{{Name: "a", Role: "god"}}}, "未知"},
		{"审计成员带工具", Config{Members: []Member{
			{Name: "audit", Role: RoleAuditor, Tools: []string{"read"}},
		}}, "审计只读评判"},
		{"空关键词", Config{Members: []Member{
			{Name: "a", Role: RoleExecutor, Keywords: []string{" "}},
		}}, "空关键词"},
		{"信任范围超出工具面", Config{Members: []Member{
			{Name: "a", Role: RoleExecutor, Tools: []string{"read"}, Trust: []string{"write"}},
		}}, "声明自相矛盾"},
		{"fallback 未声明", Config{
			Members:  []Member{{Name: "a", Role: RoleExecutor}},
			Fallback: "nobody",
		}, "fallback 成员"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := New(c.cfg)
			if err == nil {
				t.Fatalf("应当报错")
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("错误 = %v, 想包含 %q", err, c.want)
			}
		})
	}
}

// 规则硬路由优先于分类器：命中规则时**不调**分类器（分类是兜底，不是必经
// 之路——每轮多一次模型调用是宿主付的钱）。
func TestDecideRuleShortCircuitsClassifier(t *testing.T) {
	cl := &fakeClassifier{name: "chat"}
	r := mustNew(t, Config{Members: testMembers(), Fallback: "chat", Classifier: cl})

	d := r.Decide(context.Background(), nil, "帮我重构这段代码")
	if d.Route != "coder" || d.Source != SourceRule {
		t.Fatalf("决策 = %+v，想 coder/rule", d)
	}
	if d.Rule != "重构" {
		t.Fatalf("命中的规则 = %q, want 重构", d.Rule)
	}
	if d.Role != RoleExecutor {
		t.Fatalf("角色位 = %q", d.Role)
	}
	if cl.calls != 0 {
		t.Fatalf("规则命中时不该调分类器，实际调了 %d 次", cl.calls)
	}
}

// 声明序即优先级：同一句话命中两条规则时，先声明的成员赢（确定性可复算）。
func TestDecideDeclarationOrderWins(t *testing.T) {
	r := mustNew(t, Config{Members: []Member{
		{Name: "first", Role: RoleExecutor, Keywords: []string{"部署"}},
		{Name: "second", Role: RoleExecutor, Keywords: []string{"部署"}},
	}})
	if d := r.Decide(context.Background(), nil, "部署一下"); d.Route != "first" {
		t.Fatalf("决策 = %+v，想 first", d)
	}
}

// 关键词匹配大小写不敏感（模型输入里英文大小写混着写是常事）。
func TestDecideCaseInsensitive(t *testing.T) {
	r := mustNew(t, Config{Members: []Member{
		{Name: "deploy", Role: RoleExecutor, Keywords: []string{"DEPLOY"}},
	}})
	if d := r.Decide(context.Background(), nil, "please deploy it"); d.Route != "deploy" {
		t.Fatalf("决策 = %+v，想 deploy", d)
	}
}

// 规则没命中 → 分类器；分类器给出的名字被采纳。
func TestDecideClassifier(t *testing.T) {
	cl := &fakeClassifier{name: "coder"}
	r := mustNew(t, Config{Members: testMembers(), Fallback: "chat", Classifier: cl})
	d := r.Decide(context.Background(), nil, "帮我看看这段逻辑")
	if d.Route != "coder" || d.Source != SourceClassifier {
		t.Fatalf("决策 = %+v，想 coder/classifier", d)
	}
	if cl.calls != 1 {
		t.Fatalf("分类器调用次数 = %d, want 1", cl.calls)
	}
}

// 分类器失败 / 返回未声明的名字 / 返回空串：一律回落 fallback，且**原因进
// 决策**（日志里能看出「为什么没按意图走」）。
func TestDecideClassifierDegradesToFallback(t *testing.T) {
	cases := []struct {
		name   string
		cl     *fakeClassifier
		detail string
	}{
		{"报错", &fakeClassifier{err: errTest("上游 500")}, "分类器调用失败"},
		{"未声明", &fakeClassifier{name: "ghost"}, "未声明的成员"},
		{"空答案", &fakeClassifier{name: "  "}, "没有给出可识别的成员"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := mustNew(t, Config{Members: testMembers(), Fallback: "chat", Classifier: c.cl})
			d := r.Decide(context.Background(), nil, "天马行空的一句")
			if d.Route != "chat" || d.Source != SourceFallback {
				t.Fatalf("决策 = %+v，想 chat/fallback", d)
			}
			if !strings.Contains(d.Detail, c.detail) {
				t.Fatalf("Detail = %q, 想包含 %q", d.Detail, c.detail)
			}
		})
	}
}

// fallback 未指定成员 = 主循环本体自己处理（Route 为空串，没有角色位）。
func TestDecideFallbackIsMainLoop(t *testing.T) {
	r := mustNew(t, Config{Members: testMembers()})
	d := r.Decide(context.Background(), nil, "随便说点什么")
	if d.Route != "" || d.Member != nil || d.Source != SourceFallback {
		t.Fatalf("决策 = %+v，想空 Route/fallback", d)
	}
	if d.Role != "" {
		t.Fatalf("本体不该有角色位，得到 %q", d.Role)
	}
}

// 工具面求交：声明白名单里父看不见的项被挡掉并**如实报告**（不静默丢）。
func TestResolveNarrowsAndReports(t *testing.T) {
	parent := tool.NewRegistry()
	for _, name := range []string{"read", "write", "grep"} {
		if err := parent.Register(fakeTool{name: name}); err != nil {
			t.Fatalf("Register: %v", err)
		}
	}
	parent.SetVisibility(func(name string) bool { return name != "write" })

	view, dropped := Resolve(parent, []string{"read", "write", "grep", "missing"})
	if got := strings.Join(view.Names(), ","); got != "read,grep" {
		t.Fatalf("视图 = %q, want read,grep", got)
	}
	if strings.Join(dropped, ",") != "write,missing" {
		t.Fatalf("诊断 = %v, want [write missing]", dropped)
	}

	// nil 声明 = 不收窄（父注册表本身）。
	same, none := Resolve(parent, nil)
	if same != parent || none != nil {
		t.Fatalf("nil 声明不该收窄")
	}
	// 空切片 = 显式不给工具（审计成员）。
	empty, _ := Resolve(parent, []string{})
	if len(empty.Names()) != 0 {
		t.Fatalf("空声明应当没有工具，得到 %v", empty.Names())
	}
}

// 审计信任范围只能收窄：被审计门挡下的声明进诊断，生效集合是交集。
func TestTrustScopeNarrowsOnly(t *testing.T) {
	audit := func(name string) bool { return name == "read" || name == "grep" }
	eff, denied := TrustScope([]string{"read", "shell"}, audit)
	if !eff["read"] || eff["shell"] {
		t.Fatalf("生效集合 = %v, want 只有 read", eff)
	}
	if strings.Join(denied, ",") != "shell" {
		t.Fatalf("被挡 = %v, want [shell]", denied)
	}
	if eff, denied := TrustScope(nil, audit); eff != nil || denied != nil {
		t.Fatalf("未声明 = 不参与判定，得到 %v / %v", eff, denied)
	}
}

// errTest 是个普通错误（避免为一行断言引入 errors 包的额外依赖面）。
type errTest string

func (e errTest) Error() string { return string(e) }