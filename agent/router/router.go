// Package router 是 Coordinator 的意图路由与编排拓扑（FR-D1），以及三权分离
// 的角色声明（FR-D2）。
//
// # 为什么是「成员」而不是「循环」
//
// 旧架构（main_bak1015:agent/router）路由的是**驱动**（react / plan-execute /
// reflection / scripted）。当前树只有 react 一种循环，路由到驱动就是单元素
// 集合上的决策——零信息量、无法证伪。本包路由的是**成员（Member）**：一个
// 「谁来做这一轮」的声明，彼此真正不同的地方是**职责说明、工具面、审计信任
// 范围**（这三样当前树都能落地）。
//
// # 拓扑
//
// 监督者／层次化（PRD FR-D1「拓扑先监督者/层次化」）：`Config.Fallback` 是
// 监督者本体（通常就是主循环——它自己也持有 `subagent__*`，可以继续往下派），
// 成员是专家——规则命中就直达，不必先花一轮让模型自己想。
//
// # 决策顺序（确定性优先，可审计）
//
//  1. 规则硬路由：按成员**声明序**，任一关键词在输入里出现（大小写不敏感）
//     即选中——同样的输入同样的结果，事后可重算；
//  2. 分类器兜底：仅在规则未命中且装了分类器时调用；分类器报错或返回未声明
//     的名字一律回 fallback，**原因进决策**（`Detail`），不静默吞；
//  3. fallback：未声明时是「主循环本体」（`Route` 为空串）。
//
// 决策的落库由装配层交给驱动写在 `turn/start` 上（治理规则 ②：只增字段，
// 不加事件类型）。
package router

import (
	"context"
	"fmt"
	"strings"

	"github.com/puras/mos/llm"
	"github.com/puras/mos/tool"
)

// Role 是编排角色位（FR-D2 三权分离）。
//
// 角色位**必须显式声明**：空值装配期报错（没写就猜 executor，正是静默失效
// 的来源——「这三权分了个寂寞」）。
type Role string

const (
	// RoleManager 派发：决定这一轮谁来做（以及往下派给谁）。
	RoleManager Role = "manager"
	// RoleExecutor 执行：持有工具面，真正动手。
	RoleExecutor Role = "executor"
	// RoleAuditor 审计：只读评判，不执行任何工具（工具面必须为空）。
	RoleAuditor Role = "auditor"
)

// Source 是路由决策的来源（日志里有来源，才谈得上「可审计」）。
type Source string

const (
	// SourceRule 命中宿主声明的关键词规则（确定性，可复算）。
	SourceRule Source = "rule"
	// SourceClassifier 分类器判定的成员。
	SourceClassifier Source = "classifier"
	// SourceFallback 规则与分类器都没定，走了 fallback。
	SourceFallback Source = "fallback"
)

// Member 是一个可被派发的成员：角色位 + 职责 + 工具面 + 审计信任范围。
//
// 装配期固定（对齐技能与子代理的既有纪律）：不做运行期热改，要换就重建
// 装配产物——路由表的确定性是「可审计」的前提。
type Member struct {
	// Name 是稳定标识（同一个 Router 内唯一）。日志里记的就是它。
	Name string
	// Role 是角色位（三选一，必填）。
	Role Role
	// Description 是一句话职责：进分类器提示词，也进 Describe() 快照。
	Description string
	// Instructions 是职责说明（追加到系统提示词；空 = 不追加）。
	//
	// 它必须**静态**：装配期渲染一次，同一成员每轮逐字节一致（prompt cache）。
	Instructions string
	// Tools 是工具面白名单。
	//
	// nil = 不收窄（继承父可见集）；**空切片 = 不给工具**（显式声明「这个
	// 角色不动手」，例如 auditor）。与父可见集求交（deny 优先）——声明不能
	// 放大宿主策略（对齐 §3.18 拍板 ③）。
	Tools []string
	// Keywords 是规则硬路由的关键词（大小写不敏感包含匹配）。
	Keywords []string
	// Trust 是该成员产出里「配得上事实」的工具名（审计信任范围）。
	//
	// 只能**收窄**装配层注入的审计门（求交 + 诊断），不能放大——同一条
	// 纪律：声明不能放大宿主策略。nil = 用审计门原样判定。
	Trust []string
}

