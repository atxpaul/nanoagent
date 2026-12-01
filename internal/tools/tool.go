// Package tools holds the tool contract, the registry and the executor, which
// is the only path that may run a tool.
package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/google/jsonschema-go/jsonschema"

	"nanoagent/internal/policy"
)

type ToolSpec struct {
	Name        string
	Description string
	Schema      json.RawMessage
	ReadOnly    bool
	Tags        []string
}

type ToolResult struct {
	Data      json.RawMessage // structured form, used by deterministic formatters
	Text      string          // model-visible form
	Truncated bool
}

type Tool interface {
	Spec() ToolSpec
	Execute(ctx context.Context, args json.RawMessage) (ToolResult, error)
}

var (
	ErrUnknown     = errors.New("unknown tool")
	ErrDenied      = errors.New("tool not permitted")
	ErrInvalidArgs = errors.New("invalid arguments")
	ErrDuplicate   = errors.New("duplicate tool call")
	ErrLimit       = errors.New("tool call limit reached")
)

type entry struct {
	tool   Tool
	spec   ToolSpec
	schema *jsonschema.Resolved
}

type Registry struct {
	byName map[string]entry
	order  []string
}

func NewRegistry() *Registry { return &Registry{byName: map[string]entry{}} }

// Register rejects duplicates, writable tools and schemas that are invalid or
// tolerate undeclared arguments.
func (r *Registry) Register(t Tool) error {
	s := t.Spec()
	if s.Name == "" {
		return errors.New("tool without a name")
	}
	if _, ok := r.byName[s.Name]; ok {
		return fmt.Errorf("tool %q registered twice", s.Name)
	}
	if !s.ReadOnly {
		return fmt.Errorf("tool %q: only read-only tools are supported", s.Name)
	}
	var top struct {
		Type       string `json:"type"`
		Additional *bool  `json:"additionalProperties"`
	}
	if err := json.Unmarshal(s.Schema, &top); err != nil {
		return fmt.Errorf("tool %q: schema: %w", s.Name, err)
	}
	if top.Type != "object" || top.Additional == nil || *top.Additional {
		return fmt.Errorf("tool %q: schema must be an object with additionalProperties false", s.Name)
	}
	var sch jsonschema.Schema
	if err := json.Unmarshal(s.Schema, &sch); err != nil {
		return fmt.Errorf("tool %q: schema: %w", s.Name, err)
	}
	res, err := sch.Resolve(nil)
	if err != nil {
		return fmt.Errorf("tool %q: schema: %w", s.Name, err)
	}
	r.byName[s.Name] = entry{t, s, res}
	r.order = append(r.order, s.Name)
	return nil
}

// Specs returns every registered spec in registration order. Descriptions are
// read again, so a tool may mention settings changed at run time; the schema
// stays the one validated at registration.
func (r *Registry) Specs() []ToolSpec {
	out := make([]ToolSpec, 0, len(r.order))
	for _, n := range r.order {
		s := r.byName[n].spec
		s.Description = r.byName[n].tool.Spec().Description
		out = append(out, s)
	}
	return out
}

// Tool returns a registered tool, for running an approved action.
func (r *Registry) Tool(name string) (Tool, bool) {
	e, ok := r.byName[name]
	return e.tool, ok
}

func (r *Registry) Has(name string) bool { _, ok := r.byName[name]; return ok }

// Turn is the per-request execution state: who is calling, which tools were
// selected, and what has already run.
type Turn struct {
	Caller   policy.Identity
	Selected []string
	MaxCalls int
	calls    int
	seen     map[string]bool
}

func (t *Turn) Calls() int { return t.calls }

type Executor struct {
	reg      *Registry
	pol      *policy.Policy
	timeout  time.Duration
	maxBytes int
}

func NewExecutor(r *Registry, p *policy.Policy, timeout time.Duration, maxBytes int) *Executor {
	return &Executor{r, p, timeout, maxBytes}
}

// Execute checks, in order: selection, permission, schema, duplication and
// call budget. Only then does the tool run, under its own deadline.
func (e *Executor) Execute(ctx context.Context, t *Turn, name string, args json.RawMessage) (ToolResult, error) {
	en, ok := e.reg.byName[name]
	if !ok {
		return ToolResult{}, ErrUnknown
	}
	if !slices.Contains(t.Selected, name) || !e.pol.AllowTool(t.Caller, name) {
		return ToolResult{}, ErrDenied
	}
	if len(bytes.TrimSpace(args)) == 0 {
		args = json.RawMessage("{}")
	}
	var v any
	if err := json.Unmarshal(args, &v); err != nil {
		return ToolResult{}, fmt.Errorf("%w: not valid JSON", ErrInvalidArgs)
	}
	if err := en.schema.Validate(v); err != nil {
		return ToolResult{}, fmt.Errorf("%w: do not match the schema", ErrInvalidArgs)
	}
	canonical, err := json.Marshal(v)
	if err != nil {
		return ToolResult{}, ErrInvalidArgs
	}
	key := name + "\x00" + string(canonical)
	if t.seen[key] {
		return ToolResult{}, ErrDuplicate
	}
	if t.calls >= t.MaxCalls {
		return ToolResult{}, ErrLimit
	}
	if err := ctx.Err(); err != nil {
		return ToolResult{}, err
	}
	if t.seen == nil {
		t.seen = map[string]bool{}
	}
	t.seen[key] = true
	t.calls++

	timeout := e.timeout
	if to, ok := en.tool.(Timeouter); ok {
		timeout = to.Timeout()
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := en.tool.Execute(ctx, canonical)
	if err != nil {
		return ToolResult{}, err
	}
	if len(res.Text) > e.maxBytes {
		cut := e.maxBytes
		for cut > 0 && !utf8.RuneStart(res.Text[cut]) {
			cut--
		}
		res.Text, res.Truncated = res.Text[:cut], true
	}
	if !utf8.ValidString(res.Text) {
		return ToolResult{}, errors.New("tool returned invalid text")
	}
	return res, nil
}
