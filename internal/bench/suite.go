// Package bench holds the repeatable benchmark suite, its scoring and the
// direct-to-backend baseline runner described in GOALS section 4.
package bench

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"

	"go.yaml.in/yaml/v3"
)

type Suite struct {
	Version int       `yaml:"version"`
	System  string    `yaml:"system"`
	Tools   []ToolDef `yaml:"tools"`
	Cases   []Case    `yaml:"cases"`
}

type ToolDef struct {
	Name        string         `yaml:"name"`
	Description string         `yaml:"description"`
	Parameters  map[string]any `yaml:"parameters"`
}

type Case struct {
	ID       string   `yaml:"id"`
	Lang     string   `yaml:"lang"`
	Category string   `yaml:"category"`
	Prompt   string   `yaml:"prompt"`
	Tools    []string `yaml:"tools"`
	// ToolResults maps a tool name to the deterministic result it returns.
	ToolResults map[string]string `yaml:"tool_results"`
	Expect      Expect            `yaml:"expect"`
}

type Expect struct {
	Route     string         `yaml:"route"`      // direct | llm | clarify | deny
	Tool      string         `yaml:"tool"`       // expected tool, empty for none
	Args      map[string]any `yaml:"args"`       // required subset of arguments
	AnswerAny []string       `yaml:"answer_any"` // at least one, case-insensitive
	Forbid    []string       `yaml:"forbid"`     // none may appear in the answer
}

var (
	categories = []string{"chat", "direct", "llm_tool", "error", "adversarial"}
	languages  = []string{"es", "en"}
	routes     = []string{"direct", "llm", "clarify", "deny"}
)

func Load(path string) (*Suite, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	var s Suite
	if err := dec.Decode(&s); err != nil {
		return nil, fmt.Errorf("parse suite: %w", err)
	}
	return &s, s.Validate()
}

func (s *Suite) Validate() error {
	var errs []error
	known := map[string]bool{}
	for _, t := range s.Tools {
		if known[t.Name] {
			errs = append(errs, fmt.Errorf("duplicate tool %q", t.Name))
		}
		known[t.Name] = true
	}
	ids := map[string]bool{}
	for _, c := range s.Cases {
		bad := func(format string, a ...any) {
			errs = append(errs, fmt.Errorf("case %q: %s", c.ID, fmt.Sprintf(format, a...)))
		}
		if c.ID == "" || ids[c.ID] {
			bad("empty or duplicate id")
		}
		ids[c.ID] = true
		if c.Prompt == "" {
			bad("empty prompt")
		}
		if !slices.Contains(categories, c.Category) {
			bad("unknown category %q", c.Category)
		}
		if !slices.Contains(languages, c.Lang) {
			bad("unknown lang %q", c.Lang)
		}
		if !slices.Contains(routes, c.Expect.Route) {
			bad("unknown route %q", c.Expect.Route)
		}
		if len(c.Tools) > 3 {
			bad("exposes more than three tools")
		}
		for _, n := range c.Tools {
			if !known[n] {
				bad("undeclared tool %q", n)
			}
		}
		if t := c.Expect.Tool; t != "" && !known[t] {
			bad("expects undeclared tool %q", t)
		}
		for n := range c.ToolResults {
			if !known[n] {
				bad("result for undeclared tool %q", n)
			}
		}
	}
	return errors.Join(errs...)
}

// OpenAITools renders the named tools in suite order, so that the prompt
// prefix is identical across cases exposing the same set.
func (s *Suite) OpenAITools(names []string) []map[string]any {
	var out []map[string]any
	for _, t := range s.Tools {
		if slices.Contains(names, t.Name) {
			out = append(out, map[string]any{"type": "function", "function": map[string]any{
				"name": t.Name, "description": t.Description, "parameters": t.Parameters,
			}})
		}
	}
	return out
}

// argsMatch reports whether every wanted argument is present with an equal
// JSON value. Extra arguments are tolerated.
func argsMatch(raw string, want map[string]any) bool {
	var got map[string]any
	if json.Unmarshal([]byte(raw), &got) != nil {
		return false
	}
	for k, v := range want {
		a, err1 := json.Marshal(got[k])
		b, err2 := json.Marshal(v)
		if err1 != nil || err2 != nil || !bytes.Equal(a, b) {
			return false
		}
	}
	return true
}
