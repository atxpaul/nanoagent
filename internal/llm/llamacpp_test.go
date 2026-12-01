package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func server(t *testing.T, status int, reply string) (*LlamaCPP, *string) {
	t.Helper()
	var body string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(reply))
	}))
	t.Cleanup(s.Close)
	return NewLlamaCPP(Config{BaseURL: s.URL + "/v1", Model: "m", ReasoningControl: ReasoningTemplateKwargs}), &body
}

func req() CompletionRequest {
	return CompletionRequest{Messages: []Message{{Role: User, Content: "hi"}}, MaxTokens: 9}
}

func TestCompleteText(t *testing.T) {
	l, body := server(t, 200, `{"choices":[{"finish_reason":"length","message":{"content":" <think>x</think>\n hey "}}],"usage":{"prompt_tokens":3,"completion_tokens":2}}`)
	c, err := l.Complete(context.Background(), req())
	if err != nil || c.Content != "hey" || !c.Truncated || c.Usage.Prompt != 3 {
		t.Fatalf("%+v %v", c, err)
	}
	if !strings.Contains(*body, `"enable_thinking":false`) || strings.Contains(*body, `"tools"`) {
		t.Error(*body)
	}
}

func TestCompleteToolCall(t *testing.T) {
	l, body := server(t, 200, `{"choices":[{"finish_reason":"tool_calls","message":{"content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"f","arguments":"{}"}}]}}]}`)
	r := req()
	r.Tools = []ToolDef{{Name: "f", Schema: json.RawMessage(`{"type":"object"}`)}}
	c, err := l.Complete(context.Background(), r)
	if err != nil || len(c.ToolCalls) != 1 || c.ToolCalls[0] != (ToolCall{"a", "f", "{}"}) || c.Usage != nil {
		t.Fatalf("%+v %v", c, err)
	}
	if !strings.Contains(*body, `"parallel_tool_calls":false`) {
		t.Error(*body)
	}
}

func TestErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		reply  string
		want   error
	}{
		"context":    {400, `{"error":{"type":"exceed_context_size_error","message":"hi secret"}}`, ErrContext},
		"bad":        {400, `hi secret`, ErrProtocol},
		"loading":    {503, ``, ErrUnavailable},
		"not json":   {200, `<html>`, ErrProtocol},
		"no choices": {200, `{}`, ErrProtocol},
		"redirect":   {302, ``, ErrProtocol},
	} {
		l, _ := server(t, tc.status, tc.reply)
		_, err := l.Complete(context.Background(), req())
		if !errors.Is(err, tc.want) || strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: %v", name, err)
		}
	}
	l := NewLlamaCPP(Config{BaseURL: "http://127.0.0.1:1/v1"})
	if _, err := l.Complete(context.Background(), req()); !errors.Is(err, ErrUnavailable) {
		t.Error(err)
	}
}

func TestDeadlineIsReported(t *testing.T) {
	release := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer s.Close()
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := NewLlamaCPP(Config{BaseURL: s.URL}).Complete(ctx, req()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
}

func TestCountTokens(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/apply-template" {
			_, _ = w.Write([]byte(`{"prompt":"x"}`))
		} else if r.URL.Path == "/tokenize" {
			_, _ = w.Write([]byte(`{"tokens":[1,2,3]}`))
		}
	}))
	defer s.Close()
	n, err := NewLlamaCPP(Config{BaseURL: s.URL + "/v1"}).CountTokens(context.Background(), req().Messages, nil)
	if n != 3 || err != nil {
		t.Fatal(n, err)
	}
	l, _ := server(t, 200, `{"error":"unknown endpoint"}`) // 200 is no proof of support
	if _, err := l.CountTokens(context.Background(), req().Messages, nil); !errors.Is(err, ErrNoTokenizer) {
		t.Fatal(err)
	}
}

func TestStripReasoning(t *testing.T) {
	for in, want := range map[string]string{"a": "a", "<think>a</think>b": "b", "<think>a": "", "x <think>y": "x <think>y"} {
		if got := stripReasoning(in); got != want {
			t.Errorf("%q -> %q", in, got)
		}
	}
}
