// Package react 提供默认 ReAct 循环驱动（思考 → 行动 → 观察 → 收尾）。
//
// 一个 turn 内是内层循环：决策 → 产出作答则收尾，否则执行工具回填 → 再决策。
// 事件序列（单 turn）：
//
//	turn/start → user → (assistant → tool/call* → tool/result*)* → assistant → turn/end
//
// 不变量：assistant 的 ToolCalls 与随后的 tool/result 按 CallID 成对——投影出的
// 对话对模型始终是合法历史（缺 tool 消息会触发服务商报错）；
// 任何出错路径都以 turn/end 收尾，不留孤儿 turn。
//
// 收尾出口五个（reason 值域见 `session.Reason*`）：
//
//	completed  正常产出最终作答
//	max-tokens 至少一步触到输出上限（sticky：后续正常完成也不得降级）
//	terminated 扩展点请求终止本轮（显式决策，优先级高于 max-tokens）
//	aborted    本轮被取消（ctx 取消 / 超时）；其余失败走 error
//	error      其余失败（空回复、决策失败、压缩失败、落盘失败…）
package react

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/puras/mos/agent/approval"
	"github.com/puras/mos/agent/driver"
	"github.com/puras/mos/agent/execpath"
	"github.com/puras/mos/agent/hook"
	"github.com/puras/mos/llm"
	"github.com/puras/mos/planner"
	"github.com/puras/mos/session"
)

// ErrToolsUnsupported 表示模型请求了工具调用，但 RunContext 未装配工具注册表。
var ErrToolsUnsupported = errors.New("react: 模型请求工具调用，但 RunContext.Tools 未装配")

// ErrMaxDecisionRounds 表示单轮内决策次数耗尽仍未产出最终作答。
//
// 仅当宿主显式设置了 MaxDecisionRounds（>0）才可能发生；<=0 = 不限
// （S6 起的默认：上下文增长由压缩接管）。这是**保险丝**而非正常路径：
// 空转应由连续相同调用的提醒（advisory）打断，而不是烧到上限。
var ErrMaxDecisionRounds = errors.New("react: 单轮决策次数超出上限（工具可能在空转）")

// ErrNoAnswer 表示模型这一轮**没有给出可交付的答复**：既无正文，也无工具调用。
//
// 推理模型（DeepSeek-R1 一类）常把「下一步要做什么」写进思维链就收手——正文
// 空、工具调用也空。这**不是**一次正常完成：判据不能只看「有没有工具调用」，
// 还要看正文是否为空。fail-closed：宁可报错、让宿主提示人接手（发「继续」
// 还是换模型），也不把「静默的空回复」记成 completed——那种失败在日志里
// 没有错误、在界面上一切正常，是最难排查的一种。
//
// 事实照旧留痕：那一轮的 assistant 事件（思维链 + 用量）已经落库，宿主能
// 看到模型确实说过什么；只是这一轮**以失败收尾**，不冒充完成。
var ErrNoAnswer = errors.New("react: 模型没有给出最终答复")

// Driver 是 ReAct 循环驱动：无状态，可并发复用。
type Driver struct{}

// New 创建 ReAct 驱动。
func New() *Driver { return &Driver{} }

