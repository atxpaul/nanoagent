// Package llm defines the model contract and its llama.cpp HTTP adapter.
// Providers never execute tools.
package llm

import (
	"context"
	"encoding/json"
	"errors"
)

type Role string

const (
	System    Role = "system"
	User      Role = "user"
	Assistant Role = "assistant"
	ToolRole  Role = "tool"
)

type Message struct {
	Role       Role
	Content    string
	ToolCalls  []ToolCall
	ToolCallID string
}

type ToolCall struct {
	ID        string
	Name      string
	Arguments string // raw JSON text, unvalidated
}

type ToolDef struct {
	Name        string
	Description string
	Schema      json.RawMessage
}

type CompletionRequest struct {
	Messages  []Message
	Tools     []ToolDef
	MaxTokens int
}

type Completion struct {
	Content   string
	ToolCalls []ToolCall
	Truncated bool // the backend stopped at the output limit
	Usage     *Usage
}

// Usage holds backend-measured counts; it is nil when none were reported.
type Usage struct {
	Prompt, Completion int
}

type Model interface {
	Complete(ctx context.Context, request CompletionRequest) (Completion, error)
}

var (
	ErrUnavailable = errors.New("model backend unavailable")
	ErrContext     = errors.New("prompt exceeds the model context")
	ErrProtocol    = errors.New("unexpected model backend response")
)
