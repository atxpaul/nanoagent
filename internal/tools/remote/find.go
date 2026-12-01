package remote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"nanoagent/internal/tools"
)

// FindProcess looks for a program on every configured machine. On a Proxmox
// node the host sees the processes of all its LXCs, including Docker inside
// them; each process's cgroup names its container. It only reads /proc and
// the container configs, so it never needs approval.
type FindProcess struct{ Client *Client }

func (t FindProcess) Spec() tools.ToolSpec {
	desc := "Find which machine or LXC container runs a program: searches the processes of every Proxmox node, " +
		"including those inside LXCs and their Docker containers. Give one program name, e.g. nginx, postgres, jellyfin. " +
		"Cannot look inside VMs."
	if len(t.Client.remotes()) == 0 {
		desc = "UNAVAILABLE: no SSH machines are configured, so processes cannot be searched. " +
			"If asked, tell the user to add the Proxmox nodes with /set ssh.targets name=root@IP, then /sshkey and /check."
	}
	return tools.ToolSpec{
		Name:        "find_process",
		Description: desc,
		Schema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["program"],"properties":{` +
			`"program":{"type":"string","minLength":2,"maxLength":60,"description":"program or process name"}}}`),
		ReadOnly: true,
		Tags:     []string{"shell", "proxmox"},
	}
}

func (FindProcess) Settings() []tools.Setting { return Settings() }

func (FindProcess) Timeout() time.Duration { return 40 * time.Second }

// FindResult is the data behind the answer.
type FindResult struct {
	Program  string   `json:"program"`
	Searched []string `json:"searched"`
	Hits     []Hit    `json:"hits"`
	Failed   []string `json:"failed,omitempty"` // fixed texts, one per machine
}

// Hit groups the matching processes of one container or host.
type Hit struct {
	Target   string   `json:"target"`
	Kind     string   `json:"kind"` // host | lxc
	ID       int      `json:"id,omitempty"`
	Name     string   `json:"name,omitempty"`
	Count    int      `json:"count"`
	Commands []string `json:"commands"` // distinct, at most three
}

var programRe = regexp.MustCompile(`^[A-Za-z0-9._+:-]{2,40}$`)

// program keeps the first word: "nginx proxy manager" runs as nginx.
func program(raw json.RawMessage) (string, error) {
	var a struct {
		Program string `json:"program"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", tools.ErrInvalidArgs
	}
	f := strings.Fields(a.Program)
	if len(f) == 0 || !programRe.MatchString(f[0]) {
		return "", fmt.Errorf("%w: program must be a name like nginx", tools.ErrInvalidArgs)
	}
	return f[0], nil
}

// findScript prints kind, container id, container name and command line for
// each matching process, skipping itself. p is validated by programRe, so it
// cannot leave the single quotes.
func findScript(p string) string {
	return `p='` + p + `'; me=$$
ps -eo pid=,ppid=,args= 2>/dev/null | awk -v p="$p" -v me="$me" 'BEGIN{p=tolower(p)}
$1!=me && $2!=me { pid=$1; $1=""; $2=""; sub(/^ +/, ""); if (index(tolower($0), p)) print pid "\t" substr($0, 1, 160) }' |
head -n 300 | while IFS='	' read -r pid args; do
  id=$(grep -oE '(lxc/|lxc\.payload\.)[0-9]+' /proc/$pid/cgroup 2>/dev/null | head -n 1 | grep -oE '[0-9]+$')
  kind=host; name=
  if [ -n "$id" ]; then kind=lxc; name=$(sed -n 's/^hostname: //p' /etc/pve/lxc/$id.conf 2>/dev/null); fi
  printf '%s\t%s\t%s\t%s\n' "$kind" "$id" "$name" "$args"
done`
}

func (t FindProcess) Execute(ctx context.Context, raw json.RawMessage) (tools.ToolResult, error) {
	p, err := program(raw)
	if err != nil {
		return tools.ToolResult{}, err
	}
	ts := t.Client.remotes()
	if len(ts) == 0 {
		return tools.ToolResult{}, tools.Failure("no SSH machines are configured: the user must add the Proxmox nodes with /set ssh.targets name=root@IP, then /sshkey and /check")
	}
	res := FindResult{Program: p}
	outs := make([]string, len(ts))
	errs := make([]error, len(ts))
	var wg sync.WaitGroup
	for i, name := range ts {
		res.Searched = append(res.Searched, name)
		wg.Go(func() {
			o, err := t.Client.Run(ctx, name, findScript(p))
			outs[i], errs[i] = o.Output, err
		})
	}
	wg.Wait()
	if ctx.Err() != nil {
		return tools.ToolResult{}, ctx.Err()
	}
	for i, name := range ts {
		if errs[i] != nil {
			var f tools.Failure
			if !errors.As(errs[i], &f) {
				f = tools.Failure("search failed on " + name)
			}
			res.Failed = append(res.Failed, string(f))
			continue
		}
		res.Hits = append(res.Hits, group(name, outs[i])...)
	}
	if len(res.Failed) == len(ts) {
		return tools.ToolResult{}, tools.Failure(strings.Join(res.Failed, "; "))
	}
	b, err := json.Marshal(res)
	if err != nil {
		return tools.ToolResult{}, err
	}
	return tools.ToolResult{Data: b, Text: res.text()}, nil
}

func group(target, out string) []Hit {
	var hits []Hit
	for _, l := range strings.Split(out, "\n") {
		f := strings.SplitN(l, "\t", 4)
		if len(f) != 4 || (f[0] != "host" && f[0] != "lxc") {
			continue
		}
		id, _ := strconv.Atoi(f[1])
		i := slices.IndexFunc(hits, func(h Hit) bool { return h.Kind == f[0] && h.ID == id })
		if i < 0 {
			hits = append(hits, Hit{Target: target, Kind: f[0], ID: id, Name: printable(f[2], 64)})
			i = len(hits) - 1
		}
		h := &hits[i]
		h.Count++
		cmd := printable(f[3], 160)
		if len(h.Commands) < 3 && cmd != "" && !slices.Contains(h.Commands, cmd) {
			h.Commands = append(h.Commands, cmd)
		}
	}
	return hits
}

// printable drops control characters: process titles come from other programs.
func printable(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, strings.ToValidUTF8(strings.TrimSpace(s), "?"))
	if len(s) > n {
		s = s[:n]
	}
	return s
}

func (r FindResult) text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "program %q searched on %s: %d places", r.Program, strings.Join(r.Searched, ", "), len(r.Hits))
	for _, h := range r.Hits {
		fmt.Fprintf(&b, "\n- %s", h.Where())
		fmt.Fprintf(&b, ": %d processes, e.g. %s", h.Count, strings.Join(h.Commands, " | "))
	}
	for _, f := range r.Failed {
		b.WriteString("\n- not searched: " + f)
	}
	return b.String()
}

// Where names the container or host.
func (h Hit) Where() string {
	if h.Kind == "lxc" {
		s := fmt.Sprintf("LXC %d", h.ID)
		if h.Name != "" {
			s += " (" + h.Name + ")"
		}
		return s + " on " + h.Target
	}
	return "host " + h.Target
}

// remotes lists configured SSH machines, without local.
func (c *Client) remotes() []string {
	return slices.DeleteFunc(c.Targets(), func(n string) bool { return n == Local })
}
