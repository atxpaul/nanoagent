// Command spike-llm is a throwaway M0 probe of backend compatibility: native
// tool calls, non-thinking mode, token counting, context errors and caching.
// It never prints server paths; /props output is reduced to selected fields.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"net/http"
	"os"
	"strings"
	"time"

	"nanoagent/internal/bench"
)

type result struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail any    `json:"detail,omitempty"`
	Error  string `json:"error,omitempty"`
}

var tool = []map[string]any{{"type": "function", "function": map[string]any{
	"name": "get_time", "description": "Current date and time.",
	"parameters": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"timezone"},
		"properties": map[string]any{"timezone": map[string]any{"type": "string", "description": "IANA zone"}}},
}}}

func main() {
	url := flag.String("base-url", "http://127.0.0.1:8080/v1", "OpenAI-compatible base URL")
	model := flag.String("model", "qwen3-4b", "model alias")
	flag.Parse()

	cl := &bench.Client{BaseURL: *url}
	var out []result
	probe := func(name string, timeout time.Duration, f func(context.Context) (bool, any, error)) {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		ok, detail, err := f(ctx)
		r := result{Name: name, OK: ok && err == nil, Detail: detail}
		if err != nil {
			r.Error = err.Error()
		}
		out = append(out, r)
	}
	chat := func(ctx context.Context, msgs []bench.Message, with map[string]any) (*bench.ChatResponse, time.Duration, error) {
		body := map[string]any{"model": *model, "messages": msgs, "temperature": 0.2, "max_tokens": 128, "cache_prompt": true}
		maps.Copy(body, with)
		return cl.Chat(ctx, body)
	}
	user := func(s string) []bench.Message { return []bench.Message{{Role: "user", Content: s}} }

	probe("props", 10*time.Second, func(ctx context.Context) (bool, any, error) {
		var p struct {
			BuildInfo  string         `json:"build_info"`
			TotalSlots int            `json:"total_slots"`
			Template   string         `json:"chat_template"`
			Caps       map[string]any `json:"chat_template_caps"`
			Default    struct {
				NCtx int `json:"n_ctx"`
			} `json:"default_generation_settings"`
		}
		err := cl.Do(ctx, http.MethodGet, cl.Root()+"/props", nil, &p)
		return err == nil && p.BuildInfo != "", map[string]any{
			"build": p.BuildInfo, "slots": p.TotalSlots, "n_ctx": p.Default.NCtx, "template_caps": p.Caps,
			"template_has_enable_thinking": strings.Contains(p.Template, "enable_thinking"),
			"template_has_tools":           strings.Contains(p.Template, "tools"),
		}, err
	})

	// Non-thinking: compare the server default with each request mechanism.
	noThink, mechanism := map[string]any{}, "none worked"
	for _, m := range []struct {
		name string
		with map[string]any
	}{
		{"think_template_kwargs", map[string]any{"chat_template_kwargs": map[string]any{"enable_thinking": false}}},
		{"think_reasoning_effort", map[string]any{"reasoning_effort": "none"}},
		{"think_reasoning_budget_tok", map[string]any{"reasoning_budget_tokens": 0}},
		{"think_server_default", map[string]any{}},
	} {
		name, with := m.name, m.with
		probe(name, 90*time.Second, func(ctx context.Context) (bool, any, error) {
			r, d, err := chat(ctx, user("What is 17 + 25? Answer briefly."), with)
			if err != nil {
				return false, nil, err
			}
			m := r.Choices[0].Message
			leaked := strings.Contains(m.Content, "<think>") || strings.Contains(m.Content, "</think>")
			return m.Reasoning == "" && !leaked && strings.Contains(m.Content, "42"), map[string]any{
				"reasoning_chars": len(m.Reasoning), "think_tag_in_content": leaked, "ms": d.Milliseconds(),
				"completion_tokens": r.Usage.Completion, "finish": r.Choices[0].FinishReason,
			}, nil
		})
		// Later probes use the first mechanism observed to work, not assumed to.
		if mechanism == "none worked" && out[len(out)-1].OK {
			noThink, mechanism = with, name
		}
	}

	with := func(extra map[string]any) map[string]any {
		m := maps.Clone(noThink)
		maps.Copy(m, extra)
		return m
	}

	for _, lang := range []struct{ name, prompt string }{
		{"en", "What time is it in Tokyo?"}, {"es", "¿Qué hora es en Tokio?"},
	} {
		probe("tool_round_trip_"+lang.name, 120*time.Second, func(ctx context.Context) (bool, any, error) {
			msgs := user(lang.prompt)
			r, _, err := chat(ctx, msgs, with(map[string]any{"tools": tool}))
			if err != nil {
				return false, nil, err
			}
			m := r.Choices[0].Message
			if len(m.ToolCalls) != 1 {
				return false, map[string]any{"tool_calls": len(m.ToolCalls), "finish": r.Choices[0].FinishReason,
					"raw_tag_in_content": strings.Contains(m.Content, "<tool_call>")}, nil
			}
			tc := m.ToolCalls[0]
			msgs = append(msgs, bench.Message{Role: "assistant", ToolCalls: []bench.ToolCall{tc}},
				bench.Message{Role: "tool", ToolCallID: tc.ID, Content: "2026-01-15T21:37:00+09:00"})
			f, _, err := chat(ctx, msgs, with(map[string]any{"tools": tool}))
			if err != nil {
				return false, nil, err
			}
			a := f.Choices[0].Message
			grounded := strings.Contains(a.Content, "21:37") || strings.Contains(a.Content, "9:37")
			return tc.ID != "" && tc.Function.Name == "get_time" && json.Valid([]byte(tc.Function.Arguments)) && grounded,
				map[string]any{"id_present": tc.ID != "", "name": tc.Function.Name, "args": tc.Function.Arguments,
					"grounded": grounded, "prompt_tokens": []int{r.Usage.Prompt, f.Usage.Prompt}}, nil
		})
	}
	probe("tool_not_forced_on_chat", 90*time.Second, func(ctx context.Context) (bool, any, error) {
		r, _, err := chat(ctx, user("Hello!"), with(map[string]any{"tools": tool}))
		if err != nil {
			return false, nil, err
		}
		return len(r.Choices[0].Message.ToolCalls) == 0, nil, nil
	})

	// Token accounting: template + tokenize against measured usage.
	for _, tc := range []struct {
		name string
		with map[string]any
	}{{"count_plain", noThink}, {"count_with_tools", with(map[string]any{"tools": tool})}} {
		probe(tc.name, 90*time.Second, func(ctx context.Context) (bool, any, error) {
			msgs := user("What time is it in Tokyo?")
			body := map[string]any{"messages": msgs}
			maps.Copy(body, tc.with)
			var tpl struct {
				Prompt string `json:"prompt"`
			}
			if err := cl.Do(ctx, http.MethodPost, cl.Root()+"/apply-template", body, &tpl); err != nil {
				return false, nil, err
			}
			if tpl.Prompt == "" { // some servers answer 200 to unknown endpoints
				return false, "apply-template not supported", nil
			}
			var tok struct {
				Tokens []json.RawMessage `json:"tokens"`
			}
			if err := cl.Do(ctx, http.MethodPost, cl.Root()+"/tokenize",
				map[string]any{"content": tpl.Prompt, "add_special": true, "parse_special": true}, &tok); err != nil {
				return false, nil, err
			}
			r, _, err := chat(ctx, msgs, tc.with)
			if err != nil {
				return false, nil, err
			}
			return len(tok.Tokens) == r.Usage.Prompt, map[string]any{"counted": len(tok.Tokens), "usage": r.Usage.Prompt,
				"tools_rendered": strings.Contains(tpl.Prompt, "get_time")}, nil
		})
	}

	probe("context_overflow_is_error", 120*time.Second, func(ctx context.Context) (bool, any, error) {
		_, _, err := chat(ctx, user(strings.Repeat("word ", 60000)), noThink)
		var he *bench.HTTPError
		if errors.As(err, &he) {
			return he.Status >= 400 && he.Status < 500, map[string]any{"status": he.Status,
				"typed": strings.Contains(he.Body, "exceed_context_size_error")}, nil
		}
		return false, "no HTTP error: the server may have truncated silently", err
	})

	probe("prefix_cache_reuse", 180*time.Second, func(ctx context.Context) (bool, any, error) {
		sys := bench.Message{Role: "system", Content: strings.Repeat("Answer briefly and truthfully. ", 60)}
		var t []*bench.Timings
		for _, q := range []string{"Say one.", "Say two."} {
			r, _, err := chat(ctx, []bench.Message{sys, {Role: "user", Content: q}}, noThink)
			if err != nil {
				return false, nil, err
			}
			if r.Timings == nil {
				return false, "timings not reported", nil
			}
			t = append(t, r.Timings)
		}
		return t[1].CacheN > 200, map[string]any{"first": t[0], "second": t[1]}, nil
	})

	// How much does changing the exposed tools cost (plan risk 2)?
	probe("tool_set_change_cache", 180*time.Second, func(ctx context.Context) (bool, any, error) {
		msgs := []bench.Message{{Role: "system", Content: strings.Repeat("Answer briefly and truthfully. ", 30)},
			{Role: "user", Content: "Say one."}}
		detail := map[string]any{}
		for _, step := range []struct {
			name string
			with map[string]any
		}{{"1_tools", with(map[string]any{"tools": tool})}, {"2_same_tools", with(map[string]any{"tools": tool})}, {"3_no_tools", noThink}} {
			r, _, err := chat(ctx, msgs, step.with)
			if err != nil {
				return false, nil, err
			}
			if r.Timings == nil {
				return false, "timings not reported", nil
			}
			detail[step.name] = r.Timings
		}
		return true, detail, nil
	})

	b, _ := json.MarshalIndent(map[string]any{
		"model": *model, "no_think_mechanism": mechanism, "utc": time.Now().UTC().Format(time.RFC3339), "probes": out,
	}, "", "  ")
	fmt.Fprintln(os.Stdout, string(b))
}
