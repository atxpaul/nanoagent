package remote

import (
	"slices"
	"strings"
)

// ReadOnly reports whether a shell command is a recognized query that can run
// without approval. It is deliberately conservative: anything it cannot parse
// with certainty, or does not know, needs approval. It is a convenience, not a
// sandbox: approval is the safety mechanism, and the classifier only decides
// when to ask.
func ReadOnly(cmd string) bool {
	if strings.ContainsAny(cmd, "`\n\r\x00") || strings.Contains(cmd, "$(") || strings.Contains(cmd, "${") {
		return false
	}
	segments, ok := split(cmd)
	if !ok || len(segments) == 0 {
		return false
	}
	for _, words := range segments {
		if !safeCommand(words) {
			return false
		}
	}
	return true
}

// split tokenizes a command line into pipeline segments, honouring quotes. It
// accepts the separators | && || ; and the harmless redirections 2>&1 and
// 2>/dev/null; any other redirection or background job fails the parse.
func split(cmd string) ([][]string, bool) {
	var segs [][]string
	var words []string
	var cur strings.Builder
	inWord := false
	flush := func() {
		if inWord {
			words = append(words, cur.String())
			cur.Reset()
			inWord = false
		}
	}
	endSeg := func() bool {
		flush()
		if len(words) == 0 {
			return false
		}
		segs = append(segs, words)
		words = nil
		return true
	}
	r := []rune(cmd)
	for i := 0; i < len(r); i++ {
		c := r[i]
		switch {
		case c == '\'':
			j := slices.Index(r[i+1:], '\'')
			if j < 0 {
				return nil, false
			}
			cur.WriteString(string(r[i+1 : i+1+j]))
			inWord, i = true, i+1+j
		case c == '"':
			j := i + 1
			for ; j < len(r) && r[j] != '"'; j++ {
				if r[j] == '\\' || r[j] == '$' {
					return nil, false // expansion inside double quotes
				}
			}
			if j >= len(r) {
				return nil, false
			}
			cur.WriteString(string(r[i+1 : j]))
			inWord, i = true, j
		case c == ' ' || c == '\t':
			flush()
		case c == '|' || c == ';':
			if i+1 < len(r) && r[i+1] == '|' {
				i++
			}
			if !endSeg() {
				return nil, false
			}
		case c == '&':
			if i+1 < len(r) && r[i+1] == '&' {
				i++
				if !endSeg() {
					return nil, false
				}
				continue
			}
			return nil, false // background job
		case c == '>' || c == '<':
			rest := string(r[i:])
			prev := cur.String()
			if prev == "2" && (strings.HasPrefix(rest, ">&1") || strings.HasPrefix(rest, ">/dev/null")) {
				cur.Reset()
				inWord = false
				if strings.HasPrefix(rest, ">&1") {
					i += 2
				} else {
					i += len(">/dev/null") - 1
				}
				continue
			}
			return nil, false
		case c == '$' || c == '\\' || c == '(' || c == ')' || c == '{' || c == '}':
			return nil, false
		default:
			cur.WriteRune(c)
			inWord = true
		}
	}
	if !endSeg() {
		return nil, false
	}
	return segs, true
}

var plain = []string{
	"ps", "pgrep", "pidof", "df", "du", "free", "uptime", "cat", "head", "tail", "grep", "egrep", "zgrep", "ls",
	"stat", "file", "wc", "sort", "uniq", "cut", "tr", "echo", "printf", "date", "hostname", "uname", "id", "whoami",
	"w", "who", "last", "lsblk", "blkid", "findmnt", "ss", "netstat", "dig", "nslookup", "host", "dmesg", "lscpu",
	"lsusb", "lspci", "sensors", "which", "pveversion", "nproc", "vmstat", "iostat", "mpstat", "column", "basename",
	"dirname", "realpath", "readlink", "md5sum", "sha256sum", "true", "test",
}

