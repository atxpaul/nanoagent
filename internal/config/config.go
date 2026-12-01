// Package config parses the configuration strictly: unknown fields, invalid
// combinations and missing secrets stop the program at startup.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"

	"go.yaml.in/yaml/v3"
)

type Config struct {
	Model         Model         `yaml:"model"`
	Agent         Agent         `yaml:"agent"`
	Session       Session       `yaml:"session"`
	Tools         Tools         `yaml:"tools"`
	Channels      Channels      `yaml:"channels"`
	Store         Store         `yaml:"store"`
	Observability Observability `yaml:"observability"`
}

type Model struct {
	BaseURL          string  `yaml:"base_url"`
	Name             string  `yaml:"name"`
	Reasoning        bool    `yaml:"reasoning"`
	ReasoningControl string  `yaml:"reasoning_control"`
	Temperature      float64 `yaml:"temperature"`
	ContextWindow    int     `yaml:"context_window"`
	MaxInputTokens   int     `yaml:"max_input_tokens"`
	MaxOutputTokens  int     `yaml:"max_output_tokens"`
	// MaxAnswerTokens applies to answers written after a tool has run.
	MaxAnswerTokens int `yaml:"max_answer_tokens"`
}

type Agent struct {
	MaxLLMCalls        int           `yaml:"max_llm_calls"`
	MaxToolCalls       int           `yaml:"max_tool_calls"`
	MaxExposedTools    int           `yaml:"max_exposed_tools"`
	MaxGeneratedTokens int           `yaml:"max_generated_tokens_per_turn"`
	TurnTimeout        time.Duration `yaml:"turn_timeout"`
	ToolTimeout        time.Duration `yaml:"tool_timeout"`
	Concurrency        int           `yaml:"concurrency"`
	QueueCapacity      int           `yaml:"queue_capacity"`
}

type Session struct {
	HistoryTokenBudget int           `yaml:"history_token_budget"`
	IdleTTL            time.Duration `yaml:"idle_ttl"`
}

type Tools struct {
	Timezone string `yaml:"timezone"`
	// Workspace is the only directory the file tools can read.
	Workspace string   `yaml:"workspace"`
	Enabled   []string `yaml:"enabled"`
	PicoClaw  struct {
		Enabled bool `yaml:"enabled"`
	} `yaml:"picoclaw"`
	Exec struct {
		Enabled bool `yaml:"enabled"`
	} `yaml:"exec"`
}

type Channels struct {
	Telegram Telegram `yaml:"telegram"`
}

type Telegram struct {
	Enabled        bool    `yaml:"enabled"`
	Token          string  `yaml:"token"`
	AllowedUserIDs []int64 `yaml:"allowed_user_ids"`
	AllowedChatIDs []int64 `yaml:"allowed_chat_ids"`
}

// Store holds tool settings entered over a channel, encrypted at rest.
type Store struct {
	Path string `yaml:"path"`
	Key  string `yaml:"key"` // ${VAR} holding 32 random bytes in base64
}

type Observability struct {
	LogLevel string `yaml:"log_level"`
}

func Default() Config {
	var c Config
	c.Model = Model{
		BaseURL: "http://127.0.0.1:8080/v1", Name: "qwen3-4b", ReasoningControl: "template_kwargs",
		Temperature: 0.2, ContextWindow: 4096, MaxInputTokens: 2048, MaxOutputTokens: 128, MaxAnswerTokens: 256,
	}
	c.Agent = Agent{
		MaxLLMCalls: 3, MaxToolCalls: 2, MaxExposedTools: 3, MaxGeneratedTokens: 384,
		TurnTimeout: time.Minute, ToolTimeout: 10 * time.Second, Concurrency: 1, QueueCapacity: 4,
	}
	c.Session = Session{HistoryTokenBudget: 500, IdleTTL: 7 * 24 * time.Hour}
	c.Tools.Enabled = []string{"get_time"}
	c.Observability.LogLevel = "info"
	return c
}

// Load reads path over the defaults. getenv resolves secret references.
func Load(path string, getenv func(string) string) (Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	return Parse(b, getenv)
}

func Parse(b []byte, getenv func(string) string) (Config, error) {
	c := Default()
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil && !errors.Is(err, io.EOF) {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		return Config{}, errors.New("config: only one YAML document is allowed")
	}
	if c.Channels.Telegram.Enabled {
		v, err := secret("channels.telegram.token", c.Channels.Telegram.Token, getenv)
		if err != nil {
			return Config{}, err
		}
		c.Channels.Telegram.Token = v
	} else {
		c.Channels.Telegram.Token = "" // not needed, so not kept in memory
	}
	if c.Store.Path != "" {
		v, err := secret("store.key", c.Store.Key, getenv)
		if err != nil {
			return Config{}, err
		}
		c.Store.Key = v
	} else {
		c.Store.Key = ""
	}
	return c, c.validate()
}

