// Package router chooses between a deterministic tool call and the model, and
// which small fixed tool profile the model may see.
package router

import (
	"encoding/json"
	"slices"
	"strings"
	"unicode"
)

type Kind int

const (
	LLM Kind = iota
	Direct
	Deny
	Clarify
)

// Clarification topics; the agent renders them in the user's language.
const AskVMID = "vmid"

type Lang string

const (
	ES Lang = "es"
	EN Lang = "en"
)

type Decision struct {
	Kind    Kind
	Lang    Lang
	Tool    string          // Direct only
	Args    json.RawMessage // Direct only
	Tools   []string        // LLM only: profile in canonical order
	Clarify string          // Clarify only
	Reason  string          // Deny only
	// Default is set when no keyword picked the tools: a short follow-up such
	// as "ok, do it" may keep the previous turn's tools instead.
	Default bool
}

// Deny reasons.
const (
	ReasonMutation = "mutation"
	ReasonPath     = "path"
)

// ShellTools is the profile for commands on the user's machines.
var ShellTools = []string{"run_command", "proxmox_list_guests", "proxmox_list_nodes"}

// MutationTools is offered for requests to change something, when the agent
// has tools that change things after approval.
var MutationTools = []string{"proxmox_change", "run_command", "proxmox_list_guests"}

// FindTools answers where a program runs.
var FindTools = []string{"find_process", "run_command", "proxmox_list_guests"}

// Profiles are fixed sets: a stable tool block keeps the prompt prefix cached.
var profiles = []struct {
	name  string
	words []string
	tools []string
}{
	{"files", []string{
		"lee", "leer", "leeme", "fichero", "ficheros", "archivo", "archivos", "directorio", "carpeta", "workspace", "readme",
		"read", "file", "files", "directory", "folder",
	}, []string{"read_file", "list_dir"}},
	{"proxmox_tasks", []string{
		"backup", "backups", "copia", "copias", "tarea", "tareas", "task", "tasks", "fallo", "fallos", "fallido",
		"fallidos", "fallida", "fallidas", "failed", "failure", "failures", "errores", "errors", "vzdump",
	}, []string{"proxmox_list_tasks", "proxmox_list_guests", "proxmox_get"}},
	{"proxmox_detail", []string{
		"config", "configuracion", "snapshot", "snapshots", "detalle", "detalles", "details", "red", "network", "ip",
	}, []string{"proxmox_get", "proxmox_list_guests", "proxmox_list_nodes"}},
	{"proxmox_create", []string{
		"crea", "crear", "creame", "create", "nueva", "nuevo", "new", "clona", "clonar", "clone",
	}, []string{"proxmox_change", "proxmox_list_templates", "proxmox_get"}},
	{"proxmox_templates", []string{
		"imagen", "imagenes", "plantilla", "plantillas", "template", "templates", "iso", "isos", "appliance",
		"appliances", "descargar", "download",
	}, []string{"proxmox_list_templates", "proxmox_list_nodes", "proxmox_list_storage"}},
	{"find", []string{
		"proceso", "procesos", "process", "processes", "corre", "corren", "corriendo", "ejecutando", "runs",
		"busca", "buscar", "buscalo", "buscame", "encuentra", "encontrar", "find", "locate",
	}, FindTools},
	{"shell", []string{
		"ejecuta", "comando", "command",
		"shell", "ssh", "servicio", "servicios", "service", "services", "docker", "puerto", "puertos", "port", "ports",
		"log", "logs", "journal", "systemctl", "paquete", "paquetes", "package", "packages", "version", "kernel", "cron",
		"escucha", "listening", "instalado", "installed", "pods", "kubectl", "k3s", "ping", "pings", "traceroute",
		"conectividad", "connectivity", "dns", "curl", "responde", "alcanzable", "reachable",
	}, ShellTools},
	{"proxmox", []string{
		"proxmox", "pve", "lxc", "lxcs", "contenedor", "contenedores", "vm", "vms", "maquina", "maquinas", "guest", "guests",
		"container", "containers", "machine", "machines", "vmid", "nodo", "nodos", "node", "nodes", "storage", "storages",
		"almacenamiento", "disco", "discos", "disk", "disks", "espacio", "space", "libre", "free",
		"homelab", "cluster", "memoria", "memory", "ram", "cpu", "uptime",
	}, []string{"proxmox_list_guests", "proxmox_list_nodes", "proxmox_list_storage"}},
	{"clock", []string{
		"hora", "horas", "fecha", "hoy", "manana", "ayer", "medianoche", "calendario",
		"time", "date", "today", "tomorrow", "yesterday", "midnight", "clock", "hours", "oclock",
	}, []string{"get_time"}},
}

