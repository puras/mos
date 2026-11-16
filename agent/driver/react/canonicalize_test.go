package react

import "testing"

// 键序不同的同一调用应归一成同一个 key（否则提醒永远不会触发）。
func TestCanonicalizeArgsIgnoresKeyOrder(t *testing.T) {
	a := canonicalizeArgs(`{"path":"a.txt","limit":10}`)
	b := canonicalizeArgs(`{"limit":10,"path":"a.txt"}`)
	if a != b {
		t.Fatalf("应归一成同一 key:\n a=%s\n b=%s", a, b)
	}
}

// 嵌套对象也要按键序归一。
func TestCanonicalizeArgsNested(t *testing.T) {
	a := canonicalizeArgs(`{"outer":{"b":1,"a":2}}`)
	b := canonicalizeArgs(`{"outer":{"a":2,"b":1}}`)
	if a != b {
		t.Fatalf("嵌套应按键序归一:\n a=%s\n b=%s", a, b)
	}
}

// 不同的调用不能归一成同一个（宁可少提醒，不可误判）。
func TestCanonicalizeArgsKeepsDistinct(t *testing.T) {
	if canonicalizeArgs(`{"a":1}`) == canonicalizeArgs(`{"a":2}`) {
		t.Fatal("不同取的调用被归一成同一 key")
	}
	// 数组顺序有意义（不是对象键），不得排序。
	if canonicalizeArgs(`[1,2]`) == canonicalizeArgs(`[2,1]`) {
		t.Fatal("数组顺序被错误地归一")
	}
}

// 解析失败退回原文：非法 JSON / 空串都得能比较，且不与别的调用混淆。
func TestCanonicalizeArgsFallsBackToRaw(t *testing.T) {
	bad := `{"a":`
	if got := canonicalizeArgs(bad); got != bad {
		t.Fatalf("非法 JSON 应退回原文，got %q", got)
	}
	if got := canonicalizeArgs(""); got != "" {
		t.Fatalf("空串应为空: %q", got)
	}
}