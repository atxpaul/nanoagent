package config

import (
	"strings"
	"testing"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestDefaultsAreValid(t *testing.T) {
	if _, err := Parse(nil, env(nil)); err != nil {
		t.Fatal(err)
	}
}

func TestRejects(t *testing.T) {
	for name, tc := range map[string]struct{ yaml, want string }{
		"unknown field":    {"model: {bogus: 1}", "bogus"},
		"second document":  {"model: {name: a}\n---\nmodel: {name: b}", "one YAML document"},
		"picoclaw":         {"tools: {picoclaw: {enabled: true}}", "PicoClaw"},
		"exec":             {"tools: {exec: {enabled: true}}", "exec"},
		"over context":     {"model: {context_window: 1000}", "context_window"},
		"concurrency":      {"agent: {concurrency: 2}", "concurrency"},
		"bad url":          {"model: {base_url: 'ftp://x'}", "base_url"},
		"url credentials":  {"model: {base_url: 'http://u:p@h/v1'}", "base_url"},
		"bad zone":         {"tools: {timezone: Mars/Base}", "timezone"},
		"reasoning":        {"model: {reasoning_control: magic}", "reasoning_control"},
		"missing secret":   {"channels: {telegram: {enabled: true, token: '${T}', allowed_user_ids: [1], allowed_chat_ids: [1]}}", "T is not set"},
		"literal secret":   {"channels: {telegram: {enabled: true, token: abc}}", "${VAR}"},
		"empty allowlists": {"channels: {telegram: {enabled: true, token: '${OK}'}}", "allowed_user_ids"},
		"store key":        {"store: {path: /var/lib/n/s.enc, key: '${MISSING}'}", "MISSING is not set"},
		"store relative":   {"store: {path: s.enc, key: '${OK}'}", "absolute"},
		"store in ws":      {"tools: {workspace: /srv/w}\nstore: {path: /srv/w/s.enc, key: '${OK}'}", "inside tools.workspace"},
	} {
		_, err := Parse([]byte(tc.yaml), env(map[string]string{"OK": "x"}))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
		if err != nil && strings.Contains(err.Error(), "abc") {
			t.Errorf("%s: secret in error", name)
		}
	}
}

func TestSecretsResolveOnlyWhenEnabled(t *testing.T) {
	c, err := Parse([]byte("channels: {telegram: {enabled: true, token: '${T}', allowed_user_ids: [1], allowed_chat_ids: [1]}}"), env(map[string]string{"T": "tok"}))
	if err != nil || c.Channels.Telegram.Token != "tok" {
		t.Fatal(c.Channels.Telegram.Token, err)
	}
	if _, err := Parse([]byte("channels: {telegram: {enabled: false, token: '${T}'}}"), env(nil)); err != nil {
		t.Fatal(err)
	}
}
