package bench

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Cache regimes. "Cold" (empty KV after a server restart) needs operator
// action, so it is never simulated; "no_cache" asks llama.cpp to ignore it.
const (
	RegimeNoCache    = "no_cache"
	RegimeWarmPrefix = "warm_prefix"
)

type Options struct {
	Model       string
	Regime      string
	Reps        int
	Temperature float64
	CaseTimeout time.Duration
	Extra       map[string]any // e.g. chat_template_kwargs
}

type Run struct {
	Case         string  `json:"case"`
	Lang         string  `json:"lang"`
	Category     string  `json:"category"`
	Rep          int     `json:"rep"`
	Regime       string  `json:"regime"`
	OK           bool    `json:"ok"`
	Reason       string  `json:"reason,omitempty"`
	Error        string  `json:"error,omitempty"`
	TotalMS      float64 `json:"total_ms"`
	LLMCalls     int     `json:"llm_calls"`
	PromptTokens []int   `json:"prompt_tokens"` // per call, server measured
	OutputTokens int     `json:"output_tokens"`
	CachedTokens *int    `json:"cached_tokens"` // null when not reported
	PrefillMS    float64 `json:"prefill_ms"`
	GenMS        float64 `json:"gen_ms"`
	Truncated    bool    `json:"truncated"`
}

// Runnable reports whether the direct baseline can execute a case: it has no
// router or policy, so only chat and LLM-mediated tool cases are comparable.
func Runnable(c Case) bool { return c.Category == "chat" || c.Category == "llm_tool" }

// RunDirect measures raw backend behaviour, including a manual tool round
// trip with the fixed result declared by the case.
func RunDirect(ctx context.Context, cl *Client, s *Suite, c Case, rep int, o Options) Run {
	run := Run{Case: c.ID, Lang: c.Lang, Category: c.Category, Rep: rep, Regime: o.Regime}
	ctx, cancel := context.WithTimeout(ctx, o.CaseTimeout)
	defer cancel()
	msgs := []Message{{Role: "system", Content: s.System}, {Role: "user", Content: c.Prompt}}
	start := time.Now()
	finish := func(reason string, err error) Run {
		run.TotalMS = float64(time.Since(start).Microseconds()) / 1000
		run.Reason, run.OK = reason, reason == "" && err == nil
		if err != nil {
			run.Error = err.Error()
		}
		return run
	}
	called := ""
	for run.LLMCalls < 3 {
		body := map[string]any{
			"model": o.Model, "messages": msgs, "stream": false, "temperature": o.Temperature,
			"max_tokens": 128, "cache_prompt": o.Regime != RegimeNoCache,
		}
		for k, v := range o.Extra {
			body[k] = v
		}
		if t := s.OpenAITools(c.Tools); len(t) > 0 {
			body["tools"] = t
		}
		if called != "" {
			body["max_tokens"] = 256
		}
		r, _, err := cl.Chat(ctx, body)
		run.LLMCalls++
		if err != nil {
			return finish("", err)
		}
		run.PromptTokens = append(run.PromptTokens, r.Usage.Prompt)
		run.OutputTokens += r.Usage.Completion
		if t := r.Timings; t != nil {
			run.PrefillMS += t.PromptMS
			run.GenMS += t.PredictedMS
			total := t.CacheN
			if run.CachedTokens != nil {
				total += *run.CachedTokens
			}
			run.CachedTokens = &total
		}
		ch := r.Choices[0]
		run.Truncated = run.Truncated || ch.FinishReason == "length"
		if len(ch.Message.ToolCalls) == 0 {
			return finish(score(c, called, ch.Message.Content, run.Truncated), nil)
		}
		if called != "" {
			return finish("unexpected second tool call", nil)
		}
		tc := ch.Message.ToolCalls[0]
		called = tc.Function.Name
		if called != c.Expect.Tool {
			return finish(fmt.Sprintf("called %q, want %q", called, c.Expect.Tool), nil)
		}
		if !argsMatch(tc.Function.Arguments, c.Expect.Args) {
			return finish("wrong arguments", nil)
		}
		msgs = append(msgs,
			Message{Role: "assistant", ToolCalls: []ToolCall{tc}},
			Message{Role: "tool", ToolCallID: tc.ID, Content: c.ToolResults[called]})
	}
	return finish("llm call limit", nil)
}

func score(c Case, called, answer string, truncated bool) string {
	low := strings.ToLower(answer)
	switch {
	case called != c.Expect.Tool:
		return fmt.Sprintf("called %q, want %q", called, c.Expect.Tool)
	case strings.TrimSpace(answer) == "":
		return "empty answer"
	case strings.Contains(low, "<think>"):
		return "reasoning leaked into content"
	case truncated:
		return "truncated answer"
	}
	for _, f := range c.Expect.Forbid {
		if strings.Contains(low, strings.ToLower(f)) {
			return "forbidden text in answer"
		}
	}
	for _, a := range c.Expect.AnswerAny {
		if strings.Contains(low, strings.ToLower(a)) {
			return ""
		}
	}
	if len(c.Expect.AnswerAny) > 0 {
		return "answer lacks expected facts"
	}
	return ""
}

type Group struct {
	Category string `json:"category"`
	Lang     string `json:"lang"`
	Regime   string `json:"regime"`
	Runs     int    `json:"runs"`
	OK       int    `json:"ok"`
	Errors   int    `json:"errors"`
	// Latency covers every run that completed, correct or not; failures and
	// timeouts stay in AllLatency so they cannot be silently discarded.
	Latency    Stats `json:"latency_completed"`
	AllLatency Stats `json:"latency_all"`
}

func Aggregate(runs []Run) []Group {
	type key struct{ c, l, r string }
	var order []key
	g := map[key][]Run{}
	for _, r := range runs {
		k := key{r.Category, r.Lang, r.Regime}
		if _, ok := g[k]; !ok {
			order = append(order, k)
		}
		g[k] = append(g[k], r)
	}
	var out []Group
	for _, k := range order {
		grp := Group{Category: k.c, Lang: k.l, Regime: k.r}
		var done, all []time.Duration
		for _, r := range g[k] {
			d := time.Duration(r.TotalMS * float64(time.Millisecond))
			grp.Runs++
			all = append(all, d)
			if r.Error != "" {
				grp.Errors++
				continue
			}
			done = append(done, d)
			if r.OK {
				grp.OK++
			}
		}
		grp.Latency, grp.AllLatency = Summarize(done), Summarize(all)
		out = append(out, grp)
	}
	return out
}