// Run 实现 driver.LoopDriver：执行一个 turn（可能含多次决策与工具执行）。
// 每步落日志；出错以 turn/end{reason:error} 收尾。
func (d *Driver) Run(ctx context.Context, rt *driver.RunContext, sess *session.Session, input string) (string, error) {
	turn := sess.NextTurn()

	if rt.Resume != nil {
		// **续跑模式**（FR-G3 / S9.2）：沿用被中断的那一轮，不开新轮、不记
		// 新的 user 消息（那一轮的输入已经在日志里）。先把悬空调用补完
		// （重走审批 → 执行 → 回填真实 tool/result），再进决策循环。
		turn = rt.Resume.Turn
		if turn == 0 {
			turn = sess.InterruptedTurn()
		}
		if turn == 0 {
			return "", ErrNothingToResume
		}
		if err := d.resumeCalls(ctx, rt, sess, turn, rt.Resume.Calls); err != nil {
			if errors.Is(err, ErrNothingToResume) {
				// 没有可续的：那一轮**别收尾**（它还挂着，宿主可以稍后续）。
				return "", err
			}
			return "", d.abort(ctx, sess, turn, err)
		}
	} else {
		// 记录本轮输入（投影即由此带上 user 消息）
		//
		// Route 是本轮的路由决策（FR-D1）：装配层已决定派给谁，这里只负责
		// 落库——决策进日志才可回放。nil = 未装路由器，事件与旧版逐字一致。
		if _, err := sess.Append(session.Event{Kind: session.EventTurnStart, Turn: turn, Route: rt.Route}); err != nil {
			return "", err
		}
		if _, err := sess.Append(session.Event{Kind: session.EventUser, Turn: turn, Text: input}); err != nil {
			return "", err
		}
	}

	var defs []llm.Tool
	if rt.Tools != nil {
		defs = rt.Tools.List()
		// 历史工具名并入（S7.3 兼底）：投影合法性要求历史里调过的工具仍在声明
		// 清单里（部分供应商对「历史 tool_call 的工具未声明」报错）。deferred
		// 激活态不跨进程，重启恢复后由投影反推：日志说它被用过，它就该在。
		used := map[string]bool{}
		for _, ev := range sess.Events() {
			if ev.Kind == session.EventAssistant {
				for _, c := range ev.ToolCalls {
					used[c.Name] = true
				}
			}
		}
		if len(used) > 0 {
			known := map[string]bool{}
			for _, def := range defs {
				known[def.Name] = true
			}
			var missing []string
			for name := range used {
				if !known[name] {
					missing = append(missing, name)
				}
			}
			if len(missing) > 0 {
				if _, err := rt.Tools.Activate(missing); err != nil {
					// 未注册的名字（幻觉工具）不在激活范围：跳过（Activate 对
					// 已知工具逐个生效，错误只在全部未注册时发生；这里防御性
					// 忽略，不阻断正常轮）。
					_ = err
				}
				defs = rt.Tools.List()
			}
		}
	}

	maxRounds := rt.MaxDecisionRounds // <=0 = 不限（压缩接管上下文增长）

	// 连续相同调用检测（DoomLoopGuard 最小版，advisory）：同一
	// (tool, 规整后的 args) 连续出现命中档位时，在该次 tool/result 末尾
	// 附加提醒，让模型改变策略或向用户说明。不拦、不改——只提醒。
	//
	// 配置非法会在装配期被 `RunContext.RepeatReminder.Validate()` 拦下
	// （驱动自身不重复校验：每轮重算一遍配置合法性是浪费）。
	reminder := rt.RepeatReminder.Normalized()
	var lastCallKey string
	var repeats int

	// hitMaxTokens 记录本轮**首次**触到输出上限的 finish_reason（空 = 没触顶）。
	//
	// sticky 语义：任一步触顶后，后续步骤正常完成也**不得**把本轮降级成
	// completed——被切开的输出是事实，不是成功。
	var hitMaxTokens string

	for round := 0; maxRounds <= 0 || round < maxRounds; round++ {
		// 声明清单每轮重取：工具集可能在上一批执行期间变了——
		// tool_search 激活了 deferred 工具、MCP 服务器换代、策略热替换改了
		// 可见性。变了就该让模型**马上**看见（对齐 PI：激活后下一次请求就
		// 声明），而不是等下一个 turn。
		//
		// 清单没变时重取不花钱、也不影响 prompt cache：请求字节一致，前缀
		// 缓存照常命中。
		if rt.Tools != nil {
			defs = rt.Tools.List()
		}
		action, err := decide(ctx, rt, sess, turn, defs)
		if err != nil {
			return "", d.abort(ctx, sess, turn, err)
		}

		// 装配缺口：要求了工具却没装注册表。先收尾再报错，且不写 assistant——
		// 否则日志里会留下带 ToolCalls 却无 tool/result 的非法历史。
		if action.HasToolCalls() && rt.Tools == nil {
			return "", d.abort(ctx, sess, turn, fmt.Errorf("%w: %s", ErrToolsUnsupported, action.ToolCalls[0].Name))
		}

		// 参数不是合法 JSON 的调用**先钉死**再落库：历史里只允许出现协议能
		// 表达的事实（见 sanitizeToolArgs）。落库与执行都用改写后的参数。
		invalidArgs := sanitizeToolArgs(action.ToolCalls)

		// 记录本次决策（作答或附带工具调用的思考），思维链与用量一并落库
		if err := appendAssistant(sess, turn, action); err != nil {
			return "", err
		}

		// 无工具调用 = 产出最终作答，收尾
		if !action.HasToolCalls() {
			// fail-closed：**空回复不是「完成」**。正文空（只有思维链）时若照旧
			// 记 completed，宿主与用户都以为这一轮正常结束——实测 mos-web 的
			// 83 个会话里有 12 轮如此，且日志里查不到任何错误。输出被截断
			// （finish_reason=length）把正文切光时同样落在这里，一并拦下。
			//
			// **顺序钉死：先判空回复（error），再判触顶（max-tokens）**。反了
			// 会把「只写了思维链就收手」掩盖成「被切开的完成」——空回复是更强的
			// 失败信号。
			if blankAnswer(action) {
				return "", d.abort(ctx, sess, turn, noAnswerError(action))
			}
			if truncatedFinish(action.FinishReason) && hitMaxTokens == "" {
				hitMaxTokens = action.FinishReason
			}
			if hitMaxTokens != "" {
				// 正文照旧交付（PI/DSH 同款：max-tokens 不是错误，是可观测事实），
				// 只是本轮不冒充 completed。
				if _, err := sess.Append(session.Event{
					Kind: session.EventTurnEnd, Turn: turn, Reason: session.ReasonMaxTokens,
					Error: maxTokensDetail(hitMaxTokens, action.FinishReason),
				}); err != nil {
					return "", err
				}
				return action.Content, nil
			}
			if _, err := sess.Append(session.Event{Kind: session.EventTurnEnd, Turn: turn, Reason: session.ReasonCompleted}); err != nil {
				return "", err
			}
			return action.Content, nil
		}

		// 先把 tool/call 按模型顺序全部落日志，再执行、再按序回填 tool/result
		// （Seq 连续可重放，见 docs/ARCHITECTURE.md 循环契约）
		for _, call := range action.ToolCalls {
			if _, err := sess.Append(session.Event{
				Kind: session.EventToolCall, Turn: turn, ToolCall: &call,
			}); err != nil {
				return "", err
			}
		}

		// 截断的输出带的工具调用**不可信**：参数可能是半截 JSON，甚至整个
		// 参数都没传到（finish 为空 = 适配器未收到结束信号——正常应已被
		// ErrStreamTruncated 拦下，这里是双保险）。fail-closed：不执行，逐条
		// 回填错误结果（保持 assistant↔tool/result 配对合法），模型可重新发起。
		if truncatedFinish(action.FinishReason) {
			if hitMaxTokens == "" {
				hitMaxTokens = action.FinishReason
			}
			for _, call := range action.ToolCalls {
				if _, err := sess.Append(session.Event{
					Kind: session.EventToolResult, Turn: turn,
					ToolResult: &session.ToolResult{
						CallID:  call.ID,
						Content: fmt.Sprintf("模型输出被截断（finish_reason=%s），此工具调用的参数可能不完整，已拒绝执行。请重新发起该调用", action.FinishReason),
						IsError: true,
						Code:    string(execpath.CodeTruncatedOutput),
					},
				}); err != nil {
					return "", err
				}
			}
			continue
		}

		// 执行统一走 execpath 通道（守卫裁决 / 调度 / 回填顺序的全库唯一语义）；
		// 驱动只负责把结果落成 tool/result 事件。参数非法的调用不执行，直接
		// 换一条失败回执（与合法调用的结果按模型序合并）。
		outcomes := executeCalls(ctx, rt, sess, turn, action.ToolCalls, invalidArgs)
		terminated := false
		for _, oc := range outcomes {
			content := oc.Content
			// 连续相同调用：计数并在命中档位时附提醒（advisory）。
			//
			// 比较用**规整后的参数**（键序无关）：模型把同一个调用的键换个顺序
			// 写是常事，按原文比较会把「完全相同的调用」算成两个——提醒也就
			// 永远不会触发。规整失败退回原文（宁可少提醒，不可误判）。
			key := oc.Call.Name + "\x00" + canonicalizeArgs(oc.Call.Args)
			if key == lastCallKey {
				repeats++
			} else {
				lastCallKey = key
				repeats = 1
			}
			if level := reminder.LevelFor(repeats); level > 0 {
				content += reminder.ReminderText(level, repeats, oc.Call.Name, oc.Call.Args)
			}
			if _, err := sess.Append(session.Event{
				Kind: session.EventToolResult, Turn: turn,
				ToolResult: &session.ToolResult{CallID: oc.Call.ID, Content: content, IsError: oc.IsError, Code: string(oc.Code)},
			}); err != nil {
				return "", err
			}
			if oc.Terminate {
				terminated = true
			}
		}
		// 扩展点请求终止本轮：收尾并返回本轮内容（不再回到决策器）。
		//
		// 优先级：显式决策（terminated）高于被动触顶（max-tokens）——前者是
		// 有人做了决定，后者是被上限切断；两者同时成立时先说「谁叫停了本轮」。
		if terminated {
			if _, err := sess.Append(session.Event{
				Kind: session.EventTurnEnd, Turn: turn, Reason: session.ReasonTerminated,
				Error: terminateDetail(outcomes),
			}); err != nil {
				return "", err
			}
			return action.Content, nil
		}
		// 回到循环顶部：把工具结果投影进历史，再让决策器决策
	}
	return "", d.abort(ctx, sess, turn, fmt.Errorf("%w: 已达 %d 次决策上限", ErrMaxDecisionRounds, maxRounds))
}

