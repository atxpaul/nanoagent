package ctxbudget

import (
	"context"
	"errors"
	"strings"
	"testing"

	"nanoagent/internal/llm"
	"nanoagent/internal/session"
)

type fixed struct {
	n   int
	err error
}

func (f fixed) CountTokens(_ context.Context, m []llm.Message, _ []llm.ToolDef) (int, error) {
	return f.n * len(m), f.err
}

func history(n int) []session.Exchange {
	var h []session.Exchange
	for i := 0; i < n; i++ {
		h = append(h, session.Exchange{User: string(rune('a' + i)), Assistant: "r"})
	}
	return h
}

func TestBuildDropsOldestWholeExchanges(t *testing.T) {
	cur := []llm.Message{{Role: llm.User, Content: "now"}}
	b, err := Build(context.Background(), Counter{fixed{n: 10}}, Input{System: "s", History: history(5), Current: cur, HistoryTo: 10000, Max: 65})
	// system + current + 2 exchanges of 2 messages = 60 tokens
	if err != nil || !b.Measured || b.Tokens != 60 || b.Dropped != 3 || b.Messages[1].Content != "d" {
		t.Fatalf("%+v %v", b, err)
	}
	if b.Messages[0].Role != llm.System || b.Messages[len(b.Messages)-1].Content != "now" {
		t.Fatal("system or current message lost")
	}
}

func TestBuildRespectsHistoryBudget(t *testing.T) {
	b, err := Build(context.Background(), Counter{}, Input{History: history(8), HistoryTo: 0, Max: 1000})
	if err != nil || b.Dropped != 8 || b.Measured {
		t.Fatalf("%+v %v", b, err)
	}
}

func TestBuildRefusesWhatCannotFit(t *testing.T) {
	cur := []llm.Message{{Role: llm.User, Content: strings.Repeat("x", 9000)}}
	if _, err := Build(context.Background(), Counter{}, Input{Current: cur, History: history(2), HistoryTo: 500, Max: 2048}); !errors.Is(err, ErrTooLarge) {
		t.Fatal(err)
	}
}

func TestCountFallsBackToEstimate(t *testing.T) {
	m := []llm.Message{{Role: llm.User, Content: "hello"}}
	n, measured, err := Counter{fixed{err: llm.ErrNoTokenizer}}.Count(context.Background(), m, nil)
	if err != nil || measured || n != Estimate(m, nil) {
		t.Fatal(n, measured, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := (Counter{fixed{err: context.Canceled}}).Count(ctx, m, nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
