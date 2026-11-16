// MoS 路由与三权分离示例：每轮先定「派给谁」，再按成员的职责与工具面干活。
//
// 装配只有一段关键代码（Router + 成员表），其余是宿主的活：
//   - 成员表是**声明**：角色位（manager / executor / auditor）+ 一句话职责 +
//     职责说明 + 工具面白名单 + 路由关键词（+ 可选的审计信任范围）；
//   - 每轮决策顺序：关键词规则（确定性，可复算）→ 分类器（可选兜底，本例不装）
//     → fallback（监督者本体）；
//   - 决策落 `turn/start.route`（`source` 恒为 rule / classifier / fallback 之一），
//     日志里能回答「这一轮给了谁、凭什么」；
//   - 成员的职责说明追加进系统提示词，工具面按白名单收窄——**审计角色拿不到
//     任何工具**（三权分离靠结构，不靠文档措词）。
//
// 跑法（示例不读 .env，环境变量自己导出——配置来源归宿主）：
//
//	cd examples/router
//	export MOS_PROVIDER=openai OPENAI_API_KEY=sk-...
//	export MOS_MODEL=gpt-4o-mini
//	go run .                      # 跑三条内置输入，规则命中 / fallback 两路都走一遍
//	go run . "帮我改代码：加一行用法"
package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/puras/mos"
	"github.com/puras/mos/agent/router"
	"github.com/puras/mos/filesystem"
	"github.com/puras/mos/llm"
	"github.com/puras/mos/session"
	"github.com/puras/mos/tool"
	"github.com/puras/mos/tool/builtin"
)