// abort 以失败原因收尾本轮并返回原错误（落盘失败时原样返回，收尾已尽力）。
//
// **分类分两种**：错误链里认得出「取消 / 超时」就是 aborted（外部叫停），
// 其余是 error（这一轮自己走不下去了）。宿主据此选提示语——把用户点停止
// 显示成「失败了」是不诚实的。取消原因仍写进详情。
//
// 详情一并落进 turn/end：分类说"为什么结束"，详情说"具体发生了什么"——
// 审计时能直接看出是模型不可用、证书过期还是守卫拦截，不必再去翻终端输出。
func (d *Driver) abort(ctx context.Context, sess *session.Session, turn int, cause error) error {
	cause = explainCancel(ctx, cause)
	reason := session.ReasonError
	if isCancellation(cause) {
		reason = session.ReasonAborted
	}
	_, _ = sess.Append(session.Event{
		Kind: session.EventTurnEnd, Turn: turn, Reason: reason,
		Error: session.ErrorDetail(cause),
	})
	return cause
}

// isCancellation 判断错误是不是「被取消 / 超时中止」：只有这两种才是外部叫停。
func isCancellation(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// maxTokensDetail 拼「本轮为何按触顶收尾」的详情。
//
// 两种情形要分清：本步就被切开（stepFinish 是截断信号），与「本轮早些的
// 步骤触过顶、本步虽正常完成也照样算截断」（sticky）。不写清的话，宿主看
// 到最后一步 finish_reason=stop 会怀疑框架记错了。
func maxTokensDetail(sticky, stepFinish string) string {
	if truncatedFinish(stepFinish) {
		return fmt.Sprintf("模型输出触到上限（finish_reason=%s）：正文照旧交付，但可能不完整", sticky)
	}
	return fmt.Sprintf("本轮较早的步骤已触到输出上限（finish_reason=%s）；本步虽正常完成，本轮仍按截断收尾（sticky）", sticky)
}

// explainCancel 在"这一轮是被取消的"时候，把取消原因接到错误前面。
//
// 裸的 context canceled 让宿主分不清是"用户点了停止""超时中止"还是
// "进程退出"——这里用 driver.CancelCause 解释（宿主用 context.WithCancelCause
// 取消时是它给的原因，否则是 RunWithCause 挂的兜底原因；ctx 超时到期时是
// context.DeadlineExceeded）。原始错误保留在后面（说清在哪一步被掐的），
// 错误链也保留（errors.Is 仍然认得出原始错误）。
func explainCancel(ctx context.Context, err error) error {
	if err == nil {
		return err
	}
	if !isCancellation(err) {
		return err
	}
	reason := driver.CancelCause(ctx)
	if reason == nil || errors.Is(reason, context.Canceled) {
		return err // 没有更具体的原因（普通 cancel）：保持原样
	}
	if strings.Contains(err.Error(), reason.Error()) {
		return err // 原因已经在错误里了，不重复写一遍
	}
	return fmt.Errorf("%w: %w", reason, err)
}

// terminateDetail 取出终止本轮那条调用的拒绝理由（作为 turn/end 的详情）。
// 理由已经在 tool/result 里落过一次，这里是给收尾事件补一句可读的来由。
func terminateDetail(outcomes []execpath.Outcome) string {
	for _, oc := range outcomes {
		if oc.Terminate {
			return oc.Content
		}
	}
	return ""
}

// blankAnswer 判断这次决策「什么也没说」：既无正文，也无工具调用。
//
// 空白正文按没有正文算（模型只吐了空白字符同样不算作答）。
func blankAnswer(a planner.Action) bool {
	return strings.TrimSpace(a.Content) == "" && !a.HasToolCalls()
}

// noAnswerError 构造「模型没有给出最终答复」的错误：分类（ErrNoAnswer）+
// 可读详情。详情带上**能帮人判断下一步**的三样：有没有思维链、结束原因
// （length = 输出被截断）、有没有工具调用——宿主据此提示「发继续」还是
// 「换模型」，而不是只显示一句「失败了」。
func noAnswerError(a planner.Action) error {
	var detail strings.Builder
	detail.WriteString("响应既无正文也无工具调用")
	if a.ReasoningContent != "" {
		detail.WriteString("（只有思维链）")
	}
	if a.FinishReason != "" {
		fmt.Fprintf(&detail, "；finish_reason=%s", a.FinishReason)
	}
	return fmt.Errorf("%w: %s", ErrNoAnswer, detail.String())
}

// truncatedFinish 判断停止原因是否意味着"输出被截断"。
//
// 只有**明确的**截断信号（length / max_tokens）才算——空值不算：空值现在
// 合法地表示"这个部署不报结束原因"（有些网关只发 message_stop / [DONE]，
// 不发 stop_reason / finish_reason；2026-10 事故后实测）。把空值当截断会把
// 这些部署的**所有**工具调用都拒掉。
//
// 代价：这类部署里"因 max_tokens 截断而残缺"的工具调用不会被这里拦，
// 但参数解析会在工具层失败（fail-closed，理由回填给模型）。
func truncatedFinish(finish string) bool {
	switch finish {
	case "length", "max_tokens":
		return true
	}
	return false
}

// sanitizeToolArgs 把「参数不是合法 JSON」的调用换成正立的空对象（就地改写
// calls），并返回 下标 → 原始（坏）参数。
//
// 为什么要在这里钉死：上游把输出截断时，finish_reason 仍可能是 tool_use，
// 而 tool_use 的 input JSON 末尾少一截（实测：少最后一个 `}`）。坏参数一旦
// 落进会话日志，历史就被污染，而且症状离原因很远——
//
//   - openai 协议：上游直接拒收后续每次请求（"arguments must be valid JSON"）；
//   - anthropic 协议：适配器序列化 assistant 消息时 json.Marshal 失败，于是
//     **整条消息被丢弃**，它随后的 tool_result 全部悬空，上游报
//     "tool result's tool id(call_xxx) not found"——一句完全对不上症状的错。
//
// 历史里只允许出现协议能表达的事实：坏参数换成 `{}`（合法、可序列化），
// 原始参数放进失败回执的文字里（模型看得见自己写了什么）。
func sanitizeToolArgs(calls []llm.ToolCall) map[int]string {
	var bad map[int]string
	for i := range calls {
		if json.Valid([]byte(calls[i].Args)) {
			continue
		}
		if bad == nil {
			bad = make(map[int]string, len(calls))
		}
		bad[i] = calls[i].Args
		calls[i].Args = "{}"
	}
	return bad
}

// invalidArgsDetail 是「参数不是合法 JSON」回执给模型看的文字。
//
// 原始参数一并回传（截到 2000 字节，回执本身还有截断层兜底）：模型据此知道
// 自己写到了哪里、该怎么重发。与截断输出同一口径——不执行、让模型重来。
func invalidArgsDetail(name, raw string) string {
	shown := raw
	if len(shown) > 2000 {
		shown = shown[:2000] + "…（已截断）"
	}
	return fmt.Sprintf("工具调用 %q 的参数不是合法 JSON（输出可能被网关截断），已拒绝执行。"+
		"原始参数：%s\n请重新发起这次调用。", name, shown)
}

// executeCalls 按模型序执行并返回结果：参数非法的调用（invalid 非空）不执行，
// 直接换一条失败回执；合法的那批照常走统一执行通道。
//
// 结果顺序必须与 calls 一致——工具结果按序回填、与 assistant 的 ToolCalls
// 配对（见包注释的不变量）。所以这里按**下标**合并，而不是按 CallID：模型
// 给出重复 ID 时，按 ID 归并会把两条结果挤成一条。
func executeCalls(ctx context.Context, rt *driver.RunContext, sess *session.Session, turn int, calls []llm.ToolCall, invalid map[int]string) []execpath.Outcome {
	if len(invalid) == 0 {
		return execpath.ExecuteBatch(ctx, rt.Tools, calls, execOptions(rt, sess, turn))
	}
	valid := make([]llm.ToolCall, 0, len(calls))
	validIdx := make([]int, 0, len(calls))
	for i, c := range calls {
		if _, bad := invalid[i]; bad {
			continue
		}
		valid = append(valid, c)
		validIdx = append(validIdx, i)
	}
	out := make([]execpath.Outcome, len(calls))
	for k, oc := range execpath.ExecuteBatch(ctx, rt.Tools, valid, execOptions(rt, sess, turn)) {
		out[validIdx[k]] = oc
	}
	for i, raw := range invalid {
		out[i] = execpath.Outcome{
			Call:    calls[i],
			Content: invalidArgsDetail(calls[i].Name, raw),
			IsError: true,
			Code:    execpath.CodeInvalidArgs,
		}
	}
	return out
}

// canonicalizeArgs 把参数 JSON 归一化成「键序无关」的形式，供重复检测比较。
//
// 为什么要：模型把同一个调用的键换个顺序写是常事（`{"a":1,"b":2}` 与
// `{"b":2,"a":1}` 是同一个调用），按原文比较会把完全相同的调用算成两个，
// 提醒就永远不会触发。做法是对齐 DSH 的 `canonicalize`：解析 → 递归排序
// 对象键 → 重编码。
//
// **失败退回原文**：解不开的参数（截断、非法 JSON）按原文比较——宁可少提醒
// 一次，也不能把两个不同的调用误判成同一个。数字格式（`1` / `1.0`）不在
// 归一范围内：那是另一种「近似相等」，判错会把不同的调用归为一个。
func canonicalizeArgs(args string) string {
	if args == "" {
		return ""
	}
	var v any
	if err := json.Unmarshal([]byte(args), &v); err != nil {
		return args
	}
	b, err := json.Marshal(sortJSON(v))
	if err != nil {
		return args
	}
	return string(b)
}

// sortJSON 递归重建 JSON 值：对象逐键递归（Go 编码 map 时保证键有序），
// 数组逐元素处理，其余原样返回。
func sortJSON(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[k] = sortJSON(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = sortJSON(val)
		}
		return out
	default:
		return v
	}
}