var askTime = []string{
	"que hora es", "que hora es ahora", "dime la hora", "la hora", "hora",
	"what time is it", "what time is it now", "whats the time", "what is the time", "tell me the time", "time",
}

// Normalize lowercases, removes accents and punctuation and collapses spaces.
func Normalize(s string) string {
	fold := strings.NewReplacer("á", "a", "é", "e", "í", "i", "ó", "o", "ú", "u", "ü", "u", "ñ", "n", "'", "", "’", "")
	return strings.Join(strings.FieldsFunc(fold.Replace(strings.ToLower(s)), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}), " ")
}

func Route(text string) Decision {
	d := Decision{Kind: LLM, Lang: Detect(text)}
	n := Normalize(text)
	// The whole request must match: a substring could hide another instruction.
	if slices.Contains(askTime, n) {
		d.Kind, d.Tool, d.Args = Direct, "get_time", json.RawMessage("{}")
		return d
	}
	if mutates(n) {
		d.Kind, d.Reason = Deny, ReasonMutation
		return d
	}
	words := strings.Fields(n)
	for _, tok := range strings.Fields(text) {
		if fileName.MatchString(strings.Trim(tok, `"'.,;:?!()`+"`")) {
			words = append(words, "file")
		}
	}
	for _, p := range profiles {
		if slices.ContainsFunc(words, func(w string) bool { return slices.Contains(p.words, w) }) {
			if p.name == "files" && slices.ContainsFunc(strings.Fields(text), escapes) {
				d.Kind, d.Reason = Deny, ReasonPath
				return d
			}
			d.Tools = p.tools
			break
		}
	}
	// Keywords only pick the best group. Without a match the model still gets
	// the general group and decides, unless the message is plain small talk.
	if d.Tools == nil && !smallTalk(words) {
		d.Tools, d.Default = ShellTools, true
	}
	return d
}

var chatter = []string{
	"hola", "hey", "hi", "hello", "buenas", "buenos", "dias", "tardes", "noches", "good", "morning", "evening",
	"gracias", "thanks", "thank", "you", "ok", "vale", "perfecto", "genial", "great", "adios", "bye", "que", "tal",
	"como", "estas", "how", "are", "muy", "bien", "fine", "si", "no", "yes",
}

func smallTalk(words []string) bool {
	return len(words) <= 4 && !slices.ContainsFunc(words, func(w string) bool { return !slices.Contains(chatter, w) })
}

var spanish = []string{
	"el", "la", "los", "las", "un", "una", "de", "del", "que", "es", "en", "y", "por", "para", "con", "no", "si",
	"hola", "dime", "como", "cual", "cuanto", "cuantas", "cuantos", "donde", "quien", "gracias", "lee", "lista",
	"estado", "hora", "buenos", "buenas", "tu", "mi", "explica", "ayuda",
}

var english = []string{
	"the", "a", "an", "of", "is", "are", "in", "and", "for", "with", "to", "hello", "hi", "hey", "tell", "what",
	"how", "which", "where", "who", "thanks", "read", "list", "status", "time", "you", "my", "please", "explain", "help",
}

// Detect picks the language of deterministic replies; Spanish wins ties.
// QuoteMarker starts the message a user replied to, appended by a channel
// after their own text. Routing reads only what comes before it.
const QuoteMarker = "\n\n[In reply to: «"

// Own returns the user's own words, without a quoted message.
func Own(text string) string {
	own, _, _ := strings.Cut(text, QuoteMarker)
	return own
}

func Detect(text string) Lang {
	if strings.ContainsAny(strings.ToLower(text), "ñ¿¡áéíóú") {
		return ES
	}
	es, en := 0, 0
	for _, w := range strings.Fields(Normalize(text)) {
		if slices.Contains(spanish, w) {
			es++
		}
		if slices.Contains(english, w) {
			en++
		}
	}
	if en > es {
		return EN
	}
	return ES
}