func main() {
	var model llm.ChatModel
	if !hasAPIKey() {
		// 没凭据就用地本地演示模型：不联网、不发工具调用，只把「路由 → 提示词／
		// 工具面 → 决策落库」这条链路跑完。装真模型后成员会按职责自主用工具。
		fmt.Println("[提示] 未发现 API Key，使用本地演示模型（只验路由，不验模型表现）")
		model = demoModel{}
	} else {
		var err error
		model, err = newModel()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}

	// 工具：先注册到父注册表，再由成员的工具面白名单**求交**收窄。
	reg := tool.NewRegistry()
	for _, tl := range builtin.Default() {
		if err := reg.Register(tl); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	workdir, err := filepath.Abs(".")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	roots := filesystem.NewRootSet([]string{workdir}, []string{workdir})
	fileTools, err := builtin.ToolsInRoots(roots)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	for _, tl := range fileTools {
		if err := reg.Register(tl); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}

	a, err := mos.New(mos.Config{
		Model:   model,
		Tools:   reg,
		WorkDir: workdir,
		// 把同一份活根集合（文件工具的 jail）交给装配层：文件根就变成
		// 运行期可变的（模型申请 grant_access、人批准后新根立即生效）。
		Roots: roots,
		SystemPrompt: "你是团队的协调者。每轮会有一个成员接手，按它这一轮的职责做事；" +
			"结论要有证据（读到的文件内容、命令输出），没证据就说不确定。",
		Router: &mos.RouterConfig{
			Members: []router.Member{
				{
					// 派发位：决定做什么、按什么顺序，自己不动手（工具面为空）。
					Name:         "lead",
					Role:         router.RoleManager,
					Description:  "拆任务、定顺序、决定谁能做",
					Instructions: "你这一轮负责拆解与派发：说清要做什么、按什么顺序做，不要直接改文件。",
					Tools:        []string{},
					Keywords:     []string{"先规划", "拆一下"},
				},
				{
					// 执行位：持工具面，真正动手。
					Name:         "coder",
					Role:         router.RoleExecutor,
					Description:  "读写文件、改代码、跑检索",
					Instructions: "你这一轮负责动手：改之前先读，结论要指向具体文件与行。",
					Tools:        []string{"read", "write", "edit", "grep", "glob", "ls"},
					Keywords:     []string{"改代码", "修 bug", "写个"},
					// 审计信任范围：只有只读工具的输出能当事实进 TaskState。
					Trust: []string{"read", "grep", "glob", "ls"},
				},
				{
					// 审计位：只读评判，工具面必须为空（装配期会校验）。
					Name:         "auditor",
					Role:         router.RoleAuditor,
					Description:  "只读评判：结论站不站得住、缺什么证据",
					Instructions: "你这一轮只做评判：依据会话里已有的证据，指出哪些结论站得住、哪些缺证据；不要请求工具。",
					Tools:        []string{},
				},
			},
			// 规则与分类器都没命中 → 监督者本体（lead）接。
			Fallback: "lead",
		},
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer func() { _ = a.Close() }()

	// Describe() 是装配快照：成员表、fallback、分类器有无、审计门，以及
	// **声明了却没生效**的部分（工具不在可见集 / 信任被审计门收窄）。
	fmt.Print(a.Describe())

	queries := os.Args[1:]
	if len(queries) == 0 {
		queries = []string{
			"先规划一下：给这个仓库加一个 examples/router 的用法说明",
			"帮我改代码：在 README 的示例表里加一行",
			"今天这根曲线为什么涨", // 谁都不对口 → fallback（监督者本体接）
		}
	}
	for i, q := range queries {
		// 每次输入一个独立会话：示例要展示三条输入各自的路由各是什么。
		sess := session.New(fmt.Sprintf("router-demo-%d", i+1), nil)
		fmt.Printf("\n>>> %s\n", q)
		reply, err := a.Run(context.Background(), sess, q)
		if err != nil {
			fmt.Fprintf(os.Stderr, "轮次失败: %v\n", err)
			continue
		}
		printRoute(sess)
		fmt.Println(reply)
		// 外置任务状态：事实只来自成员信任范围内的只读工具输出。
		fmt.Printf("[状态] %s\n", strings.ReplaceAll(a.TaskState(sess).Snapshot(), "\n", " / "))
	}
}

// printRoute 从会话日志里读回本轮的路由决策（决策可回放，不靠内存态）。
func printRoute(sess *session.Session) {
	for _, ev := range sess.Events() {
		if ev.Kind != session.EventTurnStart || ev.Route == nil {
			continue
		}
		r := ev.Route
		line := fmt.Sprintf("[路由] %s（%s）", r.Name, r.Role)
		switch r.Source {
		case "rule":
			line += fmt.Sprintf(" ← 规则命中 %q", r.Rule)
		case "classifier":
			line += " ← 分类器判定"
		default:
			line += " ← fallback"
			if r.Detail != "" {
				line += "（" + r.Detail + "）"
			}
		}
		fmt.Println(line)
		return
	}
	fmt.Println("[路由] 未装路由器（本轮由主循环本体处理）")
}

// env 读环境变量，空则用默认值。
func env(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

// hasAPIKey 看当前协议对应的那把钥匙在不在。
func hasAPIKey() bool {
	keyEnv := mos.APIKeyEnv(env("MOS_PROVIDER", "openai"))
	return keyEnv != "" && strings.TrimSpace(os.Getenv(keyEnv)) != ""
}

// newModel 按环境变量造真模型（配置来源归宿主，示例不读 .env）。
func newModel() (llm.ChatModel, error) {
	provider := env("MOS_PROVIDER", "openai")
	return mos.NewModel(mos.ModelConfig{
		Provider: provider,
		APIKey:   os.Getenv(mos.APIKeyEnv(provider)),
		BaseURL:  env("MOS_BASE_URL", ""),
		Model:    env("MOS_MODEL", "gpt-4o-mini"),
		Retry:    llm.RetryPolicy{MaxAttempts: 3},
	})
}

// demoModel 是确定性的本地演示模型：固定回一句话、从不发工具调用。
type demoModel struct{}

func (demoModel) Chat(_ context.Context, req *llm.Request) (*llm.Response, error) {
	// 把这一轮的系统提示词末尾（成员职责段）摘一句回来，能看出路由确实生效了。
	hint := "（演示模型）本轮已接手，未调用任何工具。"
	for _, m := range req.Messages {
		if m.Role == llm.RoleSystem && strings.Contains(m.Content, "## 本轮职责") {
			if i := strings.LastIndex(m.Content, "## 本轮职责"); i >= 0 {
				hint += "系统提示词里的职责段：" + strings.SplitN(m.Content[i:], "\n", 2)[0]
			}
		}
	}
	return &llm.Response{
		Message:      llm.Message{Role: llm.RoleAssistant, Content: hint},
		FinishReason: "stop",
	}, nil
}

func (m demoModel) ChatStream(ctx context.Context, req *llm.Request, emit func(llm.StreamChunk) error) (*llm.Response, error) {
	resp, err := m.Chat(ctx, req)
	if err != nil {
		return nil, err
	}
	if err := emit(llm.StreamChunk{Delta: resp.Message.Content, FinishReason: resp.FinishReason}); err != nil {
		return nil, err
	}
	return resp, nil
}

func (demoModel) Capabilities() llm.Capability { return 0 }