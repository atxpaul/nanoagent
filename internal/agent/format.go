package agent

import (
	"encoding/json"
	"fmt"
	"strings"

	"nanoagent/internal/router"
	"nanoagent/internal/tools"
	"nanoagent/internal/tools/native"
	"nanoagent/internal/tools/proxmox"
	"nanoagent/internal/tools/remote"
)

type notice int

const (
	noticeUnavailable notice = iota
	noticeTimeout
	noticeCancelled
	noticeTooLarge
	noticeLimit
	noticeProtocol
	noticeDenied
	noticeToolFailed
	noticeTruncated
	noticeChangeFailed
)

var notices = map[router.Lang]map[notice]string{
	router.ES: {
		noticeUnavailable:  "El modelo local no está disponible ahora mismo. Inténtalo de nuevo en un momento.",
		noticeTimeout:      "No he terminado a tiempo, así que he parado.",
		noticeCancelled:    "Petición cancelada.",
		noticeTooLarge:     "La petición es demasiado larga para el modelo. Acórtala o divídela.",
		noticeLimit:        "He llegado al límite de pasos sin completar la respuesta.",
		noticeProtocol:     "El modelo ha devuelto una respuesta que no puedo usar.",
		noticeDenied:       "No puedo hacer eso: solo tengo permiso para consultas.",
		noticeToolFailed:   "No he podido obtener ese dato.",
		noticeTruncated:    "[Respuesta cortada: límite de longitud]",
		noticeChangeFailed: "No he podido hacer el cambio.",
	},
	router.EN: {
		noticeUnavailable:  "The local model is not available right now. Please try again shortly.",
		noticeTimeout:      "I did not finish in time, so I stopped.",
		noticeCancelled:    "Request cancelled.",
		noticeTooLarge:     "The request is too long for the model. Please shorten or split it.",
		noticeLimit:        "I reached the step limit without completing the answer.",
		noticeProtocol:     "The model returned a reply I cannot use.",
		noticeDenied:       "I cannot do that: I only have permission to read.",
		noticeToolFailed:   "I could not get that information.",
		noticeTruncated:    "[Reply cut: length limit]",
		noticeChangeFailed: "I could not make the change.",
	},
}

func say(l router.Lang, n notice) string { return notices[l][n] }

func clarify(l router.Lang, topic string) string {
	if topic == router.AskVMID {
		if l == router.EN {
			return "Which guest? Give its numeric ID, for example: status of container 101."
		}
		return "¿De qué máquina? Dime su ID numérico, por ejemplo: estado de la LXC 101."
	}
	if l == router.EN {
		return "Could you be more specific?"
	}
	return "¿Puedes concretar un poco más?"
}

var guestWords = map[router.Lang]map[string]string{
	router.ES: {"lxc": "LXC", "qemu": "VM", "running": "encendidas", "stopped": "apagadas", "": "Máquinas", "none": "Ninguna coincide.",
		"on": "encendida", "off": "apagada", "name": "nombre", "by_mem": "por RAM", "by_cpu": "por CPU", "node": "Nodos"},
	router.EN: {"lxc": "LXC", "qemu": "VM", "running": "running", "stopped": "stopped", "": "Guests", "none": "None match.",
		"on": "running", "off": "stopped", "name": "name", "by_mem": "by RAM", "by_cpu": "by CPU", "node": "Nodes"},
}