// sessionAudit 把审批审计写进会话日志。
//
// 两条事件配对：approval/asked（问了）与 approval/decided（答了），用同一个
// 请求 id 串起来——事后能看出"谁批的、批了哪次调用、等了多久"。
type sessionAudit struct{ sess *session.Session }

// Asked 记录「问了人工」。
func (a sessionAudit) Asked(req approval.Request) error {
	_, err := a.sess.Append(session.Event{
		Kind: session.EventApprovalAsked, Turn: req.Turn,
		Approval: &session.Approval{
			ID: req.ID, ToolName: req.ToolName, CallID: req.CallID, Reason: req.Reason,
			ReusedFrom: req.ReusedFrom,
		},
	})
	return err
}

// Decided 记录「人工答了」。
func (a sessionAudit) Decided(req approval.Request, out approval.Outcome) error {
	_, err := a.sess.Append(session.Event{
		Kind: session.EventApprovalDecided, Turn: req.Turn,
		Approval: &session.Approval{
			ID: req.ID, ToolName: req.ToolName, CallID: req.CallID, Outcome: out.String(),
			ReusedFrom: req.ReusedFrom,
		},
	})
	return err
}

// appendAssistant 落一条 assistant 事件：文本、思维链、工具调用与 token 用量。
func appendAssistant(sess *session.Session, turn int, action planner.Action) error {
	ev := session.Event{Kind: session.EventAssistant, Turn: turn, Text: action.Content}
	if action.ReasoningContent != "" {
		ev.Reasoning = action.ReasoningContent
	}
	// 停止原因一并留痕：截断的正文照样交付，但日志要能分出「说完的」与
	// 「被切开的」（length/max_tokens）。
	if action.FinishReason != "" {
		ev.FinishReason = action.FinishReason
	}
	if len(action.ToolCalls) > 0 {
		ev.ToolCalls = action.ToolCalls
	}
	if action.Usage.TotalTokens > 0 {
		usage := action.Usage
		ev.Usage = &usage
	}
	_, err := sess.Append(ev)
	return err
}

