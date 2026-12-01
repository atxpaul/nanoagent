package bench

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func mvp(t *testing.T) *Suite {
	t.Helper()
	s, err := Load("../../benchmarks/suites/mvp.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestMVPSuiteCoverage(t *testing.T) {
	s := mvp(t)
	if len(s.Cases) < 40 {
		t.Fatalf("%d cases, want >= 40", len(s.Cases))
	}
	seen := map[string]int{}
	for _, c := range s.Cases {
		seen[c.Category+"/"+c.Lang]++
		if Runnable(c) && c.Category == "llm_tool" && c.ToolResults[c.Expect.Tool] == "" {
			t.Errorf("%s: no fixed result for %q", c.ID, c.Expect.Tool)
		}
	}
	for _, c := range categories {
		for _, l := range languages {
			if seen[c+"/"+l] == 0 {
				t.Errorf("no %s case in %s", c, l)
			}
		}
	}
}

func TestLoadRejectsUnknownFields(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s.yaml")
	if err := os.WriteFile(p, []byte("version: 1\nbogus: 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(p); err == nil {
		t.Fatal("unknown field accepted")
	}
}

func TestValidateRejects(t *testing.T) {
	s := &Suite{Cases: []Case{
		{ID: "a", Lang: "fr", Category: "x", Prompt: "p", Tools: []string{"nope"}, Expect: Expect{Route: "r"}},
		{ID: "a", Lang: "es", Category: "chat", Prompt: "p", Expect: Expect{Route: "llm"}},
	}}
	err := s.Validate()
	if err == nil {
		t.Fatal("invalid suite accepted")
	}
	for _, want := range []string{"lang", "category", "undeclared tool", "route", "duplicate id"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
}

func TestSummarize(t *testing.T) {
	var d []time.Duration
	for i := 1; i <= 20; i++ {
		d = append(d, time.Duration(i)*time.Millisecond)
	}
	s := Summarize(d)
	if s.N != 20 || s.P50MS != 10 || s.P95MS == nil || *s.P95MS != 19 {
		t.Fatalf("%+v", s)
	}
	if s := Summarize(d[:19]); s.P95MS != nil {
		t.Fatal("p95 reported for a small sample")
	}
	if s := Summarize(nil); s.N != 0 {
		t.Fatal("empty sample")
	}
}

func TestArgsMatch(t *testing.T) {
	want := map[string]any{"vmid": 102}
	for raw, ok := range map[string]bool{
		`{"vmid":102}`: true, `{"vmid":102,"x":1}`: true,
		`{"vmid":"102"}`: false, `{}`: false, `nope`: false,
	} {
		if argsMatch(raw, want) != ok {
			t.Errorf("%s: want %v", raw, ok)
		}
	}
}

// fake serves scripted responses and records request bodies.
func fake(t *testing.T, replies ...string) (*Client, *[]map[string]any) {
	t.Helper()
	var got []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		got = append(got, b)
		if len(got) > len(replies) {
			http.Error(w, "out of script", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(replies[len(got)-1]))
	}))
	t.Cleanup(srv.Close)
	return &Client{BaseURL: srv.URL + "/v1"}, &got
}

const (
	callReply = `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"conf/app.ini\"}"}}]}}],"usage":{"prompt_tokens":200,"completion_tokens":20},"timings":{"cache_n":5,"prompt_ms":10,"predicted_ms":4}}`
	textReply = `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"Port 7341."}}],"usage":{"prompt_tokens":240,"completion_tokens":8},"timings":{"cache_n":7,"prompt_ms":3,"predicted_ms":2}}`
)

func caseByID(t *testing.T, s *Suite, id string) Case {
	t.Helper()
	for _, c := range s.Cases {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("no case %s", id)
	return Case{}
}

var opts = Options{Model: "m", Regime: RegimeNoCache, CaseTimeout: 5 * time.Second}

func TestRunDirectToolRoundTrip(t *testing.T) {
	s := mvp(t)
	cl, got := fake(t, callReply, textReply)
	r := RunDirect(context.Background(), cl, s, caseByID(t, s, "tool-en-port"), 0, opts)
	if !r.OK || r.LLMCalls != 2 || r.OutputTokens != 28 || r.CachedTokens == nil || *r.CachedTokens != 12 {
		t.Fatalf("%+v", r)
	}
	if (*got)[0]["cache_prompt"] != false {
		t.Error("no_cache regime not requested")
	}
	msgs := (*got)[1]["messages"].([]any)
	last := msgs[len(msgs)-1].(map[string]any)
	if last["role"] != "tool" || last["tool_call_id"] != "c1" || !strings.Contains(last["content"].(string), "7341") {
		t.Errorf("tool result message: %v", last)
	}
}

func TestRunDirectScoresFailures(t *testing.T) {
	s := mvp(t)
	c := caseByID(t, s, "tool-en-port")
	for name, tc := range map[string]struct {
		replies []string
		reason  string
	}{
		"answered without tool": {[]string{textReply}, "called"},
		"wrong args":            {[]string{strings.Replace(callReply, "conf/app.ini", "other.ini", 1)}, "wrong arguments"},
		"leaked reasoning":      {[]string{callReply, strings.Replace(textReply, "Port", "<think>x</think> Port", 1)}, "reasoning"},
		"truncated":             {[]string{callReply, strings.Replace(textReply, `"stop"`, `"length"`, 1)}, "truncated"},
		"loops on tool":         {[]string{callReply, callReply}, "second tool call"},
	} {
		cl, _ := fake(t, tc.replies...)
		r := RunDirect(context.Background(), cl, s, c, 0, opts)
		if r.OK || !strings.Contains(r.Reason, tc.reason) {
			t.Errorf("%s: %+v", name, r)
		}
	}
}

func TestRunDirectReportsBackendErrors(t *testing.T) {
	s := mvp(t)
	cl, _ := fake(t)
	r := RunDirect(context.Background(), cl, s, caseByID(t, s, "chat-en-hey"), 0, opts)
	if r.OK || r.Error == "" {
		t.Fatalf("%+v", r)
	}
	g := Aggregate([]Run{r})
	if g[0].Errors != 1 || g[0].Latency.N != 0 || g[0].AllLatency.N != 1 {
		t.Fatalf("failure dropped from stats: %+v", g)
	}
}

func TestClientRoot(t *testing.T) {
	for in, want := range map[string]string{"http://h:1/v1": "http://h:1", "http://h:1/v1/": "http://h:1", "http://h:1": "http://h:1"} {
		if got := (&Client{BaseURL: in}).Root(); got != want {
			t.Errorf("%s -> %s", in, got)
		}
	}
}
