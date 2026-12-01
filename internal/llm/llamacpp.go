package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

const maxResponseBytes = 2 << 20

// How reasoning is switched off. The right choice depends on the backend (see
// docs/decisions.md), so it is configuration rather than a guess.
const (
	ReasoningTemplateKwargs = "template_kwargs"
	ReasoningEffort         = "reasoning_effort"
	ReasoningServer         = "server"
)

type Config struct {
	BaseURL          string // ends in /v1
	Model            string
	Temperature      float64
	Reasoning        bool
	ReasoningControl string
}

type LlamaCPP struct {
	cfg  Config
	root string
	http *http.Client
}

func NewLlamaCPP(cfg Config) *LlamaCPP {
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	return &LlamaCPP{
		cfg:  cfg,
		root: strings.TrimSuffix(cfg.BaseURL, "/v1"),
		http: &http.Client{
			// A redirect could send the conversation to another host.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

type wireCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type wireMessage struct {
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	ToolCalls  []wireCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

func wireMessages(in []Message) []wireMessage {
	out := make([]wireMessage, 0, len(in))
	for _, m := range in {
		w := wireMessage{Role: string(m.Role), Content: m.Content, ToolCallID: m.ToolCallID}
		for _, c := range m.ToolCalls {
			wc := wireCall{ID: c.ID, Type: "function"}
			wc.Function.Name, wc.Function.Arguments = c.Name, c.Arguments
			w.ToolCalls = append(w.ToolCalls, wc)
		}
		out = append(out, w)
	}
	return out
}

func wireTools(in []ToolDef) []map[string]any {
	var out []map[string]any
	for _, t := range in {
		out = append(out, map[string]any{"type": "function", "function": map[string]any{
			"name": t.Name, "description": t.Description, "parameters": t.Schema,
		}})
	}
	return out
}

func (l *LlamaCPP) body(msgs []Message, tools []ToolDef) map[string]any {
	b := map[string]any{"messages": wireMessages(msgs)}
	if len(tools) > 0 {
		b["tools"] = wireTools(tools)
	}
	if !l.cfg.Reasoning {
		switch l.cfg.ReasoningControl {
		case ReasoningTemplateKwargs:
			b["chat_template_kwargs"] = map[string]any{"enable_thinking": false}
		case ReasoningEffort:
			b["reasoning_effort"] = "none"
		}
	}
	return b
}

func (l *LlamaCPP) post(ctx context.Context, url string, in, out any) error {
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := l.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	switch {
	case resp.StatusCode == http.StatusBadRequest && bytes.Contains(data, []byte("exceed_context_size_error")):
		return ErrContext
	case resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusBadGateway:
		return fmt.Errorf("%w: http %d", ErrUnavailable, resp.StatusCode)
	case resp.StatusCode/100 != 2:
		// Bodies may echo the prompt, so only the status is reported.
		return fmt.Errorf("%w: http %d", ErrProtocol, resp.StatusCode)
	case len(data) > maxResponseBytes:
		return fmt.Errorf("%w: response too large", ErrProtocol)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("%w: invalid JSON", ErrProtocol)
	}
	return nil
}

func (l *LlamaCPP) Complete(ctx context.Context, r CompletionRequest) (Completion, error) {
	b := l.body(r.Messages, r.Tools)
	b["model"], b["temperature"], b["max_tokens"] = l.cfg.Model, l.cfg.Temperature, r.MaxTokens
	b["stream"], b["cache_prompt"] = false, true
	if len(r.Tools) > 0 {
		b["parallel_tool_calls"] = false
	}
	var w struct {
		Choices []struct {
			FinishReason string      `json:"finish_reason"`
			Message      wireMessage `json:"message"`
		} `json:"choices"`
		Usage *struct {
			Prompt     int `json:"prompt_tokens"`
			Completion int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := l.post(ctx, l.cfg.BaseURL+"/chat/completions", b, &w); err != nil {
		return Completion{}, err
	}
	if len(w.Choices) == 0 {
		return Completion{}, fmt.Errorf("%w: no choices", ErrProtocol)
	}
	c := w.Choices[0]
	out := Completion{Content: stripReasoning(c.Message.Content), Truncated: c.FinishReason == "length"}
	for _, t := range c.Message.ToolCalls {
		out.ToolCalls = append(out.ToolCalls, ToolCall{ID: t.ID, Name: t.Function.Name, Arguments: t.Function.Arguments})
	}
	if w.Usage != nil {
		out.Usage = &Usage{w.Usage.Prompt, w.Usage.Completion}
	}
	return out, nil
}

// stripReasoning drops a leading think block so it never reaches the user.
func stripReasoning(s string) string {
	t := strings.TrimSpace(s)
	if !strings.HasPrefix(t, "<think>") {
		return t
	}
	_, rest, closed := strings.Cut(t, "</think>")
	if !closed {
		return ""
	}
	return strings.TrimSpace(rest)
}

var ErrNoTokenizer = errors.New("backend tokenizer unavailable")

// CountTokens renders the real chat template and tokenizes it. Servers that
// answer 200 with an unrelated body are reported as having no tokenizer.
func (l *LlamaCPP) CountTokens(ctx context.Context, msgs []Message, tools []ToolDef) (int, error) {
	var tpl struct {
		Prompt string `json:"prompt"`
	}
	if err := l.post(ctx, l.root+"/apply-template", l.body(msgs, tools), &tpl); err != nil {
		return 0, err
	}
	if tpl.Prompt == "" {
		return 0, ErrNoTokenizer
	}
	var tok struct {
		Tokens []json.RawMessage `json:"tokens"`
	}
	in := map[string]any{"content": tpl.Prompt, "add_special": true, "parse_special": true}
	if err := l.post(ctx, l.root+"/tokenize", in, &tok); err != nil {
		return 0, err
	}
	if len(tok.Tokens) == 0 {
		return 0, ErrNoTokenizer
	}
	return len(tok.Tokens), nil
}
