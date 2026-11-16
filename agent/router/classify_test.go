package router

import (
	"context"
	"strings"
	"testing"

	"github.com/puras/mos/llm"
)

// replyModel 是只回一段固定文本的假模型（分类器测试不需要真模型）。
type replyModel struct {
	reply string
	err   error
	req   *llm.Request
}

func (m *replyModel) Chat(_ context.Context, req *llm.Request) (*llm.Response, error) {
	m.req = req
	if m.err != nil {
		return nil, m.err
	}
	return &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: m.reply}}, nil
}

func (m *replyModel) ChatStream(ctx context.Context, req *llm.Request, _ func(llm.StreamChunk) error) (*llm.Response, error) {
	return m.Chat(ctx, req)
}

func (m *replyModel) Capabilities() llm.Capability { return 0 }

// parseRoute 逐级放宽：裸 JSON → 剥围栏 → 抠花括号片段；都不成返回空串。
func TestParseRoute(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"裸 JSON", `{"route":"coder"}`, "coder"},
		{"代码围栏", "```json\n{\"route\":\"coder\"}\n```", "coder"},
		{"围栏无语言标记", "```\n{\"route\":\"chat\"}\n```", "chat"},
		{"前后带客套话", `好的，我选这个：{"route":"coder"} 就它了`, "coder"},
		{"字段为空", `{"route":""}`, ""},
		{"不是 JSON", `我觉得应该给 coder`, ""},
		{"空输出", `   `, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := parseRoute(c.raw); got != c.want {
				t.Fatalf("parseRoute(%q) = %q, want %q", c.raw, got, c.want)
			}
		})
	}
}

// 提示词在装配期渲染一次：成员名、角色位、一句话职责都在里面，且逐字稳定
// （同配置两次构造得到同一段文本，利 prompt cache）。
func TestNewLLMClassifierRendersStaticPrompt(t *testing.T) {
	members := testMembers()
	c1, err := NewLLMClassifier(&replyModel{}, members)
	if err != nil {
		t.Fatalf("NewLLMClassifier: %v", err)
	}
	c2, _ := NewLLMClassifier(&replyModel{}, members)
	if c1.prompt != c2.prompt {
		t.Fatal("同一份成员表应渲染出同一段提示词")
	}
	for _, want := range []string{"coder", "executor", "改代码", `{"route":"<成员名>"}`} {
		if !strings.Contains(c1.prompt, want) {
			t.Fatalf("提示词缺 %q:\n%s", want, c1.prompt)
		}
	}
}

// 装配期校验：缺模型 / 成员表为空 / 成员没名字都要报错。
func TestNewLLMClassifierValidates(t *testing.T) {
	if _, err := NewLLMClassifier(nil, testMembers()); err == nil {
		t.Fatal("缺模型应当报错")
	}
	if _, err := NewLLMClassifier(&replyModel{}, nil); err == nil {
		t.Fatal("空成员表应当报错")
	}
	if _, err := NewLLMClassifier(&replyModel{}, []Member{{Name: " "}}); err == nil {
		t.Fatal("空成员名应当报错")
	}
}

// Classify：合法名字原样返回；未声明的名字降级成空串（路由层走 fallback）；
// 模型报错原样上抛（由路由层记原因并回落）。
func TestLLMClassifierClassify(t *testing.T) {
	members := testMembers()
	// 请求的温度与上限固定：分类要确定性。
	m := &replyModel{reply: `{"route":"coder"}`}
	c, err := NewLLMClassifier(m, members)
	if err != nil {
		t.Fatalf("NewLLMClassifier: %v", err)
	}
	got, err := c.Classify(context.Background(), "帮我改个 bug", nil)
	if err != nil || got != "coder" {
		t.Fatalf("Classify = %q / %v, want coder", got, err)
	}
	if m.req == nil || m.req.Temperature == nil || *m.req.Temperature != 0 {
		t.Fatalf("分类请求应当温度为 0: %+v", m.req)
	}
	if m.req.MaxTokens == nil || *m.req.MaxTokens > 128 {
		t.Fatalf("分类请求应当限制输出长度: %+v", m.req.MaxTokens)
	}
	// 最后一条消息是这一轮的输入（提示词是固定的 system 段）。
	last := m.req.Messages[len(m.req.Messages)-1]
	if last.Role != llm.RoleUser || last.Content != "帮我改个 bug" {
		t.Fatalf("末条消息 = %+v", last)
	}

	unknown := &replyModel{reply: `{"route":"ghost"}`}
	c2, _ := NewLLMClassifier(unknown, members)
	if got, err := c2.Classify(context.Background(), "随便", nil); err != nil || got != "" {
		t.Fatalf("未声明名应当降级成空串，得到 %q / %v", got, err)
	}

	broken := &replyModel{err: errTest("上游 502")}
	c3, _ := NewLLMClassifier(broken, members)
	if _, err := c3.Classify(context.Background(), "随便", nil); err == nil {
		t.Fatal("模型报错应当上抛")
	}
}

// 分类器与路由的联调：模型给出的名字走 classifier 来源，日志里可查。
func TestRouterWithLLMClassifier(t *testing.T) {
	cl, err := NewLLMClassifier(&replyModel{reply: "```json\n{\"route\":\"coder\"}\n```"}, testMembers())
	if err != nil {
		t.Fatalf("NewLLMClassifier: %v", err)
	}
	r := mustNew(t, Config{Members: testMembers(), Fallback: "chat", Classifier: cl})
	d := r.Decide(context.Background(), nil, "这段逻辑读起来别扭")
	if d.Route != "coder" || d.Source != SourceClassifier {
		t.Fatalf("决策 = %+v，想 coder/classifier", d)
	}
	if !r.HasClassifier() {
		t.Fatal("HasClassifier 应当为 true")
	}
}