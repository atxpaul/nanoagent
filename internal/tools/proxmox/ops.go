package proxmox

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"nanoagent/internal/tools"
)

// Storage is the normalized record for one storage on one node.
type Storage struct {
	Name    string  `json:"storage"`
	Node    string  `json:"node"`
	Status  string  `json:"status"`
	UsedGiB float64 `json:"used_gib"`
	MaxGiB  float64 `json:"max_gib"`
	FreeGiB float64 `json:"free_gib"`
	UsedPct float64 `json:"used_pct"`
	Shared  bool    `json:"shared,omitempty"`
}

type ListStorage struct{ Store tools.SettingsReader }

func (ListStorage) Spec() tools.ToolSpec {
	return tools.ToolSpec{
		Name:        "proxmox_list_storage",
		Description: "List Proxmox storage on every node with used and free space.",
		Schema:      json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{}}`),
		ReadOnly:    true,
		Tags:        []string{"proxmox"},
	}
}

func (ListStorage) Settings() []tools.Setting { return Settings() }

func (t ListStorage) Execute(ctx context.Context, _ json.RawMessage) (tools.ToolResult, error) {
	c, err := newClient(t.Store)
	if err != nil {
		return tools.ToolResult{}, err
	}
	var r struct {
		Data []struct {
			Storage string  `json:"storage"`
			Node    string  `json:"node"`
			Status  string  `json:"status"`
			Disk    float64 `json:"disk"`
			MaxDisk float64 `json:"maxdisk"`
			Shared  int     `json:"shared"`
		} `json:"data"`
	}
	if err := c.get(ctx, "/cluster/resources", url.Values{"type": {"storage"}}, &r); err != nil {
		return tools.ToolResult{}, err
	}
	out := []Storage{}
	for _, d := range r.Data {
		s := Storage{Name: d.Storage, Node: d.Node, Status: d.Status, UsedGiB: round(d.Disk / (1 << 30)),
			MaxGiB: round(d.MaxDisk / (1 << 30)), FreeGiB: round((d.MaxDisk - d.Disk) / (1 << 30)), Shared: d.Shared == 1}
		if d.MaxDisk > 0 {
			s.UsedPct = round(d.Disk / d.MaxDisk * 100)
		}
		out = append(out, s)
	}
	slices.SortFunc(out, func(a, b Storage) int {
		return cmp.Or(strings.Compare(a.Node, b.Node), strings.Compare(a.Name, b.Name))
	})
	var text strings.Builder
	fmt.Fprintf(&text, "storages=%d", len(out))
	for _, s := range out {
		fmt.Fprintf(&text, "\n%s on %s %s used=%.0f%% free=%.1fGiB of %.1fGiB", printable(s.Name), printable(s.Node),
			s.Status, s.UsedPct, s.FreeGiB, s.MaxGiB)
	}
	b, err := json.Marshal(out)
	if err != nil {
		return tools.ToolResult{}, err
	}
	return tools.ToolResult{Data: b, Text: text.String()}, nil
}

// Task is a finished or running Proxmox task, such as a backup.
type Task struct {
	Type    string `json:"type"`
	ID      string `json:"id,omitempty"` // usually the guest ID
	Node    string `json:"node"`
	User    string `json:"user"`
	Status  string `json:"status"` // OK, an error text, or "running"
	Started string `json:"started"`
	Failed  bool   `json:"failed"`
}

// TaskResult is the structured result of proxmox_list_tasks.
type TaskResult struct {
	Type       string `json:"type,omitempty"`
	OnlyFailed bool   `json:"only_failed,omitempty"`
	Total      int    `json:"total"`
	Failed     int    `json:"failed"`
	Tasks      []Task `json:"tasks"`
}

type ListTasks struct {
	Store tools.SettingsReader
	Local *time.Location
}

func (ListTasks) Spec() tools.ToolSpec {
	return tools.ToolSpec{
		Name: "proxmox_list_tasks",
		Description: "Recent Proxmox tasks across the cluster, newest first, with their result. " +
			"Use type vzdump for backups. Set failed to true to show only failures.",
		Schema: json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{` +
			`"type":{"type":"string","enum":["vzdump","qmstart","qmstop","vzstart","vzstop","qmsnapshot","vzsnapshot"]},` +
			`"failed":{"type":"boolean"}}}`),
		ReadOnly: true,
		Tags:     []string{"proxmox"},
	}
}

func (ListTasks) Settings() []tools.Setting { return Settings() }

const maxTasks = 15

type rawTask struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	Node      string `json:"node"`
	User      string `json:"user"`
	Status    string `json:"status"`
	StartTime int64  `json:"starttime"`
	EndTime   int64  `json:"endtime"`
}

func (t ListTasks) Execute(ctx context.Context, args json.RawMessage) (tools.ToolResult, error) {
	var in struct {
		Type   string `json:"type"`
		Failed bool   `json:"failed"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return tools.ToolResult{}, tools.ErrInvalidArgs
	}
	c, err := newClient(t.Store)
	if err != nil {
		return tools.ToolResult{}, err
	}
	var r struct {
		Data []rawTask `json:"data"`
	}
	if err := c.get(ctx, "/cluster/tasks", nil, &r); err != nil {
		return tools.ToolResult{}, err
	}
	slices.SortFunc(r.Data, func(a, b rawTask) int { return cmp.Compare(b.StartTime, a.StartTime) })
	loc := t.Local
	if loc == nil {
		loc = time.Local
	}
	res := TaskResult{Type: in.Type, OnlyFailed: in.Failed, Tasks: []Task{}}
	for _, d := range r.Data {
		if in.Type != "" && d.Type != in.Type {
			continue
		}
		status := d.Status
		if d.EndTime == 0 && status == "" {
			status = "running"
		}
		failed := status != "OK" && status != "running" && !strings.HasPrefix(status, "WARNINGS")
		if in.Failed && !failed {
			continue
		}
		res.Total++
		if failed {
			res.Failed++
		}
		if len(res.Tasks) < maxTasks {
			res.Tasks = append(res.Tasks, Task{Type: d.Type, ID: d.ID, Node: d.Node, User: d.User, Status: shorten(status, 80),
				Started: time.Unix(d.StartTime, 0).In(loc).Format("2006-01-02 15:04"), Failed: failed})
		}
	}
	var text strings.Builder
	fmt.Fprintf(&text, "matching=%d failed=%d shown=%d (Proxmox keeps only recent tasks)", res.Total, res.Failed, len(res.Tasks))
	for _, k := range res.Tasks {
		fmt.Fprintf(&text, "\n%s %s id=%s node=%s status=%s", k.Started, k.Type, printable(k.ID), printable(k.Node), printable(k.Status))
	}
	b, err := json.Marshal(res)
	if err != nil {
		return tools.ToolResult{}, err
	}
	return tools.ToolResult{Data: b, Text: text.String(), Truncated: res.Total > len(res.Tasks)}, nil
}

func shorten(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
