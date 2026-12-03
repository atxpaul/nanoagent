package admin

import (
	"context"
	"errors"
	"strings"
	"testing"

	"nanoagent/internal/tools"
)

type mem map[string]string

func (m mem) Get(k string) (string, bool) { v, ok := m[k]; return v, ok }
func (m mem) Set(k, v string) error {
	if k == "fail.key" {
		return errors.New("disk")
	}
	m[k] = v
	return nil
}
func (m mem) Delete(k string) error { delete(m, k); return nil }

var known = []tools.Setting{
	{Key: "svc.url", Help: "url", Validate: func(s string) error {
		if !strings.HasPrefix(s, "https://") {
			return errors.New("needs https")
		}
		return nil
	}},
	{Key: "svc.secret", Secret: true, Help: "secret"},
	{Key: "fail.key"},
}

func TestSetValidatesStoresAndDeletes(t *testing.T) {
	m := mem{}
	s := New(m, append(known, known[0]), nil, nil) // duplicates collapse
	r := s.Handle(context.Background(), "/set svc.secret  S3CR3T value ")
	if !r.Handled || !r.Delete || m["svc.secret"] != "S3CR3T value" || strings.Contains(r.Reply, "S3CR3T") {
		t.Fatalf("%+v %v", r, m)
	}
	for _, bad := range []string{"/set svc.url http://x", "/set nope.key v", "/set svc.url", "/set fail.key v", "/set"} {
		r := s.Handle(context.Background(), bad)
		if !r.Handled || !r.Delete || strings.Contains(r.Reply, "Guardado") {
			t.Errorf("%q: %+v", bad, r)
		}
	}
	if _, ok := m["svc.url"]; ok {
		t.Fatal("invalid value stored")
	}
	if r := s.Handle(context.Background(), "/set svc.url https://h:8006"); m["svc.url"] != "https://h:8006" {
		t.Fatal(r)
	}
}

func TestConfigNeverShowsSecrets(t *testing.T) {
	m := mem{"svc.secret": "S3CR3T", "svc.url": "https://h"}
	out := New(m, known, nil, nil).Handle(context.Background(), "/config").Reply
	if strings.Contains(out, "S3CR3T") || !strings.Contains(out, "https://h") || !strings.Contains(out, "••••••") {
		t.Fatal(out)
	}
}

func TestUnsetAndNoStore(t *testing.T) {
	m := mem{"svc.url": "https://h"}
	s := New(m, known, nil, nil)
	if r := s.Handle(context.Background(), "/unset svc.url"); r.Delete || len(m) != 0 {
		t.Fatalf("%+v", r)
	}
	if r := s.Handle(context.Background(), "/unset other"); !strings.Contains(r.Reply, "desconocida") {
		t.Fatal(r)
	}
	r := New(nil, known, nil, nil).Handle(context.Background(), "/set svc.secret x")
	if !r.Delete || !strings.Contains(r.Reply, "almacén") {
		t.Fatal(r)
	}
	if New(nil, known, nil, nil).Handle(context.Background(), "hola").Handled {
		t.Fatal("plain text handled")
	}
}

func TestCheck(t *testing.T) {
	s := New(mem{}, known, map[string]Check{"svc": func(context.Context) string { return "ok" }}, map[string]Command{"/echo": func(_ context.Context, a string) string { return a }})
	if r := s.Handle(context.Background(), "/check"); r.Reply != "svc:\nok" || r.Delete {
		t.Fatalf("%+v", r)
	}
	if r := s.Handle(context.Background(), "/echo  hi "); r.Reply != "hi" || !r.Handled {
		t.Fatalf("%+v", r)
	}
}

func TestOutcomesForTheLog(t *testing.T) {
	s := New(mem{}, known, nil, nil)
	for text, want := range map[string][2]string{
		"/set svc.secret x":     {"svc.secret", "saved"},
		"/set nope.key SECRET":  {"", "unknown_key"},
		"/set svc.url http://x": {"svc.url", "invalid_value"},
		"/set svc.url":          {"svc.url", "missing_value"},
	} {
		r := s.Handle(context.Background(), text)
		if r.Key != want[0] || r.Outcome != want[1] {
			t.Errorf("%q: %q %q", text, r.Key, r.Outcome)
		}
	}
}

func TestShowConfigRevealsAndIsEphemeral(t *testing.T) {
	m := mem{"svc.secret": "S3CR3T", "svc.url": "https://h"}
	r := New(m, known, nil, nil).Handle(context.Background(), "/showconfig")
	if !r.Ephemeral || r.Delete || !strings.Contains(r.Reply, "S3CR3T") || r.Outcome != "shown" {
		t.Fatalf("%+v", r)
	}
	if r := New(m, known, nil, nil).Handle(context.Background(), "/config"); r.Ephemeral || strings.Contains(r.Reply, "S3CR3T") {
		t.Fatalf("%+v", r)
	}
}

func TestSetAcceptsMultiLineValues(t *testing.T) {
	m := mem{}
	r := New(m, known, nil, nil).Handle(context.Background(), "/set svc.secret\nline one\nline two")
	if r.Outcome != "saved" || m["svc.secret"] != "line one\nline two" {
		t.Fatalf("%+v %q", r, m["svc.secret"])
	}
}

func TestSetCleansPastedValuesAndExplainsRejections(t *testing.T) {
	m := mem{}
	s := New(m, known, nil, nil)
	// A non-breaking space between key and value, a zero-width space and quotes.
	r := s.Handle(context.Background(), "/set svc.secret \"ab​c\"")
	if r.Outcome != "saved" || m["svc.secret"] != "abc" {
		t.Fatalf("%+v %q", r, m["svc.secret"])
	}
	r = s.Handle(context.Background(), "/set svc.url http://x y")
	if !strings.Contains(r.Reply, `"http://x y"`) {
		t.Fatal(r.Reply)
	}
	sec := New(m, []tools.Setting{{Key: "k", Secret: true, Validate: func(string) error { return errors.New("bad") }}}, nil, nil)
	r = sec.Handle(context.Background(), "/set k TOPSECRET+x")
	if strings.Contains(r.Reply, "TOPSECRET") || !strings.Contains(r.Reply, "U+002B") || !strings.Contains(r.Reply, "11 car") {
		t.Fatal(r.Reply)
	}
}

func TestSetAcceptsAnEqualsSign(t *testing.T) {
	for _, text := range []string{"/set svc.url = https://h", "/set svc.url=https://h", "/set svc.url =https://h", "/set svc.url \"https://h\""} {
		m := mem{}
		if r := New(m, known, nil, nil).Handle(context.Background(), text); r.Outcome != "saved" || m["svc.url"] != "https://h" {
			t.Errorf("%q: %+v %q", text, r, m["svc.url"])
		}
	}
}
