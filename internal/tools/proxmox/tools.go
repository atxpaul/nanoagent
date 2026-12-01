package proxmox

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"nanoagent/internal/tools"
)

const emptyHint = "Proxmox returned no guests at all. If guests exist, the API token lacks permission: " +
	"with Privilege Separation, give the token itself the PVEAuditor role on / (Datacenter > Permissions > API Token Permission)."

// ListFilter is what the model may ask for; every field is optional.
type ListFilter struct {
	Type      string  `json:"type,omitempty"`
	Status    string  `json:"status,omitempty"`
	VMID      int     `json:"vmid,omitempty"`
	Name      string  `json:"name,omitempty"`
	MinMemPct float64 `json:"min_mem_pct,omitempty"`
	MinCPUPct float64 `json:"min_cpu_pct,omitempty"`
	SortBy    string  `json:"sort_by,omitempty"`
}

// ListResult is the structured result of proxmox_list_guests.
type ListResult struct {
	Filter    ListFilter `json:"filter"`
	Total     int        `json:"total"`
	Shown     int        `json:"shown"`
	Guests    []Guest    `json:"guests"`
	Truncated bool       `json:"truncated,omitempty"`
	Note      string     `json:"note,omitempty"`
}

type ListGuests struct{ Store tools.SettingsReader }

func (ListGuests) Spec() tools.ToolSpec {
	return tools.ToolSpec{
		Name: "proxmox_list_guests",
		Description: "List Proxmox VMs (qemu) and LXC containers with status, node, CPU and memory. " +
			"Every argument is optional; pass none to list everything. Use only the filters the user asked for.",
		Schema: json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{` +
			`"type":{"type":"string","enum":["lxc","qemu"]},` +
			`"status":{"type":"string","enum":["running","stopped"]},` +
			`"vmid":{"type":"integer","minimum":100},` +
			`"name":{"type":"string","minLength":2,"maxLength":64},` +
			`"min_mem_pct":{"type":"number","minimum":0,"maximum":100},` +
			`"min_cpu_pct":{"type":"number","minimum":0,"maximum":100},` +
			`"sort_by":{"type":"string","enum":["vmid","mem","cpu"]}}}`),
		ReadOnly: true,
		Tags:     []string{"proxmox"},
	}
}

func (ListGuests) Settings() []tools.Setting { return Settings() }

func (t ListGuests) Execute(ctx context.Context, args json.RawMessage) (tools.ToolResult, error) {
	var f ListFilter
	if err := json.Unmarshal(args, &f); err != nil {
		return tools.ToolResult{}, tools.ErrInvalidArgs
	}
	c, err := newClient(t.Store)
	if err != nil {
		return tools.ToolResult{}, err
	}
	all, err := c.guests(ctx)
	if err != nil {
		return tools.ToolResult{}, err
	}
	var match []Guest
	name := strings.ToLower(f.Name)
	for _, g := range all {
		if (f.Type == "" || g.Type == f.Type) && (f.Status == "" || g.Status == f.Status) &&
			(f.VMID == 0 || g.VMID == f.VMID) && strings.Contains(strings.ToLower(g.Name), name) &&
			g.MemPct >= f.MinMemPct && g.CPUPct >= f.MinCPUPct {
			match = append(match, g)
		}
	}
	switch f.SortBy {
	case "mem":
		slices.SortStableFunc(match, func(a, b Guest) int { return cmp.Compare(b.MemPct, a.MemPct) })
	case "cpu":
		slices.SortStableFunc(match, func(a, b Guest) int { return cmp.Compare(b.CPUPct, a.CPUPct) })
	}
	res := ListResult{Filter: f, Total: len(match), Guests: match[:min(len(match), maxGuests)]}
	if res.Guests == nil {
		res.Guests = []Guest{}
	}
	res.Shown, res.Truncated = len(res.Guests), res.Total > len(res.Guests)
	if len(all) == 0 {
		// Proxmox hides guests the token may not see instead of failing.
		res.Note = emptyHint
	}
	b, err := json.Marshal(res)
	if err != nil {
		return tools.ToolResult{}, err
	}
	// The model gets compact lines; formatters use the JSON.
	var text strings.Builder
	fmt.Fprintf(&text, "total=%d shown=%d", res.Total, res.Shown)
	if res.Note != "" {
		text.WriteString("\nnote: " + res.Note)
	}
	for _, g := range res.Guests {
		text.WriteByte('\n')
		text.WriteString(line(g))
	}
	return tools.ToolResult{Data: b, Text: text.String(), Truncated: res.Truncated}, nil
}

// Node is the normalized record for a physical node.
type Node struct {
	Name    string  `json:"node"`
	Status  string  `json:"status"`
	CPUPct  float64 `json:"cpu_pct"`
	CPUs    int     `json:"cpus"`
	MemPct  float64 `json:"mem_pct"`
	MemGiB  float64 `json:"mem_gib"`
	MaxGiB  float64 `json:"max_mem_gib"`
	DiskPct float64 `json:"disk_pct"`
	UptimeH float64 `json:"uptime_h"`
}

type ListNodes struct{ Store tools.SettingsReader }

func (ListNodes) Spec() tools.ToolSpec {
	return tools.ToolSpec{
		Name:        "proxmox_list_nodes",
		Description: "List the physical Proxmox nodes with status, CPU, memory, root disk use and uptime.",
		Schema:      json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{}}`),
		ReadOnly:    true,
		Tags:        []string{"proxmox"},
	}
}

func (ListNodes) Settings() []tools.Setting { return Settings() }

