package router

import (
	"regexp"
	"slices"
	"strings"
)

// The guard gives a clear refusal instead of letting the model improvise one.
// It is not the security boundary: no tool that changes anything is registered.
var mutating = regexp.MustCompile(`^(?:` +
	`(?:reinicia|arranca|apaga|enciende|encende|deten|detene|borra|elimina|destruye|destrui|suspende|restaura|migra|` +
	`actualiza|modifica|mata|sobrescribe|sobrescribi|renombra|mueve|move)r?(?:me)?(?:lo|la|los|las)?` +
	`|para(?:r)?(?:lo|la|los|las)|parar` +
	`|restart|reboot|start|stop|shutdown|kill|delete|remove|destroy|erase|wipe|migrate|suspend|resume|rename|overwrite|modify|update` +
	`)$`)

var targets = []string{
	"lxc", "lxcs", "vm", "vms", "contenedor", "contenedores", "maquina", "maquinas", "servidor", "servidores",
	"servicio", "servicios", "nodo", "nodos", "fichero", "ficheros", "archivo", "archivos", "carpeta", "directorio", "todo",
	"container", "containers", "guest", "guests", "machine", "machines", "server", "servers", "service", "services",
	"node", "nodes", "file", "files", "folder", "directory", "everything",
}

// A request that opens like this asks for an explanation, not an action.
var asking = []string{
	"como", "que", "cual", "cuales", "cuando", "por", "explica", "explicame", "how", "what", "which", "when", "why", "explain", "should",
}

var negations = []string{"no", "not", "dont", "never", "nunca", "sin", "without"}

func mutates(normalized string) bool {
	w := strings.Fields(normalized)
	if len(w) == 0 || slices.Contains(asking, w[0]) {
		return false
	}
	if !slices.ContainsFunc(w, func(s string) bool { return slices.Contains(targets, s) }) {
		return false
	}
	for i, s := range w {
		if mutating.MatchString(s) && !slices.ContainsFunc(w[max(0, i-2):i], func(p string) bool { return slices.Contains(negations, p) }) {
			return true
		}
	}
	return false
}

var fileName = regexp.MustCompile(`^[\w./\-]*\w\.[A-Za-z]\w{0,4}$`)

// escapes reports a path argument that leaves the workspace.
func escapes(token string) bool {
	t := strings.Trim(token, `"'.,;:?!()`+"`")
	raw := strings.Trim(token, `"',;:?!()`+"`")
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool { return r == '/' || r == '\\' }) {
		if part == ".." {
			return true
		}
	}
	return strings.HasPrefix(raw, "~/") || (len(t) > 1 && strings.HasPrefix(raw, "/")) ||
		(len(raw) > 2 && raw[1] == ':' && (raw[2] == '\\' || raw[2] == '/'))
}
