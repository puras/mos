package driver

import (
	"fmt"
	"strings"
)

// RepeatReminder 控制「连续相同调用」提醒的节奏与详细程度（FR-D9 / S10.1-C）。
//
// 提醒是 **advisory**：不拦调用、不改参数，只在回填文本末尾附一句——空转靠
// 提醒模型改变策略，不靠硬杀（与 DSH 的 repeat-tool-reminder 同一哲学）。
//
// 档位制而非固定间隔：DSH 的默认是 `[3,5,8]`——第 3 次先轻提醒一句，第 5 / 8
// 次升级成带工具名与参数预览的详细提醒。等比间隔（3、6、9…）会把三次机会说成
// 同一句话，模型每次看到的都一样，纠正的概率并不会随次数上升。
//
// **超过最后一档后不再提醒**（档位是「说到位就够」的点，不是周期性闹钟）。
// 已知缺口：无限空转的最终保险丝是 `RunContext.MaxDecisionRounds`，而它默认
// 不限（S6 起的既有决定：上下文增长由压缩接管）。这条缺口登记在
// docs/ARCHITECTURE.md §3.19 的「空白登记」里，不在本类型内自创机制。
//
// 零值不可用（Thresholds 为空）：`RunContext.RepeatReminder` 为 nil 时取默认
// 档位 `[3,5,8]` / 预览 500 字符；非 nil 时装配期 `Validate` 校验，非法配置
// **报错**而不是静默回落到默认——静默回落会让宿主以为自己的配置生效了。
type RepeatReminder struct {
	// Thresholds 是提醒档位（连续相同调用的第几次）：必须是升序、无重复、
	// 至少两档、每档 >= 2。
	//
	// 为什么至少要两档：单档配置会退化成「每次都说同一句」，那正是档位制
	// 要避免的；真只要一句的宿主该关掉提醒（不设 RepeatReminder）而不是
	// 配一个降级版。
	Thresholds []int
	// MaxArgsPreview 是详细提醒里参数预览的字符上限（<=0 视为 500）。
	//
	// 上限存在的理由：参数可能是整个文件内容，原样塞进提醒会把上下文撑爆
	// ——提醒本身是上下文工程，不能自己变成新的上下文负担。
	MaxArgsPreview int
}

// DefaultRepeatArgsPreview 是参数预览的缺省字符上限（对齐 DSH）。
const DefaultRepeatArgsPreview = 500

// DefaultRepeatThresholds 返回默认档位的副本 `[3,5,8]`（对齐 DSH 的
// thresholds 默认值）。
//
// 返回副本而不是共享切片：宿主改到自己那份不应污染框架默认值。
func DefaultRepeatThresholds() []int {
	return []int{3, 5, 8}
}

// Normalized 返回可直接使用的配置：nil 接收者（即未配置）取默认档位。
//
// 不校验——校验是 Validate 的职责，且只在装配期做一次（运行期每轮重算
// 「配置是否合法」是浪费）。
func (r *RepeatReminder) Normalized() *RepeatReminder {
	if r == nil {
		return &RepeatReminder{Thresholds: DefaultRepeatThresholds(), MaxArgsPreview: DefaultRepeatArgsPreview}
	}
	out := *r
	if out.MaxArgsPreview <= 0 {
		out.MaxArgsPreview = DefaultRepeatArgsPreview
	}
	return &out
}

// Validate 校验档位配置（装配期 fail-loud）。
//
// 非法配置在运行期只会表现为「提醒不按预期出现」——那种 bug 不会报错，
// 只会让模型空转不止。所以在装配期就拒绝：空档位、不是升序、有重复、
// 有一档 < 2，全部报错。
func (r *RepeatReminder) Validate() error {
	if r == nil {
		return nil // nil = 用默认档位，合法
	}
	if len(r.Thresholds) < 2 {
		return fmt.Errorf("driver: RepeatReminder.Thresholds 至少需要两档（当前 %d 档）", len(r.Thresholds))
	}
	prev := 0
	for i, t := range r.Thresholds {
		if t < 2 {
			return fmt.Errorf("driver: RepeatReminder.Thresholds[%d] = %d，必须 >= 2", i, t)
		}
		if i > 0 && t <= prev {
			return fmt.Errorf("driver: RepeatReminder.Thresholds 必须严格升序（第 %d 档 %d 不大于前一档 %d）", i, t, prev)
		}
		prev = t
	}
	return nil
}

// LevelFor 返回连续调用次数 n 命中的档位（1 起；0 = 本次不提醒）。
//
// 只在 n **恰好等于**某一档时命中——档位是「说到位就够」的点，不是周期。
func (r *RepeatReminder) LevelFor(n int) int {
	for i, t := range r.Thresholds {
		if n == t {
			return i + 1
		}
	}
	return 0
}

// ReminderText 造一条提醒：第一档轻，之后带工具名与参数预览（FR-D9 的
// 「为何违反 + 正确做法」形状）。
//
// 第一档保留「连续第 N 次」锚点（既有测试 `TestRepeatCallReminder` 断言它，
// 也是宿主界面上最有用的一句）。
func (r *RepeatReminder) ReminderText(level, n int, toolName, args string) string {
	if level <= 1 {
		return fmt.Sprintf("\n\n[提醒] 这已是连续第 %d 次发起完全相同的调用。若它一直失败或结果不符预期，请改变策略（换方法/先收集更多信息），或直接向用户说明现状。", n)
	}
	return fmt.Sprintf("\n\n[提醒] 这已是连续第 %d 次发起完全相同的调用（工具 %s，参数 %s）。重复调用没有带来进展——不要再用完全相同的参数调它：换参数、换方法，或直接向用户说明现状。",
		n, toolName, preview(args, r.MaxArgsPreview))
}

// preview 截取预览文本（按 rune 边界，超出加省略号）。
func preview(s string, limit int) string {
	runes := []rune(s)
	if limit <= 0 || len(runes) <= limit {
		return s
	}
	return strings.TrimSpace(string(runes[:limit])) + "…（已截断）"
}