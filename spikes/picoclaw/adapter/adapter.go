// Package adapter is the M0 spike: it exposes two PicoClaw filesystem tools
// behind NanoAgent-style contracts. No upstream type crosses this package.
package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	fstools "github.com/sipeed/picoclaw/pkg/tools/fs"
	toolshared "github.com/sipeed/picoclaw/pkg/tools/shared"
)

type Spec struct {
	Name, Description string
	Schema            json.RawMessage
}

type Result struct {
	Text      string
	Truncated bool
}

type Tool interface {
	Spec() Spec
	Execute(ctx context.Context, args json.RawMessage) (Result, error)
}

var ErrUnsupported = errors.New("unsupported upstream result")

type wrapped struct {
	up       toolshared.Tool
	maxBytes int
}

// New instantiates only read_file and list_dir, restricted to workspace.
func New(workspace string, maxBytes int) []Tool {
	return []Tool{
		&wrapped{fstools.NewReadFileTool(workspace, true, maxBytes), maxBytes},
		&wrapped{fstools.NewListDirTool(workspace, true), maxBytes},
	}
}

func (w *wrapped) Spec() Spec {
	b, _ := json.Marshal(w.up.Parameters())
	return Spec{w.up.Name(), w.up.Description(), b}
}

func (w *wrapped) Execute(ctx context.Context, raw json.RawMessage) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	var args map[string]any
	if err := json.Unmarshal(raw, &args); err != nil {
		return Result{}, fmt.Errorf("invalid arguments: %w", err)
	}
	r := w.up.Execute(ctx, args)
	switch {
	case r == nil:
		return Result{}, fmt.Errorf("%w: nil", ErrUnsupported)
	case r.Async:
		return Result{}, fmt.Errorf("%w: async", ErrUnsupported)
	case r.IsError:
		return Result{}, errors.New(r.ForLLM)
	}
	out := Result{Text: r.ForLLM}
	if limit := w.maxBytes + 512; len(out.Text) > limit { // 512: header allowance
		out.Text, out.Truncated = out.Text[:limit], true
	}
	return out, nil
}
