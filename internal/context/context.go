// Package ctxbudget keeps every model call inside the configured input budget.
package ctxbudget

import (
	"context"
	"errors"

	"nanoagent/internal/llm"
	"nanoagent/internal/session"
)

var ErrTooLarge = errors.New("request does not fit the input budget")

// Tokenizer is implemented by backends that can count exactly.
type Tokenizer interface {
	CountTokens(ctx context.Context, msgs []llm.Message, tools []llm.ToolDef) (int, error)
}

type Counter struct {
	Exact Tokenizer // may be nil
}

// Count returns the token count and whether it was measured by the backend.
// Only cancellation is an error: anything else falls back to the estimate.
func (c Counter) Count(ctx context.Context, msgs []llm.Message, tools []llm.ToolDef) (int, bool, error) {
	if c.Exact != nil {
		n, err := c.Exact.CountTokens(ctx, msgs, tools)
		if err == nil {
			return n, true, nil
		}
		if ctx.Err() != nil {
			return 0, false, ctx.Err()
		}
	}
	return Estimate(msgs, tools), false, nil
}

// Estimate is deliberately pessimistic (2.5 bytes per token plus template
// overhead). It is never reported as a measurement.
func Estimate(msgs []llm.Message, tools []llm.ToolDef) int {
	n := 16
	for _, m := range msgs {
		n += 10 + text(m.Content)
		for _, c := range m.ToolCalls {
			n += 24 + text(c.Name) + text(c.Arguments)
		}
	}
	if len(tools) > 0 {
		n += 160
	}
	for _, t := range tools {
		n += 24 + text(t.Name) + text(t.Description) + text(string(t.Schema))
	}
	return n
}

func text(s string) int { return (len(s)*2 + 4) / 5 }

type Input struct {
	System    string
	History   []session.Exchange
	Current   []llm.Message // current user message and this turn's tool traffic
	Tools     []llm.ToolDef
	HistoryTo int // history token budget
	Max       int // hard input budget
}

type Built struct {
	Messages []llm.Message
	Tokens   int
	Measured bool
	Dropped  int // exchanges left out
}

// Build drops the oldest whole exchanges until the request fits. System text
// and the current turn are never trimmed.
func Build(ctx context.Context, c Counter, in Input) (Built, error) {
	kept := in.History
	for len(kept) > 0 && Estimate(flatten(kept), nil) > in.HistoryTo {
		kept = kept[1:]
	}
	for {
		msgs := []llm.Message{{Role: llm.System, Content: in.System}}
		msgs = append(msgs, flatten(kept)...)
		msgs = append(msgs, in.Current...)
		n, measured, err := c.Count(ctx, msgs, in.Tools)
		if err != nil {
			return Built{}, err
		}
		if n <= in.Max {
			return Built{msgs, n, measured, len(in.History) - len(kept)}, nil
		}
		if len(kept) == 0 {
			return Built{}, ErrTooLarge
		}
		kept = kept[1:]
	}
}

func flatten(h []session.Exchange) []llm.Message {
	out := make([]llm.Message, 0, 2*len(h))
	for _, x := range h {
		out = append(out, llm.Message{Role: llm.User, Content: x.User}, llm.Message{Role: llm.Assistant, Content: x.Assistant})
	}
	return out
}