func formatGuests(l router.Lang, r tools.ToolResult) (string, bool) {
	var lr proxmox.ListResult
	if json.Unmarshal(r.Data, &lr) != nil {
		return "", false
	}
	w, f := guestWords[l], lr.Filter
	title := []string{w[f.Type]}
	if f.Type == "" {
		title[0] = w[""]
	}
	if f.Status != "" {
		title = append(title, w[f.Status])
	}
	if f.VMID != 0 {
		title = append(title, fmt.Sprint(f.VMID))
	}
	if f.Name != "" {
		title = append(title, w["name"]+" ~ "+f.Name)
	}
	if f.MinMemPct > 0 {
		title = append(title, fmt.Sprintf("RAM ≥ %.0f%%", f.MinMemPct))
	}
	if f.MinCPUPct > 0 {
		title = append(title, fmt.Sprintf("CPU ≥ %.0f%%", f.MinCPUPct))
	}
	if f.SortBy == "mem" || f.SortBy == "cpu" {
		title = append(title, w["by_"+f.SortBy])
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %d", strings.Join(title, " · "), lr.Total)
	if lr.Note != "" {
		return b.String() + "\n⚠ " + lr.Note, true
	}
	if lr.Total == 0 {
		return b.String() + "\n" + w["none"], true
	}
	for _, g := range lr.Guests {
		state := w["off"]
		if g.Status == "running" {
			state = w["on"]
		}
		fmt.Fprintf(&b, "\n• %d %s · %s · %s", g.VMID, g.Name, w[g.Type], state)
		if g.Status == "running" {
			fmt.Fprintf(&b, " · CPU %.0f%% · RAM %.0f%%", g.CPUPct, g.MemPct)
		}
	}
	if lr.Truncated {
		fmt.Fprintf(&b, "\n… (%d/%d)", lr.Shown, lr.Total)
	}
	return b.String(), true
}

func formatNodes(l router.Lang, r tools.ToolResult) (string, bool) {
	var ns []proxmox.Node
	if json.Unmarshal(r.Data, &ns) != nil {
		return "", false
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %d", guestWords[l]["node"], len(ns))
	for _, n := range ns {
		fmt.Fprintf(&b, "\n• %s · %s · CPU %.0f%% (%d) · RAM %.0f%% (%.1f/%.1f GiB) · disco %.0f%% · uptime %.0f h",
			n.Name, n.Status, n.CPUPct, n.CPUs, n.MemPct, n.MemGiB, n.MaxGiB, n.DiskPct, n.UptimeH)
	}
	out := b.String()
	if l == router.EN {
		out = strings.ReplaceAll(out, " · disco ", " · disk ")
	}
	return out, true
}

func formatStorage(l router.Lang, r tools.ToolResult) (string, bool) {
	var ss []proxmox.Storage
	if json.Unmarshal(r.Data, &ss) != nil {
		return "", false
	}
	title, free := "Almacenamiento", "libres"
	if l == router.EN {
		title, free = "Storage", "free"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %d", title, len(ss))
	for _, s := range ss {
		fmt.Fprintf(&b, "\n• %s @ %s · %.0f%% · %.1f GiB %s / %.1f GiB", s.Name, s.Node, s.UsedPct, s.FreeGiB, free, s.MaxGiB)
		if s.Status != "available" {
			fmt.Fprintf(&b, " · %s", s.Status)
		}
	}
	return b.String(), true
}

func formatTasks(l router.Lang, r tools.ToolResult) (string, bool) {
	var tr proxmox.TaskResult
	if json.Unmarshal(r.Data, &tr) != nil {
		return "", false
	}
	title, failed, none := "Tareas recientes", "fallidas", "Ninguna en el historial reciente de Proxmox."
	if l == router.EN {
		title, failed, none = "Recent tasks", "failed", "None in Proxmox's recent history."
	}
	if tr.Type == "vzdump" {
		title = map[router.Lang]string{router.ES: "Backups recientes", router.EN: "Recent backups"}[l]
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %d · %s: %d", title, tr.Total, failed, tr.Failed)
	if tr.Total == 0 {
		return b.String() + "\n" + none, true
	}
	for _, k := range tr.Tasks {
		mark := "✓"
		if k.Failed {
			mark = "✗"
		} else if k.Status == "running" {
			mark = "…"
		}
		fmt.Fprintf(&b, "\n%s %s · %s", mark, k.Started, k.Type)
		if k.ID != "" {
			fmt.Fprintf(&b, " %s", k.ID)
		}
		fmt.Fprintf(&b, " · %s", k.Node)
		if k.Failed {
			fmt.Fprintf(&b, " · %s", k.Status)
		}
	}
	if tr.Total > len(tr.Tasks) {
		fmt.Fprintf(&b, "\n… (%d/%d)", len(tr.Tasks), tr.Total)
	}
	return b.String(), true
}

func formatCommand(_ router.Lang, r tools.ToolResult) (string, bool) {
	var o remote.Output
	if json.Unmarshal(r.Data, &o) != nil {
		return "", false
	}
	out := strings.TrimRight(o.Output, "\n")
	if len(out) > 3000 {
		out = "…\n" + out[len(out)-3000:]
	} else if o.Truncated {
		out += "\n…"
	}
	if out == "" {
		out = "(sin salida / no output)"
	}
	return fmt.Sprintf("$ %s\n[%s · exit %d · %.1f s]\n%s", o.Command, o.Target, o.Exit, o.Seconds, out), true
}

func formatTemplates(l router.Lang, r tools.ToolResult) (string, bool) {
	var tr proxmox.TemplateResult
	if json.Unmarshal(r.Data, &tr) != nil {
		return "", false
	}
	titles := map[router.Lang]map[string]string{
		router.ES: {"lxc": "Plantillas LXC", "vm": "Imágenes ISO", "dl": "Plantillas LXC descargables (no instaladas)", "none": "No hay ninguna."},
		router.EN: {"lxc": "LXC templates", "vm": "ISO images", "dl": "Downloadable LXC templates (not installed)", "none": "There are none."},
	}[l]
	title := titles[tr.Kind]
	if tr.Downloadable {
		title = titles["dl"]
	}
	if tr.Node != "" {
		title += " · " + tr.Node
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %d", title, tr.Total)
	if tr.Total == 0 {
		return b.String() + "\n" + titles["none"], true
	}
	for _, t := range tr.Templates {
		fmt.Fprintf(&b, "\n• %s", t.Name)
		if t.Node != "" {
			fmt.Fprintf(&b, " · %s/%s · %.0f MiB", t.Node, t.Storage, t.SizeMiB)
		}
	}
	if tr.Total > len(tr.Templates) {
		fmt.Fprintf(&b, "\n… (%d/%d)", len(tr.Templates), tr.Total)
	}
	return b.String(), true
}

// presenters render tool data exactly, so the model only has to comment on it.
var presenters = map[string]func(router.Lang, tools.ToolResult) (string, bool){
	"proxmox_list_guests":    formatGuests,
	"proxmox_list_nodes":     formatNodes,
	"proxmox_list_storage":   formatStorage,
	"proxmox_list_tasks":     formatTasks,
	"run_command":            formatCommand,
	"proxmox_list_templates": formatTemplates,
	"find_process":           formatFind,
}

func formatFind(l router.Lang, r tools.ToolResult) (string, bool) {
	var fr remote.FindResult
	if json.Unmarshal(r.Data, &fr) != nil {
		return "", false
	}
	w := map[router.Lang][3]string{
		router.ES: {"Procesos con «%s» en %s: %d sitio(s)", "Ninguno coincide.", "procesos"},
		router.EN: {"Processes matching “%s” on %s: %d place(s)", "None match.", "processes"},
	}[l]
	var b strings.Builder
	fmt.Fprintf(&b, w[0], fr.Program, strings.Join(fr.Searched, ", "), len(fr.Hits))
	if len(fr.Hits) == 0 {
		b.WriteString("\n" + w[1])
	}
	for _, h := range fr.Hits {
		fmt.Fprintf(&b, "\n• %s · %d %s", h.Where(), h.Count, w[2])
		for _, c := range h.Commands {
			fmt.Fprintf(&b, "\n   %s", c)
		}
	}
	for _, f := range fr.Failed {
		b.WriteString("\n✗ " + f)
	}
	return b.String(), true
}

// formatDirect renders a deterministic route without calling the model.
func formatDirect(l router.Lang, tool string, r tools.ToolResult) string {
	if p, ok := presenters[tool]; ok {
		if s, ok := p(l, r); ok {
			return s
		}
	}
	if tool == "get_time" {
		var t native.TimeData
		if json.Unmarshal(r.Data, &t) == nil {
			if l == router.EN {
				return fmt.Sprintf("It is %s on %s (UTC%s).", t.Time, t.Date, t.Offset)
			}
			return fmt.Sprintf("Hora: %s, fecha: %s (UTC%s).", t.Time, t.Date, t.Offset)
		}
	}
	return r.Text
}
