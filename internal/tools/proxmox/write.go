package proxmox

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"nanoagent/internal/tools"
)

// WriteSettings are an optional second token for approved changes. Without
// it, changes use the main token; Proxmox decides what that token may do.
func WriteSettings() []tools.Setting {
	return []tools.Setting{
		{Key: "proxmox.write_token_id", Help: "opcional: otro token solo para cambios; sin él se usa proxmox.token_id / optional separate token for changes", Validate: match(tokenID, "use user@realm!name")},
		{Key: "proxmox.write_token_secret", Secret: true, Help: "secreto del token de cambios / secret of the separate token", Validate: match(tokenSecret, "unexpected format")},
	}
}

// Write calls any Proxmox API endpoint that changes something. It never acts
// on its own: Execute always asks for approval, and ExecuteApproved sends the
// exact call the operator saw.
type Write struct{ Store tools.SettingsReader }

func (t Write) Spec() tools.ToolSpec {
	desc := "Change Proxmox through its API: create, start, stop, reboot, snapshot or delete guests, etc. " +
		"Give method, path and params as in the Proxmox API, with real node names and IDs. Examples: " +
		"POST /nodes/NODE/lxc/ID/status/start (status actions: start, stop, shutdown, reboot; VMs also reset, suspend, resume; " +
		"there is no restart: use reboot); POST /nodes/NODE/lxc with vmid, ostemplate (STORAGE:vztmpl/FILE), " +
		"hostname, memory, cores, rootfs (STORAGE:SIZE_GB), net0 (name=eth0,bridge=vmbr0,ip=dhcp); " +
		"for a free ID read /cluster/nextid with proxmox_get. The user approves every call."
	if !t.configured() {
		// Read on every request, so the model never pretends it can.
		desc = "UNAVAILABLE: Proxmox is not configured (no API token), so nothing can be created, started, stopped " +
			"or deleted. If asked to, say so at once and that the user can configure it with /set (see /config). " +
			"Do not ask for details."
	}
	return tools.ToolSpec{
		Name:        "proxmox_change",
		Description: desc,
		Schema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["method","path"],"properties":{` +
			`"method":{"type":"string","enum":["POST","PUT","DELETE"]},` +
			`"path":{"type":"string","maxLength":200},` +
			`"params":{"type":"object","maxProperties":30,"additionalProperties":{"type":["string","number","boolean"]}}}}`),
		ReadOnly: true, // changes only happen through ExecuteApproved
		Tags:     []string{"proxmox"},
	}
}

func (Write) Settings() []tools.Setting { return append(Settings(), WriteSettings()...) }

func (t Write) configured() bool {
	if t.Store == nil {
		return false
	}
	_, idKey, secretKey := t.keys()
	id, _ := t.Store.Get(idKey)
	secret, _ := t.Store.Get(secretKey)
	return id != "" && secret != ""
}

// keys picks the token for changes: the separate one when both of its
// settings are present, otherwise the main one.
func (t Write) keys() (separate bool, idKey, secretKey string) {
	id, _ := t.Store.Get("proxmox.write_token_id")
	secret, _ := t.Store.Get("proxmox.write_token_secret")
	if id != "" && secret != "" {
		return true, "proxmox.write_token_id", "proxmox.write_token_secret"
	}
	return false, "proxmox.token_id", "proxmox.token_secret"
}

func (t Write) client() (*client, error) {
	_, idKey, secretKey := t.keys()
	return newClientWith(t.Store, idKey, secretKey, true)
}

// Timeout leaves room to follow the task a change starts.
func (Write) Timeout() time.Duration { return 90 * time.Second }

type writeArgs struct {
	Method string         `json:"method"`
	Path   string         `json:"path"`
	Params map[string]any `json:"params"`
}

func parseWrite(raw json.RawMessage) (writeArgs, url.Values, error) {
	var a writeArgs
	err := json.Unmarshal(raw, &a)
	if err != nil || !slices.Contains([]string{"POST", "PUT", "DELETE"}, a.Method) {
		return a, nil, tools.ErrInvalidArgs
	}
	a.Path = strings.TrimPrefix(a.Path, "/api2/json")
	if !apiPath.MatchString(a.Path) || strings.Contains(a.Path, "..") {
		return a, nil, tools.Failure("invalid API path: use a plain path with real node names and IDs")
	}
	if strings.HasPrefix(a.Path, "/access") {
		return a, nil, tools.Failure("users, tokens and permissions cannot be changed through the agent")
	}
	if a.Path, err = statusAction(a.Path); err != nil {
		return a, nil, err
	}
	form := url.Values{}
	for k, v := range a.Params {
		switch x := v.(type) {
		case string:
			form.Set(k, x)
		case float64:
			form.Set(k, strconv.FormatFloat(x, 'f', -1, 64))
		case bool:
			form.Set(k, map[bool]string{true: "1", false: "0"}[x])
		default:
			return a, nil, tools.ErrInvalidArgs
		}
	}
	return a, form, nil
}

func (t Write) Execute(_ context.Context, raw json.RawMessage) (tools.ToolResult, error) {
	if _, _, err := parseWrite(raw); err != nil {
		return tools.ToolResult{}, err
	}
	// Report missing settings now, rather than after the user approves.
	if _, err := t.client(); err != nil {
		return tools.ToolResult{}, err
	}
	return tools.ToolResult{}, tools.ErrNeedsApproval
}

var guestStatus = regexp.MustCompile(`^(/nodes/[^/]+/(lxc|qemu)/\d+/status)/([^/]+)$`)

// statusActions are the guest power actions each type has in the Proxmox API.
var statusActions = map[string][]string{
	"lxc":  {"start", "stop", "shutdown", "reboot", "suspend", "resume"},
	"qemu": {"start", "stop", "shutdown", "reboot", "reset", "suspend", "resume"},
}

// statusAction checks a guest power action before anyone is asked to approve
// it. The usual word "restart" does not exist in the API: it becomes reboot,
// so the operator approves the call that is actually sent.
func statusAction(path string) (string, error) {
	m := guestStatus.FindStringSubmatch(path)
	if m == nil {
		return path, nil
	}
	action := strings.ToLower(m[3])
	if action == "restart" || action == "reload" {
		action = "reboot"
	}
	if !slices.Contains(statusActions[m[2]], action) {
		return path, tools.Failure(fmt.Sprintf("unknown %s status action %q: use one of %s",
			m[2], m[3], strings.Join(statusActions[m[2]], ", ")))
	}
	return m[1] + "/" + action, nil
}

var secretParam = regexp.MustCompile(`(?i)pass|secret|key|token`)

// Describe shows the exact call. Password-like values are partly hidden in
// the message only; the approved call sends them unchanged.
func (Write) Describe(raw json.RawMessage) (string, string) {
	a, form, err := parseWrite(raw)
	if err != nil {
		return "Proxmox", "(invalid call)"
	}
	var b strings.Builder
	b.WriteString(a.Method + " " + a.Path)
	keys := make([]string, 0, len(form))
	for k := range form {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		v := form.Get(k)
		if secretParam.MatchString(k) && len(v) > 2 {
			v = v[:2] + strings.Repeat("•", len(v)-2)
		}
		fmt.Fprintf(&b, "\n  %s = %s", k, v)
	}
	return "Proxmox (API)", b.String()
}

func (t Write) ExecuteApproved(ctx context.Context, raw json.RawMessage) (tools.ToolResult, error) {
	a, form, err := parseWrite(raw)
	if err != nil {
		return tools.ToolResult{}, err
	}
	c, err := t.client()
	if err != nil {
		return tools.ToolResult{}, err
	}
	var r struct {
		Data any `json:"data"`
	}
	if err := c.do(ctx, a.Method, a.Path, nil, form, &r); err != nil {
		return tools.ToolResult{}, err
	}
	// Most changes start a task (a UPID); follow it so the answer is the outcome.
	if upid, ok := r.Data.(string); ok && strings.HasPrefix(upid, "UPID:") {
		status, err := follow(ctx, c, upid)
		if err != nil {
			return tools.ToolResult{}, err
		}
		return tools.ToolResult{Text: fmt.Sprintf("%s %s: task finished with %s", a.Method, a.Path, status)}, nil
	}
	b, _ := json.Marshal(shrink(r.Data, 0))
	return tools.ToolResult{Text: fmt.Sprintf("%s %s: done. Response: %s", a.Method, a.Path, b)}, nil
}

// follow waits for a task to end and returns its exit status, such as "OK".
func follow(ctx context.Context, c *client, upid string) (string, error) {
	parts := strings.Split(upid, ":")
	if len(parts) < 2 {
		return "", tools.Failure("unexpected task identifier")
	}
	p := "/nodes/" + segment(parts[1]) + "/tasks/" + segment(upid) + "/status"
	for {
		var s struct {
			Data struct {
				Status     string `json:"status"`
				ExitStatus string `json:"exitstatus"`
			} `json:"data"`
		}
		ro := &client{base: c.base, auth: c.auth, http: c.http} // status reads need no write access
		if err := ro.do(ctx, http.MethodGet, p, nil, nil, &s); err != nil {
			return "", err
		}
		if s.Data.Status == "stopped" {
			return s.Data.ExitStatus, nil
		}
		select {
		case <-ctx.Done():
			return "", tools.Failure("the task is still running; check it later with the task list")
		case <-time.After(time.Second):
		}
	}
}

var segmentRe = regexp.MustCompile(`^[A-Za-z0-9_.:@!-]+$`)

// segment returns a path segment taken from Proxmox data, such as a node name
// or a task ID. The client escapes paths itself, so anything outside this
// safe set is replaced rather than escaped twice.
func segment(s string) string {
	if !segmentRe.MatchString(s) {
		return "invalid"
	}
	return s
}

func printableText(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
}