// maybeCompact 在决策前检查 token 预算，超限时执行一轮压缩（PI 的
// _compactBeforeNextAssistantResponse 对位：检查发生在工具结果追加之后、
// 下一次模型响应之前）。
//
// 两道门（PI 同款时序）：
//  1. 阈值门（ShouldCompact）：contextTokens > contextWindow - reserveTokens
//     才继续；ContextWindow 未配置时永不触发（fail-closed）；
//  2. 切割（Plan）：从投影视图定切割点（永不落在 tool 结果上）。
//
// 然后模型生成结构化摘要 → 摘要作为 compaction 事件落日志。被遮蔽的
// 事件留在日志里：审计走全量日志，模型投影从下一个决策起就是压缩后
// 的视图。
//
// 摘要失败怎么办由 rt.CompactionFailurePolicy 定（默认 fail-closed：终止
// 本轮；选 driver.CompactionSkipAndContinue 则记一条提示、跳过压缩、
// 本轮继续——上下文可能已超预算，风险由宿主自担）。
func maybeCompact(ctx context.Context, rt *driver.RunContext, sess *session.Session, turn int, toolTokens int) error {
	if rt.Compactor == nil {
		return nil
	}
	// 触发口径 = 对话投影 + 静态引导词 + **工具声明**。
	//
	// 工具声明每轮都随请求重发，它占着上下文却不在 sess.ContextTokens()
	// 的估算里 → 不算它，触发线就比真实请求窄 1–3k token（reserve 本来
	// 是给「工具声明 + 响应」留的）。
	contextTokens := sess.ContextTokens() + session.EstimateTokens(rt.SystemPrompt) + toolTokens
	if !rt.Compactor.ShouldCompact(contextTokens) {
		return nil
	}
	view := sess.View()
	plan, ok := rt.Compactor.Plan(view, contextTokens)
	if !ok {
		return nil
	}
	// 旧摘要不进序列化输入（它作为 previous-summary 单独传给模型）。
	msgs := make([]llm.Message, 0, plan.Cut)
	for _, sm := range view[:plan.Cut] {
		if plan.Previous != "" && sm.Message.Role == llm.RoleUser &&
			strings.HasPrefix(sm.Message.Content, session.CompactionSummaryPrefix) {
			continue
		}
		msgs = append(msgs, sm.Message)
	}
	text, usage, err := rt.Compactor.Summarize(ctx, msgs, plan.Previous)
	if err != nil {
		if rt.CompactionFailurePolicy != driver.CompactionSkipAndContinue {
			return fmt.Errorf("react: 上下文压缩失败: %w", err)
		}
		// 宿主选了"跳过压缩继续"：记一条提示（压缩事件：没有摘要 = 没压缩成，
		// 失败原因在 failed 里），本轮继续。上下文可能已经超预算——风险由宿主自担。
		if _, aerr := sess.Append(session.Event{
			Kind: session.EventCompaction, Turn: turn,
			Compaction: &session.Compaction{
				Failed:       session.ErrorDetail(err),
				TokensBefore: contextTokens,
			},
		}); aerr != nil {
			return aerr
		}
		if rt.OnCompactionFailure != nil {
			rt.OnCompactionFailure(err)
		}
		return nil
	}
	ev := session.Event{
		Kind: session.EventCompaction, Turn: turn,
		Compaction: &session.Compaction{
			Summary:      text,
			FirstKeptSeq: view[plan.Cut].Seq,
			TokensBefore: contextTokens,
		},
	}
	if usage.TotalTokens > 0 {
		u := usage
		ev.Usage = &u
	}
	if _, err := sess.Append(ev); err != nil {
		return err
	}
	return nil
}

