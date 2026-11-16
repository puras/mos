package mos

import (
	"context"
	"fmt"
	"strings"

	"github.com/puras/mos/agent"
	"github.com/puras/mos/agent/driver"
	"github.com/puras/mos/agent/router"
	"github.com/puras/mos/llm"
	"github.com/puras/mos/session"
)

// RouterConfig 是 Coordinator 路由与角色成员表的装配参数（FR-D1 + FR-D2）。
//
// 成员表**装配期固定**（不做运行期热改）：路由的确定性是「可审计」的前提，
// 要换就重建 Agent。每轮由装配层决定「派给谁」，决策写进 turn/start.route
// ——日志里能回答「这一轮给了谁、凭什么」。
//
// 零值不可用（至少要一个成员）：置了它却写不出成员表，装配期报错。
type RouterConfig struct {
	// Members 是成员表（声明序即规则优先级）。
	Members []router.Member
	// Fallback 是规则与分类器都没命中时的成员名（空 = 主循环本体自己处理）。
	Fallback string
	// Classifier 是意图分类器（nil = 只有规则 + fallback）。
	//
	// 每轮多一次模型调用是宿主的选择（成本 vs 模糊输入的识别率），框架不替
	// 宿主默认打开。用同一份成员表造分类器：RouterConfig.NewClassifier。
	Classifier router.Classifier
}

// NewClassifier 用**同一份成员表**造 LLM 意图分类器（省得宿主抄两遍）。
//
//	classifier, err := cfg.Router.NewClassifier(model)
//	cfg.Router.Classifier = classifier
func (c RouterConfig) NewClassifier(model llm.ChatModel) (*router.LLMClassifier, error) {
	return router.NewLLMClassifier(model, c.Members)
}

// wireRouter 装配路由器与角色成员表（FR-D1 + FR-D2）。
//
// 必须在 SetPolicy **之后**调用：成员工具面要与**已生效的可见性**求交
// （声明不能放大宿主策略，§3.18 拍板 ③）。
func (a *Agent) wireRouter(cfg *Config) error {
	// 审计门（FR-D2）：nil = 默认只读白名单门（空名单 = 全不信任的
	// fail-closed 语义在审计门内部）。
	if cfg.Auditor != nil {
		a.auditor = cfg.Auditor
		a.auditorSet = true
	} else {
		a.auditor = agent.NewDefaultAuditor()
	}
	if cfg.Router == nil {
		return nil
	}
	r, err := router.New(router.Config{
		Members:    cfg.Router.Members,
		Fallback:   cfg.Router.Fallback,
		Classifier: cfg.Router.Classifier,
	})
	if err != nil {
		return err
	}
	a.router = r
	a.memberTrust = make(map[string]map[string]bool, len(cfg.Router.Members))
	for _, m := range r.Members() {
		// 工具面求交：声明了父可见集里没有的工具 → 如实进诊断，不静默丢。
		// （deferred 未激活的也在此列：声明它等于声明「搜到之前就能用」，
		// 那不是事实。）
		if m.Tools != nil {
			_, dropped := router.Resolve(a.tools, m.Tools)
			for _, name := range dropped {
				a.routeWarnings = append(a.routeWarnings, fmt.Sprintf(
					"成员 %q 声明的工具 %q 不在当前可见集里（策略挡掉或 deferred 未激活），已从工具面移除",
					m.Name, name))
			}
		}
		// 审计信任范围：只能收窄审计门（求交）；被挡的声明进诊断。
		eff, denied := router.TrustScope(m.Trust, a.auditor.Trusted)
		for _, name := range denied {
			a.routeWarnings = append(a.routeWarnings, fmt.Sprintf(
				"成员 %q 声明的审计信任 %q 被审计门挡下（声明只能收窄审计门，不能放大），已忽略",
				m.Name, name))
		}
		if len(m.Trust) > 0 {
			a.memberTrust[m.Name] = eff
		}
	}
	return nil
}

