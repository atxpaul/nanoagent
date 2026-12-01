package agent

import (
	"strings"

	"nanoagent/internal/router"
)

// toolLabels are what the user reads instead of an internal tool name. A
// small model names its tools when asked how it works, despite the prompt.
var toolLabels = map[router.Lang]map[string]string{
	router.ES: {
		"proxmox_list_guests": "la lista de máquinas de Proxmox", "proxmox_list_nodes": "la lista de nodos",
		"proxmox_list_storage": "el estado del almacenamiento", "proxmox_list_tasks": "el registro de tareas de Proxmox",
		"proxmox_get": "la API de Proxmox", "proxmox_list_templates": "la lista de plantillas",
		"proxmox_change": "un cambio en Proxmox", "run_command": "un comando", "find_process": "una búsqueda de procesos",
		"get_time": "el reloj", "read_file": "la lectura del fichero", "list_dir": "el listado de la carpeta",
	},
	router.EN: {
		"proxmox_list_guests": "the Proxmox guest list", "proxmox_list_nodes": "the node list",
		"proxmox_list_storage": "the storage status", "proxmox_list_tasks": "the Proxmox task log",
		"proxmox_get": "the Proxmox API", "proxmox_list_templates": "the template list",
		"proxmox_change": "a Proxmox change", "run_command": "a command", "find_process": "a process search",
		"get_time": "the clock", "read_file": "reading the file", "list_dir": "listing the folder",
	},
}

// scrub replaces internal tool names, with or without backquotes.
func (a *Agent) scrub(l router.Lang, text string) string {
	for name, label := range toolLabels[l] {
		if !strings.Contains(text, name) {
			continue
		}
		text = strings.ReplaceAll(text, "`"+name+"`", label)
		text = strings.ReplaceAll(text, name, label)
	}
	// "la función la lista de…" reads badly: drop the word before a label.
	for _, w := range []string{"la función ", "la herramienta ", "the function ", "the tool "} {
		for _, label := range toolLabels[l] {
			text = strings.ReplaceAll(text, w+label, label)
		}
	}
	return text
}