var envRef = regexp.MustCompile(`^\$\{([A-Za-z_][A-Za-z0-9_]*)\}$`)

// secret requires a whole-value ${VAR}: literals in the file are refused.
func secret(field, v string, getenv func(string) string) (string, error) {
	m := envRef.FindStringSubmatch(v)
	if m == nil {
		return "", fmt.Errorf("config: %s must be a ${VAR} reference", field)
	}
	s := getenv(m[1])
	if s == "" {
		return "", fmt.Errorf("config: %s: environment variable %s is not set", field, m[1])
	}
	return s, nil
}

func (c Config) validate() error {
	var errs []error
	check := func(ok bool, format string, a ...any) {
		if !ok {
			errs = append(errs, fmt.Errorf("config: "+format, a...))
		}
	}
	u, err := url.Parse(c.Model.BaseURL)
	check(err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && u.User == nil,
		"model.base_url must be an http(s) URL without credentials")
	check(c.Model.Name != "", "model.name is required")
	check(slices.Contains([]string{"template_kwargs", "reasoning_effort", "server"}, c.Model.ReasoningControl),
		"model.reasoning_control must be template_kwargs, reasoning_effort or server")
	check(c.Model.Temperature >= 0 && c.Model.Temperature <= 2, "model.temperature must be within 0 and 2")
	check(c.Model.MaxInputTokens > 0 && c.Model.MaxOutputTokens > 0 && c.Model.MaxAnswerTokens > 0,
		"model token limits must be positive")
	check(c.Model.MaxInputTokens+max(c.Model.MaxOutputTokens, c.Model.MaxAnswerTokens) <= c.Model.ContextWindow,
		"input and output limits exceed model.context_window")
	check(c.Agent.MaxLLMCalls >= 1 && c.Agent.MaxLLMCalls <= 5, "agent.max_llm_calls must be within 1 and 5")
	check(c.Agent.MaxToolCalls >= 0 && c.Agent.MaxToolCalls <= 5, "agent.max_tool_calls must be within 0 and 5")
	check(c.Agent.MaxExposedTools >= 0 && c.Agent.MaxExposedTools <= 5, "agent.max_exposed_tools must be within 0 and 5")
	check(c.Agent.MaxGeneratedTokens >= c.Model.MaxOutputTokens,
		"agent.max_generated_tokens_per_turn must be at least model.max_output_tokens")
	check(c.Agent.TurnTimeout > 0 && c.Agent.ToolTimeout > 0 && c.Agent.ToolTimeout <= c.Agent.TurnTimeout,
		"agent timeouts must be positive, and tool_timeout no longer than turn_timeout")
	check(c.Agent.Concurrency == 1, "agent.concurrency: only 1 is supported")
	check(c.Agent.QueueCapacity >= 1 && c.Agent.QueueCapacity <= 64, "agent.queue_capacity must be within 1 and 64")
	check(c.Session.HistoryTokenBudget >= 0 && c.Session.IdleTTL > 0, "session limits are invalid")
	if c.Tools.Timezone != "" {
		_, err := time.LoadLocation(c.Tools.Timezone)
		check(err == nil, "tools.timezone is not a known IANA zone")
	}
	if slices.Contains(c.Tools.Enabled, "read_file") || slices.Contains(c.Tools.Enabled, "list_dir") {
		check(filepath.IsAbs(c.Tools.Workspace), "tools.workspace must be an absolute path when file tools are enabled")
	}
	check(!c.Tools.PicoClaw.Enabled, "tools.picoclaw.enabled: this build has no PicoClaw adapter")
	check(!c.Tools.Exec.Enabled, "tools.exec.enabled: not supported")
	if t := c.Channels.Telegram; t.Enabled {
		check(len(t.AllowedUserIDs) > 0 && len(t.AllowedChatIDs) > 0,
			"channels.telegram needs allowed_user_ids and allowed_chat_ids")
	}
	if c.Store.Path != "" {
		check(filepath.IsAbs(c.Store.Path), "store.path must be absolute")
		if c.Tools.Workspace != "" {
			rel, err := filepath.Rel(c.Tools.Workspace, c.Store.Path)
			check(err != nil || !filepath.IsLocal(rel), "store.path must not be inside tools.workspace")
		}
	}
	check(slices.Contains([]string{"debug", "info", "warn", "error"}, c.Observability.LogLevel),
		"observability.log_level is invalid")
	return errors.Join(errs...)
}
