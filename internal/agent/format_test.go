package agent

import (
	"encoding/json"
	"strings"
	"testing"

	"nanoagent/internal/router"
	"nanoagent/internal/tools"
	"nanoagent/internal/tools/proxmox"
)

func TestFormatGuests(t *testing.T) {
	b, _ := json.Marshal(proxmox.ListResult{Total: 2, Shown: 2,
		Filter: proxmox.ListFilter{Type: "lxc", Status: "running", MinMemPct: 60, SortBy: "mem"},
		Guests: []proxmox.Guest{
			{VMID: 102, Name: "birch", Type: "lxc", Status: "running", CPUPct: 50, MemPct: 97},
			{VMID: 101, Name: "alder", Type: "lxc", Status: "running", CPUPct: 3, MemPct: 61},
		}})
	es := formatDirect(router.ES, "proxmox_list_guests", tools.ToolResult{Data: b})
	for _, want := range []string{"LXC · encendidas · RAM ≥ 60% · por RAM: 2", "• 102 birch · LXC · encendida", "RAM 97%"} {
		if !strings.Contains(es, want) {
			t.Errorf("missing %q in\n%s", want, es)
		}
	}
	b, _ = json.Marshal(proxmox.ListResult{Filter: proxmox.ListFilter{Status: "stopped"}, Guests: []proxmox.Guest{}})
	if en := formatDirect(router.EN, "proxmox_list_guests", tools.ToolResult{Data: b}); en != "Guests · stopped: 0\nNone match." {
		t.Fatal(en)
	}
	b, _ = json.Marshal([]proxmox.Node{{Name: "pve", Status: "online", CPUPct: 12, CPUs: 12, MemPct: 50, MemGiB: 16, MaxGiB: 32, DiskPct: 40, UptimeH: 100}})
	if s := formatDirect(router.EN, "proxmox_list_nodes", tools.ToolResult{Data: b}); !strings.Contains(s, "• pve · online · CPU 12% (12)") || !strings.Contains(s, "disk 40%") {
		t.Fatal(s)
	}
}