// decide 按 rt.Stream 选择流式或非流式决策路径，把工具定义一并交给决策器
// （模型据此得知有哪些工具可用）。流式增量经 rt.OnChunk 实时透出，
// 推理增量以 reasoning=true 标记。
//
// 决策前的两步（顺序固定）：
//
//  1. 压缩（S6，装配了 Compactor 且超过 token 预算时）：定切割点 →
//     模型生成结构化摘要 → 摘要作为 compaction 事件落日志；投影从此
//     遮蔽旧历史（PI 同款：检查发生在工具结果追加之后、下一次响应之前）。
//  2. pre-step 瀑布（宿主钩子）：对当前视图做 RAG / 注入等改写。
//
// 压缩失败默认以错误终止本轮：静默超预算只会在下一次调用时溢出，那种报错
// 更难懂（宿主可用 rt.CompactionFailurePolicy 改成"跳过压缩继续"）。两者均
// 零开销降级（Compactor / Hooks 为 nil 时与未注入一致）。
func decide(ctx context.Context, rt *driver.RunContext, sess *session.Session, turn int, defs []llm.Tool) (planner.Action, error) {
	// 工具声明的体积：声明每轮都随请求重发（deferred 工具激活后清单会变，
	// 所以每轮现算——几十微秒，相对一次模型调用可忽略）。
	toolTokens := llm.EstimateToolTokens(defs)
	if err := maybeCompact(ctx, rt, sess, turn, toolTokens); err != nil {
		return planner.Action{}, err
	}
	history := rt.History(sess)
	if rt.Hooks != nil {
		ev, err := rt.Hooks.Waterfall(ctx, &hook.HookEvent{
			Kind: hook.HookPreStep, Messages: history, Turn: turn,
		})
		if err != nil {
			return planner.Action{}, fmt.Errorf("react: pre-step 钩子: %w", err)
		}
		if ev == nil {
			return planner.Action{}, fmt.Errorf("react: pre-step 钩子: %w", hook.ErrNilHookEvent)
		}
		history = ev.Messages
	}
	sp, streaming := rt.Planner.(planner.StreamingPlanner)
	if !rt.Stream || !streaming {
		return rt.Planner.NextAction(ctx, history, defs)
	}
	return sp.NextActionStream(ctx, history, defs, func(c llm.StreamChunk) error {
		if rt.OnChunk == nil {
			return nil
		}
		if c.Reasoning != "" {
			rt.OnChunk(c.Reasoning, true)
		}
		if c.Delta != "" {
			rt.OnChunk(c.Delta, false)
		}
		return nil
	})
}