// applyRoute 把本轮的路由决策与成员差异写进运行上下文副本（FR-D1）。
//
// 三件事：决策（落日志）、职责说明（追加进系统提示词）、工具面（收窄视图）。
//
// **续跑不重新路由**：那一轮的决策已在日志里，重算会让同一轮出现两个决策，
// 还会换掉这一轮的工具面与提示词（对续跑语义是纯噪声）。
//
// 代价要说清：成员切换会让这一轮的**系统提示词前缀**变化，prompt cache 的
// 系统段因此失效一轮（与技能激活同理，是「换职责」的必然代价）。
func (a *Agent) applyRoute(ctx context.Context, rt *driver.RunContext, sess *session.Session, input string) {
	if a.router == nil || rt.Resume != nil {
		return
	}
	d := a.router.Decide(ctx, sess.Messages(), input)
	rt.Route = &session.RouteEvent{
		Name:   d.Route,
		Role:   string(d.Role),
		Source: string(d.Source),
		Rule:   d.Rule,
		Detail: d.Detail,
	}
	if d.Member == nil {
		return
	}
	rt.SystemPrompt = withMemberInstructions(rt.SystemPrompt, d.Member)
	if d.Member.Tools != nil {
		view, _ := router.Resolve(a.tools, d.Member.Tools)
		rt.Tools = view
	}
}

// withMemberInstructions 把成员的职责说明追加到系统提示词末尾。
//
// 追加而不是替换：基础提示词（身份 / 项目约定 / 工具指引）对每个成员都成立，
// 成员只补「这一轮你负责什么」。空说明 = 原样返回（零开销）。
func withMemberInstructions(base string, m *router.Member) string {
	body := strings.TrimSpace(m.Instructions)
	if body == "" {
		return base
	}
	block := "## 本轮职责：" + m.Name
	if m.Role != "" {
		block += "（" + string(m.Role) + "）"
	}
	block += "\n" + body
	if strings.TrimSpace(base) == "" {
		return block
	}
	return base + "\n\n" + block
}

// TaskState 从会话日志复算外置任务状态（FR-D2）：已验证事实 + 状态机。
//
// 与 session.DeriveTaskState 的区别在一个维度：装了路由器时，事实按**产生它的
// 那一轮派给了谁**独立判定——成员 A 的信任范围不能把成员 B 的输出升格为事实
// （审计不变式对每个成员独立生效，NFR-5）。没装路由器时与旧版逐字等价。
//
// 它不存储：日志是唯一事实来源，随时可重算（Restore 后免费恢复，Persistence
// 不需要知道它的存在）。
func (a *Agent) TaskState(sess *session.Session) *session.TaskState {
	if sess == nil {
		return nil
	}
	gate := a.auditGate()
	return session.DeriveTaskStateScoped(sess.Events(), func(route, toolName string) bool {
		if !gate.Trusted(toolName) {
			return false
		}
		if a == nil {
			return true
		}
		scope, declared := a.memberTrust[route]
		if !declared {
			return true // 该成员没声明信任范围：审计门原样判定
		}
		return scope[toolName]
	})
}

// auditGate 返回审计门（nil 装配时用默认只读白名单门）。
func (a *Agent) auditGate() agent.Auditor {
	if a != nil && a.auditor != nil {
		return a.auditor
	}
	return agent.NewDefaultAuditor()
}

// describeRouter 是 Describe() 的「路由 / 角色 / 审计」段。
//
// 口径同全局：装了什么写、没装什么也写、宿主声明没生效的照样写。
func (a *Agent) describeRouter() string {
	var b strings.Builder
	switch {
	case a.router == nil:
		b.WriteString("  路由: 未装配（每轮都由主循环本体处理，turn/start 不带 route）\n")
	default:
		members := a.router.Members()
		fb := a.router.Fallback()
		if fb == "" {
			fb = "主循环本体"
		}
		classifier := "未装（只有规则 + fallback）"
		if a.router.HasClassifier() {
			classifier = "已装（规则未命中时调模型判定）"
		}
		fmt.Fprintf(&b, "  路由: 已装配 %d 个成员（fallback: %s；分类器: %s）\n", len(members), fb, classifier)
		for _, m := range members {
			desc := strings.TrimSpace(m.Description)
			if desc == "" {
				desc = "（未写一句话职责）"
			}
			tools := "继承父可见集"
			if m.Tools != nil {
				tools = fmt.Sprintf("工具 %d 个", len(m.Tools))
			}
			trust := "跟随审计门"
			if len(m.Trust) > 0 {
				trust = fmt.Sprintf("收窄到 %d 个", len(a.memberTrust[m.Name]))
			}
			fmt.Fprintf(&b, "    - %s [%s] %s（%s，规则 %d 条，审计信任 %s）\n",
				m.Name, string(m.Role), desc, tools, len(m.Keywords), trust)
		}
	}
	if a.auditorSet {
		b.WriteString("  审计门: 宿主自定义（事实按轮次的成员独立判定）\n")
	} else {
		b.WriteString("  审计门: 框架默认只读白名单（事实按轮次的成员独立判定）\n")
	}
	for _, w := range a.routeWarnings {
		fmt.Fprintf(&b, "    ⚠ %s\n", w)
	}
	return b.String()
}