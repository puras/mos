package driver

import (
	"strings"
	"testing"
)

// nil（未配置）合法：走默认档位。
func TestRepeatReminderValidateNil(t *testing.T) {
	var r *RepeatReminder
	if err := r.Validate(); err != nil {
		t.Fatalf("nil 应为合法（默认档位）: %v", err)
	}
}

// 非法档位一律装配期报错（fail-loud）：静默回落到默认会让宿主以为自己的
// 配置生效了。
func TestRepeatReminderValidateRejects(t *testing.T) {
	cases := []struct {
		name string
		r    *RepeatReminder
	}{
		{"空档位", &RepeatReminder{}},
		{"单档", &RepeatReminder{Thresholds: []int{3}}},
		{"档位小于 2", &RepeatReminder{Thresholds: []int{1, 5}}},
		{"非升序", &RepeatReminder{Thresholds: []int{5, 3}}},
		{"有重复", &RepeatReminder{Thresholds: []int{3, 3}}},
	}
	for _, c := range cases {
		if err := c.r.Validate(); err == nil {
			t.Fatalf("%s: 应报错", c.name)
		}
	}
}

// 默认档位对齐 DSH 的 [3,5,8]，且返回副本（改不影响框架默认）。
func TestDefaultRepeatThresholds(t *testing.T) {
	a := DefaultRepeatThresholds()
	if len(a) != 3 || a[0] != 3 || a[1] != 5 || a[2] != 8 {
		t.Fatalf("默认档位 = %v，应为 [3 5 8]", a)
	}
	a[0] = 99
	if b := DefaultRepeatThresholds(); b[0] != 3 {
		t.Fatalf("返回的是共享切片（被改到 %v）", b)
	}
}

// Normalized：nil 取默认；预览上限 <=0 取 500；已配置的档位不被动。
func TestRepeatReminderNormalized(t *testing.T) {
	n := (*RepeatReminder)(nil).Normalized()
	if len(n.Thresholds) != 3 || n.MaxArgsPreview != DefaultRepeatArgsPreview {
		t.Fatalf("nil 应取默认: %+v", n)
	}
	custom := (&RepeatReminder{Thresholds: []int{2, 4}}).Normalized()
	if len(custom.Thresholds) != 2 || custom.MaxArgsPreview != DefaultRepeatArgsPreview {
		t.Fatalf("自定义档位应保留、预览取默认: %+v", custom)
	}
}

// 档位命中是「恰好等于」，不是周期：超过最后一档后不再提醒。
func TestRepeatReminderLevelFor(t *testing.T) {
	r := DefaultRepeatThresholds()
	rr := &RepeatReminder{Thresholds: r}
	want := map[int]int{1: 0, 2: 0, 3: 1, 4: 0, 5: 2, 6: 0, 8: 3, 9: 0, 11: 0}
	for n, w := range want {
		if got := rr.LevelFor(n); got != w {
			t.Fatalf("LevelFor(%d) = %d，应为 %d", n, got, w)
		}
	}
}

// 两档文案：首档轻（只提次数 + 换策略），之后带工具名与参数预览。
func TestRepeatReminderText(t *testing.T) {
	r := (&RepeatReminder{Thresholds: []int{3, 5}, MaxArgsPreview: 10}).Normalized()

	gentle := r.ReminderText(1, 3, "read", `{"path":"a.txt"}`)
	if !strings.Contains(gentle, "连续第 3 次") {
		t.Fatalf("首档应带次数锚点: %q", gentle)
	}
	if strings.Contains(gentle, "read") {
		t.Fatalf("首档不该展开工具名（那是详细档的事）: %q", gentle)
	}

	detail := r.ReminderText(2, 5, "read", `{"path":"very-long-argument-value.txt"}`)
	if !strings.Contains(detail, "连续第 5 次") || !strings.Contains(detail, "read") {
		t.Fatalf("详细档应带次数与工具名: %q", detail)
	}
	if !strings.Contains(detail, "已截断") {
		t.Fatalf("超上限的参数应被截断: %q", detail)
	}
}

// 预览按 rune 切（不切坏多字节字符）。
func TestPreviewRuneBoundary(t *testing.T) {
	if got := preview("一二三四五", 2); got != "一二…（已截断）" {
		t.Fatalf("preview = %q", got)
	}
	if got := preview("短", 500); got != "短" {
		t.Fatalf("未超上限应原样返回: %q", got)
	}
}