// subcommands lists the read-only subcommands of tools that also modify.
var subcommands = map[string][]string{
	"systemctl":  {"status", "is-active", "is-enabled", "is-failed", "list-units", "list-timers", "list-unit-files", "show", "cat"},
	"pct":        {"list", "status", "config", "df", "pending", "listsnapshot", "exec"},
	"qm":         {"list", "status", "config", "pending", "listsnapshot", "guest"},
	"docker":     {"ps", "images", "logs", "inspect", "version", "info", "top", "port"},
	"kubectl":    {"get", "describe", "logs", "top", "version", "cluster-info", "explain"},
	"crictl":     {"ps", "pods", "images", "logs", "inspect", "stats"},
	"zpool":      {"status", "list", "iostat"},
	"zfs":        {"list", "get"},
	"ip":         {"a", "addr", "address", "r", "route", "l", "link", "n", "neigh", "-br", "-brief", "-c", "-4", "-6", "-s"},
	"apt":        {"list", "show", "policy"},
	"dpkg":       {"-l", "-s", "-L", "--list", "--status"},
	"pvesh":      {"get", "ls"},
	"journalctl": nil, // read-only except for a few flags, checked below
	"ping":       nil, // allowed only with a count, checked below
	"find":       nil, // allowed without actions, checked below
	"awk":        nil, // allowed without system() or redirection, checked below
	"top":        nil, // batch mode only, checked below
}

// Reading these, even read-only, should be a conscious decision.
var sensitive = []string{"shadow", "gshadow", "id_rsa", "id_ed25519", "id_ecdsa", ".ssh/", "/etc/pve/priv", "private", ".key", "token", "secret", "passw"}

func safeCommand(w []string) bool {
	for len(w) > 0 && (w[0] == "sudo" || w[0] == "timeout" && len(w) > 1) {
		if w[0] == "timeout" {
			w = w[2:]
		} else {
			return false // privilege changes always need approval
		}
	}
	if len(w) == 0 {
		return false
	}
	for _, a := range w[1:] {
		low := strings.ToLower(a)
		if slices.ContainsFunc(sensitive, func(s string) bool { return strings.Contains(low, s) }) {
			return false
		}
	}
	name, args := w[0], w[1:]
	if slices.Contains(plain, name) {
		return !(name == "date" && slices.ContainsFunc(args, func(a string) bool { return a == "-s" || strings.HasPrefix(a, "--set") }))
	}
	subs, known := subcommands[name]
	if !known {
		return false
	}
	switch name {
	case "journalctl":
		return !slices.ContainsFunc(args, func(a string) bool {
			return strings.HasPrefix(a, "--vacuum") || strings.HasPrefix(a, "--rotate") || strings.HasPrefix(a, "--flush")
		})
	case "ping":
		return slices.Contains(args, "-c")
	case "find":
		return !slices.ContainsFunc(args, func(a string) bool {
			return slices.Contains([]string{"-delete", "-exec", "-execdir", "-ok", "-okdir", "-fprint", "-fprintf", "-fls"}, a)
		})
	case "awk":
		return !slices.ContainsFunc(args, func(a string) bool {
			return strings.Contains(a, "system") || strings.Contains(a, "getline") || strings.ContainsAny(a, ">|")
		})
	case "top":
		return slices.Contains(args, "-b")
	}
	if len(args) == 0 {
		return name == "ip" || name == "zpool" || name == "zfs"
	}
	sub := args[0]
	if name == "ip" {
		// ip [opts] object [show|list]: anything else (add, del, set, flush) modifies.
		for _, a := range args {
			if slices.Contains([]string{"add", "del", "delete", "set", "flush", "change", "replace", "append", "save", "restore"}, a) {
				return false
			}
		}
		return slices.Contains(subs, sub)
	}
	if !slices.Contains(subs, sub) {
		return false
	}
	if name == "pct" && sub == "exec" {
		// pct exec ID -- command: read-only when the inner command is.
		return len(w) >= 5 && w[3] == "--" && safeCommand(w[4:])
	}
	if name == "qm" && sub == "guest" {
		return false // guest exec runs commands inside the VM
	}
	return true
}
