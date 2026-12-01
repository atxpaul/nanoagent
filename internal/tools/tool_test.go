package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"nanoagent/internal/policy"
)

type stub struct {
	spec ToolSpec
	run  func(context.Context) (ToolResult, error)
	n    int
}

func (s *stub) Spec() ToolSpec { return s.spec }
func (s *stub) Execute(ctx context.Context, _ json.RawMessage) (ToolResult, error) {
	s.n++
	if s.run != nil {
		return s.run(ctx)
	}
	return ToolResult{Text: "ok"}, nil
}

func spec(name, schema string) ToolSpec {
	return ToolSpec{Name: name, Schema: json.RawMessage(schema), ReadOnly: true}
}

const strict = `{"type":"object","additionalProperties":false,"required":["n"],"properties":{"n":{"type":"integer"}}}`

func TestRegisterRejects(t *testing.T) {
	r := NewRegistry()
	if err := r.Register(&stub{spec: spec("a", strict)}); err != nil {
		t.Fatal(err)
	}
	w := spec("w", strict)
	w.ReadOnly = false
	for name, s := range map[string]ToolSpec{
		"duplicate": spec("a", strict), "unnamed": spec("", strict), "mutating": w,
		"not json": spec("b", `{`), "open schema": spec("c", `{"type":"object"}`),
		"not object": spec("d", `{"type":"string","additionalProperties":false}`),
	} {
		if r.Register(&stub{spec: s}) == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestExecutorChecksBeforeRunning(t *testing.T) {
	id := policy.Identity{Channel: "cli", User: "u"}
	s, hidden := &stub{spec: spec("a", strict)}, &stub{spec: spec("hidden", strict)}
	r := NewRegistry()
	_, _ = r.Register(s), r.Register(hidden)
	e := NewExecutor(r, policy.New([]string{"cli"}, []string{"a"}), time.Second, 100)
	all := []string{"a", "hidden"}
	for name, tc := range map[string]struct {
		turn *Turn
		tool string
		args string
		want error
	}{
		"unknown":        {&Turn{Caller: id, Selected: all, MaxCalls: 1}, "zzz", `{"n":1}`, ErrUnknown},
		"not selected":   {&Turn{Caller: id, MaxCalls: 1}, "a", `{"n":1}`, ErrDenied},
		"not enabled":    {&Turn{Caller: id, Selected: all, MaxCalls: 1}, "hidden", `{"n":1}`, ErrDenied},
		"wrong channel":  {&Turn{Caller: policy.Identity{Channel: "x", User: "u"}, Selected: all, MaxCalls: 1}, "a", `{"n":1}`, ErrDenied},
		"anonymous":      {&Turn{Caller: policy.Identity{Channel: "cli"}, Selected: all, MaxCalls: 1}, "a", `{"n":1}`, ErrDenied},
		"bad json":       {&Turn{Caller: id, Selected: all, MaxCalls: 1}, "a", `{`, ErrInvalidArgs},
		"missing":        {&Turn{Caller: id, Selected: all, MaxCalls: 1}, "a", ``, ErrInvalidArgs},
		"wrong type":     {&Turn{Caller: id, Selected: all, MaxCalls: 1}, "a", `{"n":"1"}`, ErrInvalidArgs},
		"extra property": {&Turn{Caller: id, Selected: all, MaxCalls: 1}, "a", `{"n":1,"x":2}`, ErrInvalidArgs},
		"array":          {&Turn{Caller: id, Selected: all, MaxCalls: 1}, "a", `[1]`, ErrInvalidArgs},
		"no calls left":  {&Turn{Caller: id, Selected: all, MaxCalls: 0}, "a", `{"n":1}`, ErrLimit},
	} {
		if _, err := e.Execute(context.Background(), tc.turn, tc.tool, json.RawMessage(tc.args)); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if s.n+hidden.n != 0 {
		t.Fatal("a rejected call ran")
	}
	turn := &Turn{Caller: id, Selected: all, MaxCalls: 2}
	if _, err := e.Execute(context.Background(), turn, "a", json.RawMessage(`{"n":1}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Execute(context.Background(), turn, "a", json.RawMessage(` { "n" : 1 } `)); !errors.Is(err, ErrDuplicate) {
		t.Fatal(err)
	}
}

func TestExecutorBoundsTimeAndOutput(t *testing.T) {
	id := policy.Identity{Channel: "cli", User: "u"}
	slow := &stub{spec: spec("slow", strict), run: func(ctx context.Context) (ToolResult, error) {
		<-ctx.Done()
		return ToolResult{}, ctx.Err()
	}}
	big := &stub{spec: spec("big", strict), run: func(context.Context) (ToolResult, error) {
		return ToolResult{Text: strings.Repeat("ñ", 100)}, nil
	}}
	r := NewRegistry()
	_, _ = r.Register(slow), r.Register(big)
	e := NewExecutor(r, policy.New([]string{"cli"}, []string{"slow", "big"}), 20*time.Millisecond, 51)
	turn := &Turn{Caller: id, Selected: []string{"slow", "big"}, MaxCalls: 2}
	if _, err := e.Execute(context.Background(), turn, "slow", json.RawMessage(`{"n":1}`)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	res, err := e.Execute(context.Background(), turn, "big", json.RawMessage(`{"n":1}`))
	if err != nil || !res.Truncated || len(res.Text) != 50 || !utf8.ValidString(res.Text) {
		t.Fatalf("%+v %v", res, err)
	}
}
