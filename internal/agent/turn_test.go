package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	ctxbudget "nanoagent/internal/context"
	"nanoagent/internal/llm"
	"nanoagent/internal/policy"
	"nanoagent/internal/router"
	"nanoagent/internal/session"
	"nanoagent/internal/tools"
	"nanoagent/internal/tools/native"
)

type fakeModel struct {
	replies []llm.Completion
	err     error
	block   bool
	got     []llm.CompletionRequest
}

func (f *fakeModel) Complete(ctx context.Context, r llm.CompletionRequest) (llm.Completion, error) {
	f.got = append(f.got, r)
	if f.block {
		<-ctx.Done()
		return llm.Completion{}, ctx.Err()
	}
	if f.err != nil {
		return llm.Completion{}, f.err
	}
	return f.replies[min(len(f.got), len(f.replies))-1], nil
}

var (
	me    = policy.Identity{Channel: "cli", User: "u", Chat: "c"}
	other = policy.Identity{Channel: "cli", User: "v", Chat: "c"}
)

func text(s string) llm.Completion {
	return llm.Completion{Content: s, Usage: &llm.Usage{Prompt: 10, Completion: 5}}
}

func call(args ...string) llm.Completion {
	c := llm.Completion{Usage: &llm.Usage{Prompt: 10, Completion: 5}}
	for _, a := range args {
		name, rest, _ := strings.Cut(a, " ")
		c.ToolCalls = append(c.ToolCalls, llm.ToolCall{ID: "id", Name: name, Arguments: rest})
	}
	return c
}

func newAgent(t *testing.T, m llm.Model) (*Agent, *bytes.Buffer) {
	t.Helper()
	reg := tools.NewRegistry()
	fixed := time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)
	if err := reg.Register(native.Clock{Local: time.UTC, Now: func() time.Time { return fixed }}); err != nil {
		t.Fatal(err)
	}
	pol := policy.New([]string{"cli"}, []string{"get_time"})
	var logs bytes.Buffer
	return (&Agent{
		Model: m, Registry: reg, Policy: pol, Executor: tools.NewExecutor(reg, pol, time.Second, 4096),
		Sessions: session.NewStore(time.Hour, time.Now),
		Log:      slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Limits: Limits{LLMCalls: 3, ToolCalls: 2, ExposedTools: 3, Generated: 384, Output: 128, Answer: 256,
			Input: 2048, History: 500, Turn: 2 * time.Second},
	}).Init(), &logs
}

const askTokyo = "What time is it in Tokyo?"