// Config 是路由器装配配置（零值不可用：至少一个成员）。
type Config struct {
	// Members 是成员表（声明序即规则优先级）。
	Members []Member
	// Fallback 是规则与分类器都没命中时的成员名。
	//
	// 空 = **主循环本体**（决策里 Route 为空串）：监督者自己处理这一轮。
	Fallback string
	// Classifier 是意图分类器（可选，nil = 只有规则 + fallback）。
	//
	// 每轮多一次模型调用是宿主的选择（成本 vs 模糊输入的识别率），框架不
	// 替宿主默认打开。
	Classifier Classifier
}

// Router 是装配好的路由器：成员表 + fallback + 分类器。无状态，可并发复用。
type Router struct {
	members    []*Member
	byName     map[string]*Member
	fallback   string
	classifier Classifier
	warnings   []string
}

// Decision 是一次路由决策（落日志的载荷来源）。
//
// 没有「无来源」的决策：`Source` 永远是三档之一。`Route` 为空串表示主循环
// 本体（fallback 未指定成员）。
type Decision struct {
	// Route 是命中的成员名（空 = 主循环本体）。
	Route string
	// Role 是成员的角色位（Route 为空时也为空——本体没有声明角色）。
	Role Role
	// Source 是决策来源（rule / classifier / fallback）。
	Source Source
	// Rule 是命中的关键词原文（仅 Source == SourceRule 时有值）。
	Rule string
	// Detail 是「为什么走 fallback」的说明（分类器报错、返回未知名等）。
	Detail string
	// Member 是命中的成员（Route 为空时为 nil）。
	Member *Member
}

// New 装配路由器并校验成员表（fail-closed：非法配置装配期就报错）。
//
// 运行期才发现配置非法，只会表现为「路由静默不生效」——那比报错难查得多。
func New(cfg Config) (*Router, error) {
	r := &Router{
		byName:     make(map[string]*Member, len(cfg.Members)),
		fallback:   strings.TrimSpace(cfg.Fallback),
		classifier: cfg.Classifier,
	}
	if len(cfg.Members) == 0 {
		return nil, fmt.Errorf("router: 至少需要一个成员（fail-closed）")
	}
	for i := range cfg.Members {
		m := cfg.Members[i]
		m.Name = strings.TrimSpace(m.Name)
		if m.Name == "" {
			return nil, fmt.Errorf("router: 第 %d 个成员没有名字（fail-closed）", i+1)
		}
		if _, dup := r.byName[m.Name]; dup {
			return nil, fmt.Errorf("router: 成员名 %q 重复（fail-closed）", m.Name)
		}
		switch m.Role {
		case RoleManager, RoleExecutor, RoleAuditor:
		case "":
			return nil, fmt.Errorf("router: 成员 %q 没有声明角色位（manager / executor / auditor，fail-closed）", m.Name)
		default:
			return nil, fmt.Errorf("router: 成员 %q 的角色位 %q 未知（manager / executor / auditor）", m.Name, string(m.Role))
		}
		// 审计不动手：auditor 带工具面 = 既当裁判又当运动员。
		if m.Role == RoleAuditor && len(m.Tools) > 0 {
			return nil, fmt.Errorf("router: 审计成员 %q 声明了 %d 个工具——审计只读评判，不执行工具（fail-closed）", m.Name, len(m.Tools))
		}
		for _, kw := range m.Keywords {
			if strings.TrimSpace(kw) == "" {
				return nil, fmt.Errorf("router: 成员 %q 的规则里有空关键词（空规则永远命中，等于吞掉后面所有规则）", m.Name)
			}
		}
		// 信任一个自己拿不到的工具 = 声明自相矛盾。Tools 为 nil（继承全部
		// 可见集）时无从校验，跳过。
		if len(m.Tools) > 0 {
			owned := make(map[string]bool, len(m.Tools))
			for _, name := range m.Tools {
				owned[strings.TrimSpace(name)] = true
			}
			for _, name := range m.Trust {
				if !owned[strings.TrimSpace(name)] {
					return nil, fmt.Errorf("router: 成员 %q 信任的工具 %q 不在自己的工具面里（声明自相矛盾，fail-closed）", m.Name, name)
				}
			}
		}
		copied := m
		r.members = append(r.members, &copied)
		r.byName[copied.Name] = &copied
	}
	if r.fallback != "" {
		if _, ok := r.byName[r.fallback]; !ok {
			return nil, fmt.Errorf("router: fallback 成员 %q 未声明（fail-closed）", r.fallback)
		}
	}
	return r, nil
}

