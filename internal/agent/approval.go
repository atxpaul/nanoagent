package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	ctxbudget "nanoagent/internal/context"
	"nanoagent/internal/llm"
	"nanoagent/internal/policy"
	"nanoagent/internal/router"
	"nanoagent/internal/session"
	"nanoagent/internal/tools"
)

// ApprovalTTL bounds how long a proposed action stays approvable.
const ApprovalTTL = 5 * time.Minute

// pending is an action the operator must approve. Approval binds the exact
// tool, arguments and caller that were shown.
type pending struct {
	caller   policy.Identity
	question string
	lang     router.Lang
	call     llm.ToolCall
	created  time.Time
}

type approvals struct {
	mu sync.Mutex
	m  map[string]pending
}

func (p *approvals) add(x pending) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.m == nil {
		p.m = map[string]pending{}
	}
	for id, v := range p.m {
		if time.Since(v.created) > ApprovalTTL {
			delete(p.m, id)
		}
	}
	id := requestID()
	p.m[id] = x
	return id
}

// take removes and returns the action: an approval can be used only once.
func (p *approvals) take(id string) (pending, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	x, ok := p.m[id]
	delete(p.m, id)
	return x, ok && time.Since(x.created) <= ApprovalTTL
}

var errExpired = errors.New("approval expired or unknown")

func askText(l router.Lang, target, action string) string {
	if l == router.EN {
		return fmt.Sprintf("This changes the system, so I need your approval. On %s:\n\n%s", target, action)
	}
	return fmt.Sprintf("Esto modifica el sistema, así que necesito tu aprobación. En %s:\n\n%s", target, action)
}

// Approve runs or discards a proposed action, then lets the model comment on
// the outcome as the answer to the original question.
func (a *Agent) Approve(ctx context.Context, id policy.Identity, approvalID string, ok bool) (Reply, error) {
	x, found := a.approvals.take(approvalID)
	lang := x.lang
	if !found || x.caller != id {
		return Reply{Route: "approval", Text: map[router.Lang]string{
			router.ES: "Esa aprobación ya no es válida (caducada o usada).", router.EN: "That approval is no longer valid (expired or used).",
		}[router.Detect("")]}, errExpired
	}
	if !ok {
		a.Log.Info("approval", "status", "declined", "tool", x.call.Name)
		return Reply{Route: "approval", Text: map[router.Lang]string{router.ES: "Cancelado. No he ejecutado nada.", router.EN: "Cancelled. Nothing was run."}[lang]}, nil
	}
	t, has := a.Registry.Tool(x.call.Name)
	ap, approvable := t.(tools.Approvable)
	if !has || !approvable || !a.Policy.AllowTool(id, x.call.Name) {
		return Reply{Route: "approval", Text: say(lang, noticeDenied)}, tools.ErrDenied
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, a.Limits.Turn)
	defer cancel()
	tctx, tcancel := context.WithTimeout(ctx, 60*time.Second)
	r, err := ap.ExecuteApproved(tctx, json.RawMessage(x.call.Arguments))
	tcancel()
	a.Log.Info("approval", "status", "approved", "tool", x.call.Name, "result", classify(err), "reason", reason(err),
		"ms", time.Since(start).Milliseconds())
	rep := Reply{Route: "approval", ToolCalls: 1}
	if err != nil {
		n := say(lang, noticeChangeFailed)
		if f := tools.Failure(""); errors.As(err, &f) {
			n += " (" + f.Error() + ")"
		}
		rep.Text = n
		// Keep the failure in the conversation, so "what was that error?"
		// can be answered.
		_, action := ap.Describe(json.RawMessage(x.call.Arguments))
		a.Sessions.Append(id, session.Exchange{User: x.question, Assistant: "[approved action failed: " + action + "] " + n})
		return rep, err
	}
	var shown []string
	content := r.Text
	if p, ok := presenters[x.call.Name]; ok {
		if s, ok := p(lang, r); ok {
			shown = append(shown, s)
			content += "\n[" + presented + " " + replyIn[lang] + "]"
		}
	}
	// One model call to answer the original question with the result.
	select {
	case a.slot <- struct{}{}:
		defer func() { <-a.slot }()
	case <-ctx.Done():
		return withShown(rep, shown), nil
	}
	current := []llm.Message{
		{Role: llm.User, Content: x.question},
		{Role: llm.Assistant, ToolCalls: []llm.ToolCall{x.call}},
		{Role: llm.ToolRole, ToolCallID: x.call.ID, Content: content},
	}
	built, err := ctxbudget.Build(ctx, a.Counter, ctxbudget.Input{
		System: a.system(), History: a.Sessions.History(id), Current: current, HistoryTo: a.Limits.History, Max: a.Limits.Input,
	})
	if err == nil {
		var c llm.Completion
		c, err = a.Model.Complete(ctx, llm.CompletionRequest{Messages: built.Messages, MaxTokens: a.Limits.Answer})
		rep.LLMCalls = 1
		if err == nil && len(c.ToolCalls) == 0 {
			rep.Text = c.Content
		}
	}
	// The command ran either way; the comment is a bonus.
	rep = withShown(rep, shown)
	if rep.Text == "" {
		rep.Text = r.Text
	}
	a.Sessions.Append(id, session.Exchange{User: x.question, Assistant: "[approved action ran; result shown to the user]"})
	return rep, nil
}
