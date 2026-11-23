package agent

import (
	"fmt"
	"strings"
)

// 摘要长度上限：**迭代压缩膨胀的兜底**。
//
// 病根：迭代压缩把旧摘要作为 previous-summary 传回让模型「更新」，而模型
// 的自然倾向是保留全部旧内容再追加新的——摘要一轮轮变大（实测同一会话
// 16 次压缩：4.9k → 33.5k token）。摘要越大，压缩越贵、压缩后的上下文
// 地板越高、离触发线越近，于是压缩更频繁：正反馈。
//
// 这里按「最不伤信息 → 最伤」的顺序裁：
//  ① 清单限量：Done / Key Decisions / Next Steps / Critical Context 各段
//     只留最近若干条（膨胀的主要来源是 Done 列表只增不减）；
//  ② 去掉整段 Critical Context（补充材料，不是骨架）；
//  ③ 字符裁剪：保留头部（Goal / Constraints）与尾部（Next Steps），
//     中间明确标记省略。
//
// 裁过就在正文末尾写明——被裁掉的事实不该被当成「本来就没有」。

// summaryTrimNote 是字符裁剪时插在中间的省略标记。
const summaryTrimNote = "\n\n[摘要超出长度上限，已裁剪中间若干节]\n\n"

// limitSummary 把摘要压到 maxChars 个字符之内，返回裁剪后的正文与是否裁过。
//
// maxChars <= 0 = 不限（宿主显式说「别掐」）。
func limitSummary(text string, maxChars int) (string, bool) {
	if maxChars <= 0 {
		return text, false
	}
	if len([]rune(text)) <= maxChars {
		return text, false
	}
	lines := strings.Split(text, "\n")
	// ① 清单限量
	lines = trimListSections(lines, map[string]int{
		"### Done":            8,
		"### In Progress":     6,
		"## Key Decisions":    10,
		"## Next Steps":       8,
		"## Critical Context": 10,
	})
	trimmed := strings.Join(lines, "\n")
	const listNote = "\n\n[摘要超出长度上限，已裁剪清单中的旧条目]\n"
	if len([]rune(trimmed))+len([]rune(listNote)) <= maxChars {
		return trimmed + listNote, true
	}
	// ② 去掉 Critical Context 整段
	trimmed = dropSection(trimmed, "## Critical Context")
	const sectionNote = "\n\n[摘要超出长度上限，已裁剪 Critical Context 段]\n"
	if len([]rune(trimmed))+len([]rune(sectionNote)) <= maxChars {
		return trimmed + sectionNote, true
	}
	// ③ 字符裁剪：头尾保留，中间明确标记省略（按行切，不切碎行）。
	r := []rune(trimmed)
	budget := maxChars - len([]rune(summaryTrimNote))
	if budget <= 0 {
		return string(r[:min(len(r), maxChars)]), true
	}
	// 尾部（Next Steps / Critical Context）比头部更该留 → 给尾部 55%。
	headBudget := budget * 45 / 100
	tailBudget := budget - headBudget
	cutLines := strings.Split(string(r), "\n")
	headLines := takeLinesFromStart(cutLines, headBudget)
	tailLines := takeLinesFromEnd(cutLines, tailBudget, len(headLines))
	if len(headLines) == 0 && len(tailLines) == 0 {
		return string(r[:min(len(r), maxChars)]), true
	}
	return strings.Join(headLines, "\n") + summaryTrimNote + strings.Join(tailLines, "\n"), true
}

// takeLinesFromStart 从头往后取行。
func takeLinesFromStart(lines []string, budget int) []string {
	var out []string
	used := 0
	for _, l := range lines {
		n := len([]rune(l)) + 1
		if used+n > budget {
			break
		}
		out = append(out, l)
		used += n
	}
	return out
}

// takeLinesFromEnd 从尾往前取行（不与头部重叠：只取 from 之后的部分）。
//
// 预算连最后一行都装不下时：仍然保留那行的前半截——尾部的 Next Steps
// 是「接下来干什么」，丢了它摘要就没有用处。
func takeLinesFromEnd(lines []string, budget, from int) []string {
	var out []string
	used := 0
	for i := len(lines) - 1; i >= from; i-- {
		r := []rune(lines[i])
		n := len(r) + 1
		if used+n > budget {
			if len(out) == 0 && budget > 0 && len(r) > 0 {
				keep := budget
				if keep > len(r) {
					keep = len(r)
				}
				out = append(out, string(r[:keep]))
			}
			break
		}
		out = append([]string{lines[i]}, out...)
		used += n
	}
	return out
}

// trimListSections 给指定小节里的清单限量：每个小节只留最后 maxItems 条
// （条目 = 以 "- " 或 "* " 开头的行）。
//
// 小节的范围：从标题行到下一个标题行（任意 "#" 开头）为止。
func trimListSections(lines []string, limits map[string]int) []string {
	out := make([]string, len(lines))
	copy(out, lines)
	for heading, maxItems := range limits {
		start := -1
		for i, l := range out {
			if strings.TrimSpace(l) == heading {
				start = i
				break
			}
		}
		if start < 0 {
			continue
		}
		end := len(out)
		for j := start + 1; j < len(out); j++ {
			if strings.HasPrefix(strings.TrimSpace(out[j]), "#") {
				end = j
				break
			}
		}
		var items []int
		for j := start + 1; j < end; j++ {
			t := strings.TrimSpace(out[j])
			if strings.HasPrefix(t, "- ") || strings.HasPrefix(t, "* ") {
				items = append(items, j)
			}
		}
		if len(items) <= maxItems {
			continue
		}
		drop := make(map[int]bool, len(items)-maxItems)
		for _, idx := range items[:len(items)-maxItems] {
			drop[idx] = true
		}
		kept := make([]string, 0, len(out))
		for j, l := range out {
			if !drop[j] {
				kept = append(kept, l)
			}
		}
		out = kept
	}
	return out
}

// dropSection 去掉某个标题及其正文（直到下一个同级或更高级标题）。
//
// 找不到该标题 → 原样返回。
func dropSection(text, heading string) string {
	lines := strings.Split(text, "\n")
	start := -1
	for i, l := range lines {
		if strings.TrimSpace(l) == heading {
			start = i
			break
		}
	}
	if start < 0 {
		return text
	}
	end := len(lines)
	for j := start + 1; j < len(lines); j++ {
		t := strings.TrimSpace(lines[j])
		if strings.HasPrefix(t, "## ") {
			end = j
			break
		}
	}
	kept := make([]string, 0, len(lines)-(end-start))
	kept = append(kept, lines[:start]...)
	kept = append(kept, lines[end:]...)
	return strings.Join(kept, "\n")
}

// summaryLengthInstruction 是给摘要调用的长度要求（写进提示词尾部）。
//
// 为什么提示词里也要写：上限是硬约束，但**模型自己收着写**出来的摘要
// 结构更完整（硬裁会把清单砍得参差不齐）。提示词是主路径，limitSummary
// 是兜底。
func summaryLengthInstruction(maxChars int) string {
	if maxChars <= 0 {
		return ""
	}
	return fmt.Sprintf(
		"LENGTH LIMIT: the entire summary must be at most %d characters (about %d tokens). "+
			"Write compactly and drop anything that no longer matters — a shorter summary that "+
			"still carries Goal / Constraints / Key Decisions / Next Steps is better than a "+
			"complete transcript.",
		maxChars, maxChars/4)
}