// Resolve 解析成员的工具面视图：按声明白名单与父可见集求交，返回新注册表
// 与被挡掉的声明项（诊断用）。
//
// 它在这里而不是在装配层，是因为「声明不能放大宿主策略」是成员声明的一部分
// 语义；谁造成员的工具面都得走这条路。装配层拿到声明后调它即可。nil 声明
// 表示不收窄（返回父注册表本身）。
func Resolve(parent *tool.Registry, declared []string) (*tool.Registry, []string) {
	if declared == nil {
		return parent, nil
	}
	child := tool.NewRegistry()
	visible := map[string]bool{}
	if parent != nil {
		for _, name := range parent.Visible() {
			visible[name] = true
		}
	}
	var dropped []string
	kept := make(map[string]bool, len(declared))
	for _, raw := range declared {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if kept[name] {
			continue
		}
		if parent == nil || !visible[name] {
			// 未注册，或被宿主策略／deferred 未激活挡在可见集外——声明拿不到
			// 它（deny 优先）。不静默丢：宿主得知道自己的声明没生效。
			dropped = append(dropped, name)
			continue
		}
		t, ok := parent.Get(name)
		if !ok {
			dropped = append(dropped, name)
			continue
		}
		kept[name] = true
		// 注册表内名字唯一（来源是父注册表），重复注册不可能发生。
		_ = child.Register(t)
	}
	return child, dropped
}

// Decide 做一次路由决策。
//
// 顺序：规则（声明序，先命中先选）→ 分类器（可选的兜底）→ fallback。
// 分类器报错或给出未声明的名字**不致命**：路由有确定性的 fallback，兜底失败
// 不该让整轮跑不起来；但原因一定进 Detail——「为什么没按规则走」必须可查。
func (r *Router) Decide(ctx context.Context, history []llm.Message, input string) Decision {
	if r == nil {
		return Decision{Source: SourceFallback}
	}
	lower := strings.ToLower(input)
	for _, m := range r.members {
		for _, kw := range m.Keywords {
			if strings.Contains(lower, strings.ToLower(kw)) {
				return Decision{Route: m.Name, Role: m.Role, Source: SourceRule, Rule: kw, Member: m}
			}
		}
	}
	var detail string
	if r.classifier != nil {
		name, err := r.classifier.Classify(ctx, input, history)
		switch {
		case err != nil:
			detail = "分类器调用失败，已回落 fallback: " + err.Error()
		case strings.TrimSpace(name) == "":
			detail = "分类器没有给出可识别的成员，已回落 fallback"
		default:
			if m, ok := r.byName[strings.TrimSpace(name)]; ok {
				return Decision{Route: m.Name, Role: m.Role, Source: SourceClassifier, Member: m}
			}
			detail = fmt.Sprintf("分类器给出未声明的成员 %q，已回落 fallback", strings.TrimSpace(name))
		}
	}
	if m, ok := r.byName[r.fallback]; ok {
		return Decision{Route: m.Name, Role: m.Role, Source: SourceFallback, Member: m, Detail: detail}
	}
	return Decision{Route: "", Source: SourceFallback, Detail: detail}
}

// Member 按名字取成员（不存在返回 nil, false）。
func (r *Router) Member(name string) (*Member, bool) {
	if r == nil {
		return nil, false
	}
	m, ok := r.byName[name]
	return m, ok
}

// Members 返回成员表（声明序）的副本。
func (r *Router) Members() []Member {
	if r == nil {
		return nil
	}
	out := make([]Member, 0, len(r.members))
	for _, m := range r.members {
		out = append(out, *m)
	}
	return out
}

// Fallback 返回 fallback 成员名（空 = 主循环本体）。
func (r *Router) Fallback() string {
	if r == nil {
		return ""
	}
	return r.fallback
}

// HasClassifier 报告是否装了分类器（`Describe()` 快照用）。
func (r *Router) HasClassifier() bool { return r != nil && r.classifier != nil }

// TrustScope 计算成员的有效审计信任范围：声明 ∩ 审计门（只能收窄）。
//
// audit 是装配层的审计门（`agent.Auditor.Trusted`）。返回的有效集合与「被
// 审计门挡掉的声明项」——被挡不是错误（收窄是正确行为），但宿主得看得见
// 自己的声明没生效。声明为空时返回 nil（用审计门原样判定）。
func TrustScope(declared []string, audit func(toolName string) bool) (map[string]bool, []string) {
	if len(declared) == 0 {
		return nil, nil
	}
	effective := make(map[string]bool, len(declared))
	var denied []string
	for _, raw := range declared {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if audit == nil || !audit(name) {
			denied = append(denied, name)
			continue
		}
		effective[name] = true
	}
	return effective, denied
}