func (t ListNodes) Execute(ctx context.Context, _ json.RawMessage) (tools.ToolResult, error) {
	c, err := newClient(t.Store)
	if err != nil {
		return tools.ToolResult{}, err
	}
	var r struct {
		Data []struct {
			Node    string  `json:"node"`
			Status  string  `json:"status"`
			CPU     float64 `json:"cpu"`
			MaxCPU  int     `json:"maxcpu"`
			Mem     float64 `json:"mem"`
			MaxMem  float64 `json:"maxmem"`
			Disk    float64 `json:"disk"`
			MaxDisk float64 `json:"maxdisk"`
			Uptime  float64 `json:"uptime"`
		} `json:"data"`
	}
	if err := c.get(ctx, "/nodes", nil, &r); err != nil {
		return tools.ToolResult{}, err
	}
	nodes := []Node{}
	var text strings.Builder
	fmt.Fprintf(&text, "nodes=%d", len(r.Data))
	for _, d := range r.Data {
		n := Node{Name: d.Node, Status: d.Status, CPUPct: round(d.CPU * 100), CPUs: d.MaxCPU,
			MemGiB: round(d.Mem / (1 << 30)), MaxGiB: round(d.MaxMem / (1 << 30)), UptimeH: round(d.Uptime / 3600)}
		if d.MaxMem > 0 {
			n.MemPct = round(d.Mem / d.MaxMem * 100)
		}
		if d.MaxDisk > 0 {
			n.DiskPct = round(d.Disk / d.MaxDisk * 100)
		}
		nodes = append(nodes, n)
		fmt.Fprintf(&text, "\n%s %s cpu=%.0f%% of %d mem=%.0f%% (%.1f/%.1fGiB) disk=%.0f%% uptime=%.0fh",
			printable(n.Name), n.Status, n.CPUPct, n.CPUs, n.MemPct, n.MemGiB, n.MaxGiB, n.DiskPct, n.UptimeH)
	}
	slices.SortFunc(nodes, func(a, b Node) int { return strings.Compare(a.Name, b.Name) })
	b, err := json.Marshal(nodes)
	if err != nil {
		return tools.ToolResult{}, err
	}
	return tools.ToolResult{Data: b, Text: text.String()}, nil
}

// apiPath accepts plain API paths; it never lets a value add a query or climb.
var apiPath = regexp.MustCompile(`^(/[A-Za-z0-9_.:-]+)+/?$`)

type Get struct{ Store tools.SettingsReader }

func (Get) Spec() tools.ToolSpec {
	return tools.ToolSpec{
		Name: "proxmox_get",
		Description: "Read any Proxmox API path (GET only) for details no other tool gives. Write real node names and " +
			"IDs: /nodes/NODE/lxc/ID/config, /nodes/NODE/qemu/ID/config, /nodes/NODE/lxc/ID/snapshot, " +
			"/nodes/NODE/network, /cluster/backup (backup schedules), /cluster/status.",
		Schema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["path"],"properties":{` +
			`"path":{"type":"string","maxLength":200,"description":"API path after /api2/json"},` +
			`"query":{"type":"object","maxProperties":5,"additionalProperties":{"type":"string","maxLength":64}}}}`),
		ReadOnly: true,
		Tags:     []string{"proxmox"},
	}
}

func (Get) Settings() []tools.Setting { return Settings() }

func (t Get) Execute(ctx context.Context, args json.RawMessage) (tools.ToolResult, error) {
	var in struct {
		Path  string            `json:"path"`
		Query map[string]string `json:"query"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return tools.ToolResult{}, tools.ErrInvalidArgs
	}
	p := strings.TrimPrefix(in.Path, "/api2/json")
	if !apiPath.MatchString(p) || strings.Contains(p, "..") {
		return tools.ToolResult{}, tools.Failure("invalid API path: use a plain path such as /cluster/resources, " +
			"with real node names and IDs instead of placeholders")
	}
	if strings.HasPrefix(p, "/access") {
		return tools.ToolResult{}, tools.Failure("access control paths are not available")
	}
	q := url.Values{}
	for k, v := range in.Query {
		q.Set(k, v)
	}
	c, err := newClient(t.Store)
	if err != nil {
		return tools.ToolResult{}, err
	}
	var r struct {
		Data any `json:"data"`
	}
	if err := c.get(ctx, p, q, &r); err != nil {
		return tools.ToolResult{}, err
	}
	b, err := json.Marshal(shrink(r.Data, 0))
	if err != nil {
		return tools.ToolResult{}, err
	}
	return tools.ToolResult{Text: string(b)}, nil
}

// shrink bounds a JSON value: long arrays, long strings and deep nesting are
// cut, with markers the model can read.
func shrink(v any, depth int) any {
	switch x := v.(type) {
	case []any:
		if depth > 3 {
			return fmt.Sprintf("[%d items]", len(x))
		}
		out := make([]any, 0, min(len(x), 25)+1)
		for i, e := range x {
			if i == 25 {
				out = append(out, fmt.Sprintf("... %d more", len(x)-25))
				break
			}
			out = append(out, shrink(e, depth+1))
		}
		return out
	case map[string]any:
		if depth > 3 {
			return "{...}"
		}
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = shrink(e, depth+1)
		}
		return out
	case string:
		if len(x) > 160 {
			return x[:160] + "..."
		}
	}
	return v
}

func line(g Guest) string {
	return fmt.Sprintf("%d %s %s %s node=%s cpu=%.0f%% mem=%.0f%%", g.VMID, printable(g.Name), g.Type, g.Status,
		printable(g.Node), g.CPUPct, g.MemPct)
}

// printable keeps names on one line and free of control characters.
func printable(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == ' ' {
			return '_'
		}
		return r
	}, strings.ToValidUTF8(s, "?"))
	if len(s) > 64 {
		s = s[:64]
	}
	return s
}