func TestDirectRouteUsesNoModel(t *testing.T) {
	m := &fakeModel{}
	a, _ := newAgent(t, m)
	r, err := a.Handle(context.Background(), me, "¿Qué hora es?")
	if err != nil || len(m.got) != 0 || r.ToolCalls != 1 || !strings.Contains(r.Text, "12:00") {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestPlainChatIsOneCallWithoutTools(t *testing.T) {
	m := &fakeModel{replies: []llm.Completion{text("Hola.")}}
	a, _ := newAgent(t, m)
	r, err := a.Handle(context.Background(), me, "Hola")
	if err != nil || r.LLMCalls != 1 || len(m.got[0].Tools) != 0 || m.got[0].MaxTokens != 128 {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestToolRoundTripKeepsIDs(t *testing.T) {
	m := &fakeModel{replies: []llm.Completion{call(`get_time {"timezone":"Asia/Tokyo"}`), text("21:00")}}
	a, _ := newAgent(t, m)
	r, err := a.Handle(context.Background(), me, askTokyo)
	if err != nil || r.Text != "21:00" || r.LLMCalls != 2 || r.ToolCalls != 1 {
		t.Fatalf("%+v %v", r, err)
	}
	msgs := m.got[1].Messages
	res, asst := msgs[len(msgs)-1], msgs[len(msgs)-2]
	if res.Role != llm.ToolRole || res.ToolCallID != "id" || asst.ToolCalls[0].ID != "id" || !strings.Contains(res.Content, "21:00") {
		t.Fatalf("%+v", msgs)
	}
	if m.got[1].MaxTokens != 256 {
		t.Errorf("answer limit %d", m.got[1].MaxTokens)
	}
}

func TestLimitsStopALoopingModel(t *testing.T) {
	m := &fakeModel{replies: []llm.Completion{
		call(`get_time {"timezone":"Asia/Tokyo"}`), call(`get_time {"timezone":"Europe/Madrid"}`), call(`get_time {}`),
	}}
	a, _ := newAgent(t, m)
	r, err := a.Handle(context.Background(), me, askTokyo)
	if !errors.Is(err, errLimit) || r.LLMCalls != 3 || r.ToolCalls != 2 {
		t.Fatalf("%+v %v", r, err)
	}
	if len(m.got[2].Tools) != 0 {
		t.Error("tools still offered after the tool budget was spent")
	}
	if r.Text != say("en", noticeLimit) {
		t.Errorf("%q", r.Text)
	}
}

func TestManyCallsInOneReplyRespectTheLimit(t *testing.T) {
	m := &fakeModel{replies: []llm.Completion{
		call(`get_time {"timezone":"Asia/Tokyo"}`, `get_time {"timezone":"Asia/Seoul"}`, `get_time {}`), text("ok"),
	}}
	a, _ := newAgent(t, m)
	r, err := a.Handle(context.Background(), me, askTokyo)
	if err != nil || r.ToolCalls != 2 {
		t.Fatalf("%+v %v", r, err)
	}
	if n := len(m.got[1].Messages); n != 6 { // system, user, assistant, three results
		t.Errorf("%d messages", n)
	}
}

func TestDuplicateCallRunsOnce(t *testing.T) {
	m := &fakeModel{replies: []llm.Completion{
		call(`get_time {"timezone":"Asia/Tokyo"}`), call(`get_time { "timezone" : "Asia/Tokyo" }`), text("ok"),
	}}
	a, _ := newAgent(t, m)
	r, err := a.Handle(context.Background(), me, askTokyo)
	if err != nil || r.ToolCalls != 1 {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestUnknownToolStopsTheTurn(t *testing.T) {
	m := &fakeModel{replies: []llm.Completion{call(`exec {"cmd":"reboot"}`)}}
	a, _ := newAgent(t, m)
	r, err := a.Handle(context.Background(), me, askTokyo)
	if !errors.Is(err, tools.ErrUnknown) || r.ToolCalls != 0 || r.LLMCalls != 1 {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestCallWithoutOfferedToolsIsRefused(t *testing.T) {
	m := &fakeModel{replies: []llm.Completion{call(`get_time {}`)}}
	a, _ := newAgent(t, m)
	r, err := a.Handle(context.Background(), me, "Hola")
	if err == nil || r.ToolCalls != 0 {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestDeniedCallerGetsNoTools(t *testing.T) {
	m := &fakeModel{replies: []llm.Completion{text("x")}}
	a, _ := newAgent(t, m)
	stranger := policy.Identity{Channel: "web", User: "u"}
	for _, q := range []string{askTokyo, "¿Qué hora es?"} {
		r, _ := a.Handle(context.Background(), stranger, q)
		if r.ToolCalls != 0 {
			t.Fatalf("%q ran a tool", q)
		}
	}
	for _, g := range m.got {
		if len(g.Tools) != 0 {
			t.Fatal("tools exposed to a denied caller")
		}
	}
}

func TestOneMalformedCallIsCorrectedThenStops(t *testing.T) {
	m := &fakeModel{replies: []llm.Completion{call(`get_time {broken`), call(`get_time {"timezone":"Asia/Tokyo"}`), text("21:00")}}
	a, _ := newAgent(t, m)
	if r, err := a.Handle(context.Background(), me, askTokyo); err != nil || r.ToolCalls != 1 {
		t.Fatalf("%+v %v", r, err)
	}
	for _, msg := range m.got[1].Messages {
		for _, c := range msg.ToolCalls {
			if !json.Valid([]byte(c.Arguments)) {
				t.Error("malformed JSON replayed")
			}
		}
	}
	m = &fakeModel{replies: []llm.Completion{call(`get_time {broken`), call(`get_time {"bogus":1}`)}}
	a, _ = newAgent(t, m)
	if _, err := a.Handle(context.Background(), me, askTokyo); !errors.Is(err, errOutput) {
		t.Fatal(err)
	}
}

func TestProseIsNeverACall(t *testing.T) {
	m := &fakeModel{replies: []llm.Completion{text(`<tool_call>{"name":"get_time"}</tool_call>`)}}
	a, _ := newAgent(t, m)
	r, err := a.Handle(context.Background(), me, askTokyo)
	if !errors.Is(err, errOutput) || r.ToolCalls != 0 {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestTruncationIsVisible(t *testing.T) {
	c := text("parte")
	c.Truncated = true
	a, _ := newAgent(t, &fakeModel{replies: []llm.Completion{c}})
	r, err := a.Handle(context.Background(), me, "Hola")
	if err != nil || !strings.Contains(r.Text, say("es", noticeTruncated)) {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestGeneratedBudgetChargesUnknownUsageInFull(t *testing.T) {
	c := call(`get_time {"timezone":"Asia/Tokyo"}`)
	c.Usage = nil
	m := &fakeModel{replies: []llm.Completion{c, text("ok")}}
	a, _ := newAgent(t, m)
	a.Limits.Generated = 200
	if _, err := a.Handle(context.Background(), me, askTokyo); err != nil {
		t.Fatal(err)
	}
	if m.got[1].MaxTokens != 72 {
		t.Fatalf("%d", m.got[1].MaxTokens)
	}
}

func TestBackendFailureThenRecovery(t *testing.T) {
	m := &fakeModel{err: llm.ErrUnavailable}
	a, _ := newAgent(t, m)
	r, err := a.Handle(context.Background(), me, "Hola")
	if !errors.Is(err, llm.ErrUnavailable) || r.Text != say("es", noticeUnavailable) {
		t.Fatalf("%+v %v", r, err)
	}
	m.err, m.replies = nil, []llm.Completion{text("Hola.")}
	if r, err = a.Handle(context.Background(), me, "Hola"); err != nil || r.Text != "Hola." {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestTimeoutAndCancellation(t *testing.T) {
	a, _ := newAgent(t, &fakeModel{block: true})
	a.Limits.Turn = 30 * time.Millisecond
	if r, err := a.Handle(context.Background(), me, "Hola"); !errors.Is(err, context.DeadlineExceeded) || r.Text != say("es", noticeTimeout) {
		t.Fatalf("%+v %v", r, err)
	}
	a.Limits.Turn = time.Minute
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	if r, err := a.Handle(ctx, me, "Hola"); !errors.Is(err, context.Canceled) || r.Text != say("es", noticeCancelled) {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestSessionsAreIsolated(t *testing.T) {
	m := &fakeModel{replies: []llm.Completion{text("ok")}}
	a, logs := newAgent(t, m)
	_, _ = a.Handle(context.Background(), me, "mi clave es ZANAHORIA")
	_, _ = a.Handle(context.Background(), other, "Hola")
	_, _ = a.Handle(context.Background(), me, "Hola")
	has := func(r llm.CompletionRequest) bool {
		for _, msg := range r.Messages {
			if strings.Contains(msg.Content, "ZANAHORIA") {
				return true
			}
		}
		return false
	}
	if has(m.got[1]) || !has(m.got[2]) {
		t.Fatal("history leaked or was lost")
	}
	if strings.Contains(logs.String(), "ZANAHORIA") || strings.Contains(logs.String(), `"u"`) {
		t.Fatal("content or identity in logs")
	}
}

func TestOversizedRequestNeverReachesTheModel(t *testing.T) {
	m := &fakeModel{}
	a, _ := newAgent(t, m)
	r, err := a.Handle(context.Background(), me, strings.Repeat("palabra ", 2000))
	if !errors.Is(err, ctxbudget.ErrTooLarge) || len(m.got) != 0 || r.Text != say("es", noticeTooLarge) {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestFailedLookupIsNotRemembered(t *testing.T) {
	m := &fakeModel{replies: []llm.Completion{call(`get_time {"timezone":"Mars/Base"}`), text("no pude"), text("ok")}}
	a, logs := newAgent(t, m)
	if _, err := a.Handle(context.Background(), me, askTokyo); err != nil {
		t.Fatal(err)
	}
	if len(a.Sessions.History(me)) != 0 {
		t.Fatal("failed lookup kept in history")
	}
	if !strings.Contains(logs.String(), `"tool":"get_time"`) {
		t.Fatal("failing tool not logged")
	}
}

// presentTool returns data that has a presenter, like a Proxmox listing.
type presentTool struct{}

func (presentTool) Spec() tools.ToolSpec {
	return tools.ToolSpec{Name: "proxmox_list_nodes", Schema: json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{}}`), ReadOnly: true}
}
func (presentTool) Execute(context.Context, json.RawMessage) (tools.ToolResult, error) {
	return tools.ToolResult{Data: json.RawMessage(`[{"node":"pve","status":"online","mem_pct":91}]`), Text: "pve online mem=91%"}, nil
}

func hybridAgent(t *testing.T, m llm.Model) (*Agent, *bytes.Buffer) {
	a, logs := newAgent(t, m)
	if err := a.Registry.Register(presentTool{}); err != nil {
		t.Fatal(err)
	}
	a.Policy = policy.New([]string{"cli"}, []string{"get_time", "proxmox_list_nodes"})
	a.Executor = tools.NewExecutor(a.Registry, a.Policy, time.Second, 4096)
	return a, logs
}

func TestHybridShowsExactDataAfterTheComment(t *testing.T) {
	m := &fakeModel{replies: []llm.Completion{call(`proxmox_list_nodes {}`), text("El nodo va justo de RAM.")}}
	a, _ := hybridAgent(t, m)
	r, err := a.Handle(context.Background(), me, "¿cómo van los nodos?")
	if err != nil || !strings.HasPrefix(r.Text, "El nodo va justo de RAM.\n\nNodos: 1\n• pve · online") {
		t.Fatalf("%q %v", r.Text, err)
	}
	last := m.got[1].Messages[len(m.got[1].Messages)-1]
	if !strings.Contains(last.Content, presented) {
		t.Fatal("model not told that the user sees the data")
	}
	if h := a.Sessions.History(me); len(h) != 1 || strings.Contains(h[0].Assistant, "• pve") {
		t.Fatalf("data kept in history: %+v", h)
	}
}

func TestHybridEmptyCommentAndModelFailure(t *testing.T) {
	m := &fakeModel{replies: []llm.Completion{call(`proxmox_list_nodes {}`), text("")}}
	a, _ := hybridAgent(t, m)
	if r, err := a.Handle(context.Background(), me, "lista los nodos"); err != nil || !strings.HasPrefix(r.Text, "Nodos: 1") {
		t.Fatalf("%q %v", r.Text, err)
	}
	// If the second call fails, the user still gets the data and a notice.
	f := &failSecond{first: call(`proxmox_list_nodes {}`)}
	a, _ = hybridAgent(t, f)
	r, err := a.Handle(context.Background(), me, "lista los nodos")
	if err == nil || !strings.Contains(r.Text, "Nodos: 1") || !strings.Contains(r.Text, say("es", noticeUnavailable)) {
		t.Fatalf("%q %v", r.Text, err)
	}
}

type failSecond struct {
	first llm.Completion
	n     int
}

func (f *failSecond) Complete(context.Context, llm.CompletionRequest) (llm.Completion, error) {
	if f.n++; f.n == 1 {
		return f.first, nil
	}
	return llm.Completion{}, llm.ErrUnavailable
}

// approvableTool needs approval for everything except "uptime".
type approvableTool struct{ ran *[]string }

func (approvableTool) Spec() tools.ToolSpec {
	return tools.ToolSpec{Name: "run_command", ReadOnly: true, Schema: json.RawMessage(
		`{"type":"object","additionalProperties":false,"required":["target","command"],"properties":{"target":{"type":"string"},"command":{"type":"string"}}}`)}
}
func (t approvableTool) Execute(_ context.Context, raw json.RawMessage) (tools.ToolResult, error) {
	var a struct{ Target, Command string }
	_ = json.Unmarshal(raw, &a)
	if a.Command != "uptime" {
		return tools.ToolResult{}, tools.ErrNeedsApproval
	}
	*t.ran = append(*t.ran, a.Command)
	return tools.ToolResult{Text: "up"}, nil
}
func (t approvableTool) ExecuteApproved(_ context.Context, raw json.RawMessage) (tools.ToolResult, error) {
	var a struct{ Target, Command string }
	_ = json.Unmarshal(raw, &a)
	*t.ran = append(*t.ran, a.Command)
	if a.Command == "fail" {
		return tools.ToolResult{}, tools.Failure("refused by the server")
	}
	return tools.ToolResult{Text: "done: " + a.Command}, nil
}
func (approvableTool) Describe(raw json.RawMessage) (string, string) {
	var a struct{ Target, Command string }
	_ = json.Unmarshal(raw, &a)
	return a.Target, a.Command
}

func approvalAgent(t *testing.T, m llm.Model) (*Agent, *[]string) {
	a, _ := newAgent(t, m)
	var ran []string
	if err := a.Registry.Register(approvableTool{&ran}); err != nil {
		t.Fatal(err)
	}
	a.Policy = policy.New([]string{"cli"}, []string{"get_time", "run_command"})
	a.Executor = tools.NewExecutor(a.Registry, a.Policy, time.Second, 4096)
	return a, &ran
}

func TestMutationAsksAndRunsOnlyAfterApproval(t *testing.T) {
	restart := call(`run_command {"target":"node1","command":"systemctl restart nginx"}`)
	m := &fakeModel{replies: []llm.Completion{restart, restart, text("Hecho.")}}
	a, ran := approvalAgent(t, m)
	// The mutation guard no longer refuses when commands with approval exist.
	r, err := a.Handle(context.Background(), me, "Reinicia el servicio nginx")
	if err != nil || r.Approval == "" || !strings.Contains(r.Text, "systemctl restart nginx") || !strings.Contains(r.Text, "node1") || len(*ran) != 0 {
		t.Fatalf("%+v %v %v", r, err, *ran)
	}
	if _, err := a.Approve(context.Background(), other, r.Approval, true); err == nil || len(*ran) != 0 {
		t.Fatal("another caller approved")
	}
	// Approvals are single use, even after a refused attempt, so ask again.
	r, _ = a.Handle(context.Background(), me, "Reinicia el servicio nginx")
	got, err := a.Approve(context.Background(), me, r.Approval, true)
	if err != nil || len(*ran) != 1 || (*ran)[0] != "systemctl restart nginx" || !strings.Contains(got.Text, "Hecho.") {
		t.Fatalf("%+v %v %v", got, err, *ran)
	}
	if _, err := a.Approve(context.Background(), me, r.Approval, true); err == nil || len(*ran) != 1 {
		t.Fatal("approval reused")
	}
}

func TestDeclinedAndQueriesWithoutApproval(t *testing.T) {
	m := &fakeModel{replies: []llm.Completion{call(`run_command {"target":"node1","command":"rm -rf /tmp/x"}`)}}
	a, ran := approvalAgent(t, m)
	r, _ := a.Handle(context.Background(), me, "borra el directorio temporal x del servidor node1")
	got, err := a.Approve(context.Background(), me, r.Approval, false)
	if err != nil || len(*ran) != 0 || !strings.Contains(got.Text, "Cancelado") {
		t.Fatalf("%+v %v", got, err)
	}
	m2 := &fakeModel{replies: []llm.Completion{call(`run_command {"target":"node1","command":"uptime"}`), text("Lleva días encendido.")}}
	a2, ran2 := approvalAgent(t, m2)
	r2, err := a2.Handle(context.Background(), me, "¿cuánto tiempo lleva encendido el servidor? usa el comando uptime")
	if err != nil || r2.Approval != "" || len(*ran2) != 1 {
		t.Fatalf("%+v %v", r2, err)
	}
}

func TestApprovalExpires(t *testing.T) {
	var p approvals
	id := p.add(pending{created: time.Now().Add(-ApprovalTTL - time.Second)})
	if _, ok := p.take(id); ok {
		t.Fatal("expired approval accepted")
	}
}

func TestFailedChangeSaysSoAndIsRemembered(t *testing.T) {
	m := &fakeModel{replies: []llm.Completion{call(`run_command {"target":"node1","command":"fail"}`)}}
	a, _ := approvalAgent(t, m)
	r, _ := a.Handle(context.Background(), me, "reinicia el servicio x en node1")
	got, err := a.Approve(context.Background(), me, r.Approval, true)
	if err == nil || !strings.Contains(got.Text, "No he podido hacer el cambio") || !strings.Contains(got.Text, "refused by the server") {
		t.Fatalf("%+v %v", got, err)
	}
	h := a.Sessions.History(me)
	if len(h) == 0 || !strings.Contains(h[len(h)-1].Assistant, "refused by the server") || !strings.Contains(h[len(h)-1].Assistant, "fail") {
		t.Fatalf("failure not in history: %+v", h)
	}
}

func TestQuotedTextDoesNotPickTheRoute(t *testing.T) {
	m := &fakeModel{replies: []llm.Completion{text("Ese error significa que la acción no existe.")}}
	a, _ := newAgent(t, m)
	q := "ha dado este error" + router.QuoteMarker + "No he podido hacer el cambio. (reinicia todas las LXC: 501)»]"
	r, err := a.Handle(context.Background(), me, q)
	if err != nil || r.Route != "llm" || len(m.got) == 0 {
		t.Fatalf("%+v %v", r, err)
	}
	last := m.got[len(m.got)-1].Messages
	if !strings.Contains(last[len(last)-1].Content, "501") {
		t.Fatal("the model did not see the quoted message")
	}
}
