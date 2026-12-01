package remote

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"nanoagent/internal/tools"
)

const maxModelOutput = 3000

// placeholder catches template text like <vmid> or <container_id>.
var placeholder = regexp.MustCompile(`<[A-Za-z_][A-Za-z0-9_ -]{0,30}>`)

// RunCommand runs a shell command on a configured machine. Recognized queries
// run at once; any other command returns tools.ErrNeedsApproval and runs only
// through ExecuteApproved, after the operator agrees.
type RunCommand struct{ Client *Client }

func (t RunCommand) Spec() tools.ToolSpec {
	desc := "Run a shell command on the agent's own machine (target local) or on one of the user's machines over SSH. On Proxmox nodes, " +
		"'pct exec ID -- CMD' runs inside an LXC and 'pct list' lists them. Queries run at once; " +
		"anything that changes the system waits for the user's approval. Commands must finish on their own: " +
		"ping -c 4, top -b -n 1, journalctl -n 50 --no-pager."
	if names := t.Client.Targets(); len(names) > 0 {
		desc += " Machines: " + strings.Join(names, ", ") + "."
	}
	return tools.ToolSpec{
		Name:        "run_command",
		Description: desc,
		Schema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["command"],"properties":{` +
			`"target":{"type":"string","maxLength":32,"description":"machine that runs the command; default local"},` +
			`"command":{"type":"string","minLength":1,"maxLength":2000}}}`),
		ReadOnly: true, // see Execute: changes only happen through approval
		Tags:     []string{"shell"},
	}
}

func (RunCommand) Settings() []tools.Setting { return Settings() }

// Timeout covers slow commands such as a loop over every container.
func (RunCommand) Timeout() time.Duration { return 45 * time.Second }

type args struct {
	Target  string `json:"target"`
	Command string `json:"command"`
}

func parse(raw json.RawMessage) (args, error) {
	var a args
	if err := json.Unmarshal(raw, &a); err != nil || strings.TrimSpace(a.Command) == "" {
		return a, tools.ErrInvalidArgs
	}
	a.Command = strings.TrimSpace(a.Command)
	if a.Target == "" {
		a.Target = Local
	}
	return a, nil
}

func (t RunCommand) Execute(ctx context.Context, raw json.RawMessage) (tools.ToolResult, error) {
	a, err := parse(raw)
	if err != nil {
		return tools.ToolResult{}, err
	}
	if _, err := t.Client.target(a.Target); err != nil {
		return tools.ToolResult{}, err
	}
	if placeholder.MatchString(a.Command) {
		return tools.ToolResult{}, tools.Failure("the command contains a placeholder such as <vmid>: " +
			"find the real value first (for example with pct list) or ask the user")
	}
	if !ReadOnly(a.Command) {
		return tools.ToolResult{}, tools.ErrNeedsApproval
	}
	return t.run(ctx, a)
}

// ExecuteApproved runs a command the operator approved, exactly as shown.
func (t RunCommand) ExecuteApproved(ctx context.Context, raw json.RawMessage) (tools.ToolResult, error) {
	a, err := parse(raw)
	if err != nil {
		return tools.ToolResult{}, err
	}
	return t.run(ctx, a)
}

// Describe is what the operator sees before approving.
func (RunCommand) Describe(raw json.RawMessage) (target, action string) {
	a, _ := parse(raw)
	return a.Target, a.Command
}

func (t RunCommand) run(ctx context.Context, a args) (tools.ToolResult, error) {
	o, err := t.Client.Run(ctx, a.Target, a.Command)
	if err != nil {
		return tools.ToolResult{}, err
	}
	b, err := json.Marshal(o)
	if err != nil {
		return tools.ToolResult{}, err
	}
	text := o.Output
	cut := o.Truncated
	if len(text) > maxModelOutput {
		text, cut = text[len(text)-maxModelOutput:], true // the end usually matters most
	}
	head := fmt.Sprintf("exit=%d", o.Exit)
	if cut {
		head += " (output truncated, showing the end)"
	}
	return tools.ToolResult{Data: b, Text: head + "\n" + text, Truncated: cut}, nil
}
