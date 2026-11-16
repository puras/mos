package execpath

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/puras/mos/agent/hook"
	"github.com/puras/mos/llm"
	"github.com/puras/mos/tool"
)

// errTool 是总报错的工具（验证 CodeToolError）。
type errTool struct{ name string }

func (t *errTool) Name() string                                    { return t.name }
func (t *errTool) Description() string                             { return "报错工具" }
func (t *errTool) Parameters() any                                 { return &struct{}{} }
func (t *errTool) Execute(context.Context, json.RawMessage) (any, error) {
	return nil, errors.New("工具自己炸了")
}

// badArgsTool 声明一个必填参数，参数解不出来时返回包装了 tool.ErrInvalidArgs 的错误。
type badArgsTool struct{ name string }

func (t *badArgsTool) Name() string        { return t.name }
func (t *badArgsTool) Description() string { return "参数敏感工具" }
func (t *badArgsTool) Parameters() any     { return &struct{}{} }

func (t *badArgsTool) Execute(_ context.Context, raw json.RawMessage) (any, error) {
	var p struct {
		N int `json:"n"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("%w: %w", tool.ErrInvalidArgs, err)
	}
	return p, nil
}

// codeOf 跑一次批次并返回首个结果的 Code（顺带断言它被判成失败）。
func codeOf(t *testing.T, reg *tool.Registry, c llm.ToolCall, opts Options) Code {
	t.Helper()
	got := ExecuteBatch(context.Background(), reg, []llm.ToolCall{c}, opts)
	if len(got) != 1 {
		t.Fatalf("结果数 = %d", len(got))
	}
	if !got[0].IsError {
		t.Fatalf("应判失败: %+v", got[0])
	}
	return got[0].Code
}

// 每种失败都带机器可辨分类（PRD FR-D9 验收要靠 code 分组，不能靠 grep 文案）。
func TestOutcomeCodes(t *testing.T) {
	bg := context.Background()

	t.Run("工具未注册", func(t *testing.T) {
		if got := codeOf(t, registryOf(), call("c1", "ghost", `{}`), Options{}); got != CodeToolNotFound {
			t.Fatalf("code = %q，应为 %q", got, CodeToolNotFound)
		}
	})

	t.Run("参数非法", func(t *testing.T) {
		reg := registryOf(&badArgsTool{name: "strict"})
		if got := codeOf(t, reg, call("c1", "strict", `{"n":"不是数字"}`), Options{}); got != CodeInvalidArgs {
			t.Fatalf("code = %q，应为 %q", got, CodeInvalidArgs)
		}
	})

	t.Run("工具执行报错", func(t *testing.T) {
		reg := registryOf(&errTool{name: "boom"})
		if got := codeOf(t, reg, call("c1", "boom", `{}`), Options{}); got != CodeToolError {
			t.Fatalf("code = %q，应为 %q", got, CodeToolError)
		}
	})

	t.Run("守卫拒绝", func(t *testing.T) {
		reg := registryOf(&stubTool{name: "danger"})
		opts := Options{Guards: denyGuard("safe")}
		if got := codeOf(t, reg, call("c1", "danger", `{}`), opts); got != CodeDeniedByGuard {
			t.Fatalf("code = %q，应为 %q", got, CodeDeniedByGuard)
		}
	})

	t.Run("钩子拒绝决定", func(t *testing.T) {
		reg := registryOf(&stubTool{name: "x"})
		hooks := hook.NewHookBus()
		hooks.On(hook.HookToolPreExecute, func(_ context.Context, ev *hook.HookEvent, _ hook.Next) (*hook.HookEvent, error) {
			ev.Decision = hook.Decision{Kind: hook.DecisionDeny, Reason: "不行"}
			return ev, nil
		})
		if got := codeOf(t, reg, call("c1", "x", `{}`), Options{Hooks: hooks}); got != CodeDeniedByHook {
			t.Fatalf("code = %q，应为 %q", got, CodeDeniedByHook)
		}
	})

	t.Run("钩子自身失败", func(t *testing.T) {
		reg := registryOf(&stubTool{name: "x"})
		hooks := hook.NewHookBus()
		hooks.On(hook.HookToolPreExecute, func(_ context.Context, _ *hook.HookEvent, _ hook.Next) (*hook.HookEvent, error) {
			return nil, errors.New("钩子链炸了")
		})
		if got := codeOf(t, reg, call("c1", "x", `{}`), Options{Hooks: hooks}); got != CodeHookFailed {
			t.Fatalf("code = %q，应为 %q（故障与决定要分开）", got, CodeHookFailed)
		}
	})

	t.Run("无审批通道", func(t *testing.T) {
		reg := registryOf(&stubTool{name: "x"})
		hooks := hook.NewHookBus()
		hooks.On(hook.HookToolPreExecute, func(_ context.Context, ev *hook.HookEvent, _ hook.Next) (*hook.HookEvent, error) {
			ev.Decision = hook.Decision{Kind: hook.DecisionAsk, Reason: "要点头"}
			return ev, nil
		})
		if got := codeOf(t, reg, call("c1", "x", `{}`), Options{Hooks: hooks}); got != CodeApprovalUnavailable {
			t.Fatalf("code = %q，应为 %q", got, CodeApprovalUnavailable)
		}
	})

	t.Run("载荷冻结", func(t *testing.T) {
		reg := registryOf(&stubTool{name: "x"})
		hooks := hook.NewHookBus()
		hooks.On(hook.HookToolPreExecute, func(_ context.Context, ev *hook.HookEvent, _ hook.Next) (*hook.HookEvent, error) {
			ev.ToolCall.Args = `{"改写":true}`
			return ev, nil
		})
		if got := codeOf(t, reg, call("c1", "x", `{}`), Options{Hooks: hooks}); got != CodePayloadFrozen {
			t.Fatalf("code = %q，应为 %q", got, CodePayloadFrozen)
		}
	})

	t.Run("终止本轮", func(t *testing.T) {
		reg := registryOf(&stubTool{name: "x"})
		hooks := hook.NewHookBus()
		hooks.On(hook.HookToolPreExecute, func(_ context.Context, ev *hook.HookEvent, _ hook.Next) (*hook.HookEvent, error) {
			ev.Decision = hook.Decision{Kind: hook.DecisionCancel, Reason: "停"}
			return ev, nil
		})
		if got := codeOf(t, reg, call("c1", "x", `{}`), Options{Hooks: hooks}); got != CodeTerminated {
			t.Fatalf("code = %q，应为 %q", got, CodeTerminated)
		}
	})

	t.Run("注册表未装配", func(t *testing.T) {
		if got := codeOf(t, nil, call("c1", "x", `{}`), Options{}); got != CodeRegistryMissing {
			t.Fatalf("code = %q，应为 %q", got, CodeRegistryMissing)
		}
	})

	t.Run("成功时无 code", func(t *testing.T) {
		reg := registryOf(&stubTool{name: "ok"})
		got := ExecuteBatch(bg, reg, []llm.ToolCall{call("c1", "ok", `{}`)}, Options{})
		if got[0].IsError || got[0].Code != "" {
			t.Fatalf("成功不该带分类: %+v", got[0])
		}
	})
}

// 同批后续调用在被终止后跳过，也带 terminated 分类（保持 tool/call↔result 配对）。
func TestSkippedAfterTerminateCarriesCode(t *testing.T) {
	reg := registryOf(&stubTool{name: "a"}, &stubTool{name: "b"})
	hooks := hook.NewHookBus()
	hooks.On(hook.HookToolPreExecute, func(_ context.Context, ev *hook.HookEvent, _ hook.Next) (*hook.HookEvent, error) {
		if ev.ToolCall.Name == "a" {
			ev.Decision = hook.Decision{Kind: hook.DecisionCancel, Reason: "停"}
		}
		return ev, nil
	})
	got := ExecuteBatch(context.Background(), reg, []llm.ToolCall{
		call("c1", "a", `{}`), call("c2", "b", `{}`),
	}, Options{Hooks: hooks})
	if len(got) != 2 {
		t.Fatalf("结果数 = %d", len(got))
	}
	for i, oc := range got {
		if oc.Code != CodeTerminated {
			t.Fatalf("第 %d 个调用的 code = %q，应为 %q", i, oc.Code, CodeTerminated)
		}
	}
}

// 派发前上下文已结束 → cancelled（未执行，但仍回填）。
func TestCancelledBeforeDispatchCarriesCode(t *testing.T) {
	reg := registryOf(&stubTool{name: "x"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got := ExecuteBatch(ctx, reg, []llm.ToolCall{call("c1", "x", `{}`)}, Options{})
	if len(got) != 1 || got[0].Code != CodeCancelled {
		t.Fatalf("code = %q，应为 %q（%+v）", got[0].Code, CodeCancelled, got[0])
	}
}

// post-execute 只能加重：把成功改判失败时带 post-execute-blocked。
func TestPostExecuteBlockedCarriesCode(t *testing.T) {
	reg := registryOf(&stubTool{name: "ok"})
	hooks := hook.NewHookBus()
	hooks.On(hook.HookToolPostExecute, func(_ context.Context, ev *hook.HookEvent, _ hook.Next) (*hook.HookEvent, error) {
		ev.Err = errors.New("事后发现不能用")
		return ev, nil
	})
	if got := codeOf(t, reg, call("c1", "ok", `{}`), Options{Hooks: hooks}); got != CodePostExecuteBlocked {
		t.Fatalf("code = %q，应为 %q", got, CodePostExecuteBlocked)
	}
}

// classifyToolError 直接测：nil → 空串；两种哨兵各归一类；其余归工具报错。
func TestClassifyToolError(t *testing.T) {
	cases := []struct {
		err  error
		want Code
	}{
		{nil, ""},
		{tool.ErrUnknownTool, CodeToolNotFound},
		{fmt.Errorf("%w %q", tool.ErrUnknownTool, "ghost"), CodeToolNotFound},
		{tool.ErrInvalidArgs, CodeInvalidArgs},
		{fmt.Errorf("%w: %w", tool.ErrInvalidArgs, errors.New("坏 JSON")), CodeInvalidArgs},
		{errors.New("随便"), CodeToolError},
	}
	for _, c := range cases {
		if got := classifyToolError(c.err); got != c.want {
			t.Fatalf("classifyToolError(%v) = %q，应为 %q", c.err, got, c.want)
		}
	}
}