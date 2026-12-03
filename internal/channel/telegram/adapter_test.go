package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"nanoagent/internal/policy"
	"nanoagent/internal/router"
)

const token = "12345:SECRET-TOKEN"

// fakeAPI serves queued getUpdates replies and records sent messages.
type fakeAPI struct {
	mu      sync.Mutex
	polls   []string // raw JSON replies; afterwards polls block until cancelled
	offsets []int64
	sent    []string
	deleted []int64
	markups []string
	edits   int
	srv     *httptest.Server
}

func newAPI(t *testing.T, polls ...string) *fakeAPI {
	f := &fakeAPI{polls: polls}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			Offset  int64  `json:"offset"`
			Text    string `json:"text"`
			Message int64  `json:"message_id"`
			Markup  any    `json:"reply_markup"`
			Timeout *int   `json:"timeout"`
		}
		_ = json.NewDecoder(r.Body).Decode(&b)
		switch {
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			f.mu.Lock()
			f.offsets = append(f.offsets, b.Offset)
			var reply string
			if len(f.polls) > 0 {
				reply, f.polls = f.polls[0], f.polls[1:]
			}
			f.mu.Unlock()
			if reply == "" && b.Timeout != nil && *b.Timeout == 0 {
				reply = `{"ok":true,"result":[]}` // like Telegram: no waiting
			}
			if reply == "" {
				<-r.Context().Done()
				return
			}
			_, _ = w.Write([]byte(reply))
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			f.mu.Lock()
			f.sent = append(f.sent, b.Text)
			id := len(f.sent)
			if b.Markup != nil {
				m, _ := json.Marshal(b.Markup)
				f.markups = append(f.markups, string(m))
			}
			f.mu.Unlock()
			_, _ = fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d}}`, id)
		case strings.HasSuffix(r.URL.Path, "/editMessageReplyMarkup"):
			f.mu.Lock()
			f.edits++
			f.mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		case strings.HasSuffix(r.URL.Path, "/deleteMessage"):
			f.mu.Lock()
			f.deleted = append(f.deleted, b.Message)
			f.mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		}
	}))
	t.Cleanup(func() { f.srv.CloseClientConnections(); f.srv.Close() })
	return f
}

func (f *fakeAPI) messages() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.sent...)
}

func msg(id, user, chat int64, kind, text string) string {
	return fmt.Sprintf(`{"update_id":%d,"message":{"from":{"id":%d},"chat":{"id":%d,"type":%q},"text":%q}}`, id, user, chat, kind, text)
}

func poll(updates ...string) string {
	return `{"ok":true,"result":[` + strings.Join(updates, ",") + `]}`
}

func echo(_ context.Context, _ policy.Identity, text string) Response {
	return Response{Text: "re: " + text}
}

// start runs an adapter until the test ends.
func start(t *testing.T, f *fakeAPI, h Handler, queue int) (*bytes.Buffer, func()) {
	t.Helper()
	var logs bytes.Buffer
	a := New(Config{
		API: f.srv.URL, Token: token, Allow: policy.NewTelegram([]int64{7}, []int64{7}), QueueCapacity: queue,
		Handle: h, Reset: func(policy.Identity) {}, MinBackoff: time.Millisecond,
		Log: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = a.Run(ctx); close(done) }()
	stop := sync.OnceFunc(func() { cancel(); <-done })
	t.Cleanup(stop)
	return &logs, stop
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatal("timed out waiting for ", what)
}

func TestOnlyAllowlistedPrivateChatsAreAnswered(t *testing.T) {
	f := newAPI(t, poll(
		msg(1, 99, 99, "private", "intruso"),   // unknown user
		msg(2, 7, 99, "private", "otro chat"),  // known user, unknown chat
		msg(3, 99, 7, "private", "suplantado"), // unknown user, known chat
		msg(4, 7, 7, "group", "grupo"),         // not private
		`{"update_id":5}`,                      // unsupported update
		`{"update_id":6,"message":{"chat":{"id":7,"type":"private"},"text":"sin remitente"}}`,
		`{"update_id":7,"message":{"from":{"id":7,"is_bot":true},"chat":{"id":7,"type":"private"},"text":"bot"}}`,
		msg(8, 7, 7, "private", "hola"),
	))
	logs, stop := start(t, f, echo, 4)
	eventually(t, "reply", func() bool { return len(f.messages()) > 0 })
	stop()
	if got := f.messages(); len(got) != 1 || got[0] != "re: hola" {
		t.Fatalf("%q", got)
	}
	if strings.Contains(logs.String(), "99") || strings.Contains(logs.String(), "intruso") {
		t.Fatal("identifiers or content logged")
	}
}

func TestDuplicateUpdatesRunOnceAndOffsetAdvances(t *testing.T) {
	u := msg(10, 7, 7, "private", "uno")
	f := newAPI(t, poll(u, u), poll(u, msg(11, 7, 7, "private", "dos")))
	_, stop := start(t, f, echo, 4)
	eventually(t, "two replies", func() bool { return len(f.messages()) == 2 })
	time.Sleep(30 * time.Millisecond)
	stop()
	if got := f.messages(); len(got) != 2 {
		t.Fatalf("%q", got)
	}
	if f.offsets[1] != 11 || f.offsets[2] != 12 {
		t.Fatalf("%v", f.offsets)
	}
}

func TestCancelStopsTheRunningTurn(t *testing.T) {
	started := make(chan struct{})
	h := func(ctx context.Context, _ policy.Identity, _ string) Response {
		close(started)
		<-ctx.Done()
		return Response{Text: "cancelado"}
	}
	f := newAPI(t, poll(msg(1, 7, 7, "private", "largo")))
	_, _ = start(t, f, h, 4)
	<-started
	f.mu.Lock()
	f.polls = append(f.polls, poll(msg(2, 7, 7, "private", "/cancel")))
	f.mu.Unlock()
	f.srv.CloseClientConnections() // release the blocked poll
	eventually(t, "cancellation", func() bool { m := f.messages(); return len(m) == 1 && m[0] == "cancelado" })
}

func TestFullQueueIsReported(t *testing.T) {
	release := make(chan struct{})
	h := func(context.Context, policy.Identity, string) Response { <-release; return Response{Text: "ok"} }
	var ups []string
	for i := int64(1); i <= 6; i++ {
		ups = append(ups, msg(i, 7, 7, "private", "x"))
	}
	f := newAPI(t, poll(ups...))
	_, _ = start(t, f, h, 1)
	eventually(t, "busy notice", func() bool {
		return strings.Contains(strings.Join(f.messages(), "|"), "Busy")
	})
	close(release)
	eventually(t, "queued work", func() bool { return strings.Contains(strings.Join(f.messages(), "|"), "ok") })
}

func TestCommandsNeverReachTheAgentAndSecretsAreDeleted(t *testing.T) {
	f := newAPI(t, poll(
		`{"update_id":1,"message":{"message_id":55,"from":{"id":7},"chat":{"id":7,"type":"private"},"text":"/set x.secret TOP"}}`,
		msg(2, 7, 7, "private", "/whatever"),
		`{"update_id":3,"message":{"message_id":66,"from":{"id":7},"chat":{"id":7,"type":"private"},"text":"/showconfig"}}`,
	))
	var logs bytes.Buffer
	var seen []string
	a := New(Config{
		API: f.srv.URL, Token: token, Allow: policy.NewTelegram([]int64{7}, []int64{7}), QueueCapacity: 2,
		Handle: func(_ context.Context, _ policy.Identity, s string) Response {
			seen = append(seen, s)
			return Response{Text: "agent"}
		},
		Command: func(_ context.Context, s string) CommandResult {
			switch {
			case strings.HasPrefix(s, "/set "):
				return CommandResult{Reply: "Guardado", Delete: true}
			case s == "/showconfig":
				return CommandResult{Reply: "secret = TOP", Ephemeral: true}
			}
			return CommandResult{}
		},
		Log:          slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		EphemeralTTL: 300 * time.Millisecond,
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = a.Run(ctx); close(done) }()
	eventually(t, "three replies", func() bool { return len(f.messages()) == 3 })
	got := f.messages()
	if len(seen) != 0 || got[0] != "Guardado" || !strings.Contains(got[1], "Unknown command") || !strings.Contains(got[2], "Se borrará") {
		t.Fatalf("agent saw %q, replies %q", seen, got)
	}
	deleted := func() []int64 { f.mu.Lock(); defer f.mu.Unlock(); return slices.Clone(f.deleted) }
	// The /set message goes at once; /showconfig and its answer (ID 3) after the delay.
	if d := deleted(); !slices.Contains(d, 55) || slices.Contains(d, 66) || slices.Contains(d, 3) {
		t.Fatalf("deleted too early or not at all: %v", d)
	}
	eventually(t, "deletion", func() bool { d := deleted(); return slices.Contains(d, 66) && slices.Contains(d, 3) })
	cancel()
	f.srv.CloseClientConnections()
	<-done
	if d := deleted(); slices.Contains(d, 1) || slices.Contains(d, 2) || strings.Contains(logs.String(), "TOP") {
		t.Fatal("ordinary reply deleted, or secret logged")
	}
}

func TestEphemeralMessagesGoAtShutdown(t *testing.T) {
	f := newAPI(t, poll(`{"update_id":1,"message":{"message_id":9,"from":{"id":7},"chat":{"id":7,"type":"private"},"text":"/showconfig"}}`))
	a := New(Config{
		API: f.srv.URL, Token: token, Allow: policy.NewTelegram([]int64{7}, []int64{7}), QueueCapacity: 1, Handle: echo,
		Command:      func(context.Context, string) CommandResult { return CommandResult{Reply: "ok", Ephemeral: true} },
		Log:          slog.New(slog.DiscardHandler),
		EphemeralTTL: time.Hour,
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = a.Run(ctx); close(done) }()
	eventually(t, "reply", func() bool { return len(f.messages()) == 1 })
	cancel()
	f.srv.CloseClientConnections()
	<-done // Run returns only after pending deletions went out
	f.mu.Lock()
	defer f.mu.Unlock()
	if !slices.Contains(f.deleted, 9) {
		t.Fatal("settings message left behind at shutdown")
	}
}

func TestRejectedTokenStops(t *testing.T) {
	f := newAPI(t, `{"ok":false,"error_code":401}`)
	a := New(Config{API: f.srv.URL, Token: token, Allow: policy.NewTelegram(nil, nil), QueueCapacity: 1,
		Handle: echo, Log: slog.New(slog.DiscardHandler)})
	if err := a.Run(context.Background()); !errors.Is(err, ErrToken) {
		t.Fatal(err)
	}
}

func TestPollErrorsRecover(t *testing.T) {
	f := newAPI(t, `{"ok":false,"error_code":409}`, `not json`, `{"ok":false,"error_code":500}`, poll(msg(1, 7, 7, "private", "hola")))
	logs, stop := start(t, f, echo, 4)
	eventually(t, "reply after errors", func() bool { return len(f.messages()) == 1 })
	stop()
	if !strings.Contains(logs.String(), errConflict.Error()) {
		t.Error("conflict not explained")
	}
}

func TestTokenNeverAppearsInErrors(t *testing.T) {
	for _, api := range []string{"http://127.0.0.1:1", "http://bad host", "ht\x7ftp://x"} {
		c := &client{api, token, &http.Client{}}
		_, err := c.updates(context.Background(), 0)
		if err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%q: %v", api, err)
		}
	}
	f := newAPI(t, `{"ok":false,"error_code":400,"description":"`+token+`"}`)
	c := &client{f.srv.URL, token, &http.Client{}}
	if _, err := c.updates(context.Background(), 0); err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Error(err)
	}
}

func TestSplit(t *testing.T) {
	long := strings.Repeat("línea con acentos 😀\n", 600)
	parts := split(long, maxUnits)
	if len(parts) < 2 {
		t.Fatal("not split")
	}
	for _, p := range parts {
		if n := len(utf16.Encode([]rune(p))); n > maxUnits {
			t.Errorf("part of %d units", n)
		}
	}
	if strings.Join(parts, "\n") != strings.TrimSpace(long) {
		t.Error("content changed")
	}
	if got := split(strings.Repeat("😀", 10), 5); len(got) != 5 {
		t.Errorf("%d parts", len(got))
	}
	if split("  \n ", 10) != nil {
		t.Error("blank text produced a message")
	}
}

func TestApprovalButtons(t *testing.T) {
	f := newAPI(t, poll(msg(1, 7, 7, "private", "reinicia nginx")))
	var mu sync.Mutex
	var decisions []string
	a := New(Config{
		API: f.srv.URL, Token: token, Allow: policy.NewTelegram([]int64{7}, []int64{7}), QueueCapacity: 2,
		Handle: func(context.Context, policy.Identity, string) Response {
			return Response{Text: "¿Ejecuto?", Approval: "abc123"}
		},
		Approve: func(_ context.Context, id policy.Identity, approval string, ok bool) Response {
			mu.Lock()
			decisions = append(decisions, fmt.Sprintf("%s %s %v", id.User, approval, ok))
			mu.Unlock()
			return Response{Text: "hecho"}
		},
		Log: slog.New(slog.DiscardHandler),
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = a.Run(ctx); close(done) }()
	eventually(t, "question", func() bool { return len(f.messages()) == 1 })
	f.mu.Lock()
	markup := f.markups
	f.polls = append(f.polls, poll(
		`{"update_id":2,"callback_query":{"id":"q1","from":{"id":99},"message":{"message_id":5,"chat":{"id":7,"type":"private"}},"data":"ok:abc123"}}`,
		`{"update_id":3,"callback_query":{"id":"q2","from":{"id":7},"message":{"message_id":5,"chat":{"id":7,"type":"private"}},"data":"ok:abc123"}}`,
	))
	f.mu.Unlock()
	f.srv.CloseClientConnections()
	eventually(t, "result", func() bool { return len(f.messages()) == 2 })
	cancel()
	f.srv.CloseClientConnections()
	<-done
	if len(markup) != 1 || !strings.Contains(markup[0], "ok:abc123") || !strings.Contains(markup[0], "no:abc123") {
		t.Fatalf("buttons: %q", markup)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(decisions) != 1 || decisions[0] != "7 abc123 true" || f.messages()[1] != "hecho" {
		t.Fatalf("stranger's press counted or result missing: %q", decisions)
	}
	if f.edits == 0 {
		t.Fatal("buttons not removed after the press")
	}
}

func TestRestartConfirmsTheUpdateThenStops(t *testing.T) {
	f := newAPI(t, poll(msg(5, 7, 7, "private", "/restart")), poll())
	a := New(Config{
		API: f.srv.URL, Token: token, Allow: policy.NewTelegram([]int64{7}, []int64{7}), QueueCapacity: 1, Handle: echo,
		Log: slog.New(slog.DiscardHandler),
	})
	done := make(chan error, 1)
	go func() { done <- a.Run(context.Background()) }()
	select {
	case err := <-done:
		if !errors.Is(err, ErrRestart) {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("did not stop")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	// The last poll confirms update 5, so it is not delivered again on start.
	if f.offsets[len(f.offsets)-1] != 6 || len(f.sent) != 1 || !strings.Contains(f.sent[0], "Reiniciando") {
		t.Fatalf("offsets %v sent %q", f.offsets, f.sent)
	}
}

func TestCommandButtonsCanRestart(t *testing.T) {
	f := newAPI(t,
		poll(msg(1, 7, 7, "private", "/update")),
		poll(`{"update_id":2,"callback_query":{"id":"q","from":{"id":7},"message":{"message_id":1,"chat":{"id":7,"type":"private"}},"data":"ok:upd:v2"}}`),
	)
	var ready int
	a := New(Config{
		API: f.srv.URL, Token: token, Allow: policy.NewTelegram([]int64{7}, []int64{7}), QueueCapacity: 1, Handle: echo,
		Command: func(context.Context, string) CommandResult { return CommandResult{Reply: "¿v2?", Approval: "upd:v2"} },
		Approve: func(_ context.Context, _ policy.Identity, approval string, ok bool) Response {
			return Response{Text: "instalada " + approval, Restart: ok}
		},
		Ready: func() { ready++ },
		Log:   slog.New(slog.DiscardHandler),
	})
	done := make(chan error, 1)
	go func() { done <- a.Run(context.Background()) }()
	select {
	case err := <-done:
		if !errors.Is(err, ErrRestart) {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("did not restart")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.markups) != 1 || !strings.Contains(f.markups[0], "ok:upd:v2") || f.sent[1] != "instalada upd:v2" || ready != 1 {
		t.Fatalf("markups %v sent %q ready %d", f.markups, f.sent, ready)
	}
	if f.offsets[len(f.offsets)-1] != 3 {
		t.Fatalf("button press not confirmed: %v", f.offsets)
	}
}

func TestWithQuote(t *testing.T) {
	if got := withQuote("hola", "  "); got != "hola" {
		t.Fatal(got)
	}
	got := withQuote("ha dado este error", "Proxmox refused: 501")
	if router.Own(got) != "ha dado este error" || !strings.Contains(got, "501") {
		t.Fatal(got)
	}
	long := withQuote("x", strings.Repeat("é", 2*maxQuote))
	if n := len([]rune(long)); n > maxQuote+40 {
		t.Fatalf("quote not bounded: %d runes", n)
	}
}
