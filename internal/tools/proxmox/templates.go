package proxmox

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"nanoagent/internal/tools"
)

// Template is an LXC template or ISO image stored on a node, or one that
// Proxmox offers for download.
type Template struct {
	Node    string  `json:"node,omitempty"`
	Storage string  `json:"storage,omitempty"`
	Name    string  `json:"name"`
	SizeMiB float64 `json:"size_mib,omitempty"`
}

// TemplateResult is the structured result of proxmox_list_templates.
type TemplateResult struct {
	Kind         string     `json:"kind"` // lxc or vm
	Node         string     `json:"node,omitempty"`
	Downloadable bool       `json:"downloadable,omitempty"`
	Total        int        `json:"total"`
	Templates    []Template `json:"templates"`
}

type ListTemplates struct{ Store tools.SettingsReader }

func (ListTemplates) Spec() tools.ToolSpec {
	return tools.ToolSpec{
		Name: "proxmox_list_templates",
		Description: "List images stored on the nodes to create guests: kind lxc for LXC templates, kind vm for ISO " +
			"images. downloadable=true lists LXC templates Proxmox can download (LXC only, never for ISOs).",
		Schema: json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{` +
			`"kind":{"type":"string","enum":["lxc","vm"]},"node":{"type":"string","maxLength":64},` +
			`"downloadable":{"type":"boolean"}}}`),
		ReadOnly: true,
		Tags:     []string{"proxmox"},
	}
}

func (ListTemplates) Settings() []tools.Setting { return Settings() }

const maxTemplates = 40

func (t ListTemplates) Execute(ctx context.Context, args json.RawMessage) (tools.ToolResult, error) {
	var in struct {
		Kind         string `json:"kind"`
		Node         string `json:"node"`
		Downloadable bool   `json:"downloadable"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return tools.ToolResult{}, tools.ErrInvalidArgs
	}
	if in.Kind == "" {
		in.Kind = "lxc"
	}
	if in.Kind == "vm" {
		in.Downloadable = false // the download catalogue holds LXC templates only
	}
	c, err := newClient(t.Store)
	if err != nil {
		return tools.ToolResult{}, err
	}
	var nodes struct {
		Data []struct {
			Node   string `json:"node"`
			Status string `json:"status"`
		} `json:"data"`
	}
	if err := c.get(ctx, "/nodes", nil, &nodes); err != nil {
		return tools.ToolResult{}, err
	}
	var names []string
	for _, n := range nodes.Data {
		if n.Status == "online" && (in.Node == "" || strings.EqualFold(n.Node, in.Node)) {
			names = append(names, n.Node)
		}
	}
	if len(names) == 0 {
		return tools.ToolResult{}, tools.Failure(fmt.Sprintf("no online node named %q", in.Node))
	}
	res := TemplateResult{Kind: in.Kind, Node: in.Node, Downloadable: in.Downloadable, Templates: []Template{}}
	var all []Template
	if in.Downloadable {
		// The download catalogue is the same on every node.
		var r struct {
			Data []struct {
				Template string `json:"template"`
				Section  string `json:"section"`
			} `json:"data"`
		}
		if err := c.get(ctx, "/nodes/"+segment(names[0])+"/aplinfo", nil, &r); err != nil {
			return tools.ToolResult{}, err
		}
		for _, d := range r.Data {
			if d.Section == "system" {
				all = append(all, Template{Name: d.Template})
			}
		}
	} else {
		content := map[string]string{"lxc": "vztmpl", "vm": "iso"}[in.Kind]
		seen := map[string]bool{} // shared storage shows up on every node
		for _, n := range names {
			var st struct {
				Data []struct {
					Storage string `json:"storage"`
					Shared  int    `json:"shared"`
				} `json:"data"`
			}
			if err := c.get(ctx, "/nodes/"+segment(n)+"/storage", url.Values{"content": {content}, "enabled": {"1"}}, &st); err != nil {
				return tools.ToolResult{}, err
			}
			for _, s := range st.Data {
				if s.Shared == 1 && seen[s.Storage] {
					continue
				}
				seen[s.Storage] = true
				var r struct {
					Data []struct {
						VolID string  `json:"volid"`
						Size  float64 `json:"size"`
					} `json:"data"`
				}
				p := "/nodes/" + segment(n) + "/storage/" + segment(s.Storage) + "/content"
				if err := c.get(ctx, p, url.Values{"content": {content}}, &r); err != nil {
					return tools.ToolResult{}, err
				}
				for _, v := range r.Data {
					_, name, _ := strings.Cut(v.VolID, "/")
					all = append(all, Template{Node: n, Storage: s.Storage, Name: name, SizeMiB: round(v.Size / (1 << 20))})
				}
			}
		}
	}
	slices.SortFunc(all, func(a, b Template) int {
		return cmp.Or(strings.Compare(a.Node, b.Node), strings.Compare(a.Name, b.Name))
	})
	res.Total = len(all)
	res.Templates = append(res.Templates, all[:min(len(all), maxTemplates)]...)
	var text strings.Builder
	fmt.Fprintf(&text, "kind=%s total=%d shown=%d", res.Kind, res.Total, len(res.Templates))
	if res.Downloadable {
		text.WriteString(" (downloadable, not yet stored)")
	}
	for _, x := range res.Templates {
		fmt.Fprintf(&text, "\n%s", printable(x.Name))
		if x.Node != "" {
			fmt.Fprintf(&text, " node=%s storage=%s %.0fMiB", printable(x.Node), printable(x.Storage), x.SizeMiB)
		}
	}
	b, err := json.Marshal(res)
	if err != nil {
		return tools.ToolResult{}, err
	}
	return tools.ToolResult{Data: b, Text: text.String(), Truncated: res.Total > len(res.Templates)}, nil
}
