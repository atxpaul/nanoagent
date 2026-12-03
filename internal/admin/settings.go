// Package admin handles operator commands that change tool settings. These
// commands are processed before the agent: their text never reaches the model,
// the session history or the logs.
package admin

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"

	"nanoagent/internal/tools"
)

type Store interface {
	Get(key string) (string, bool)
	Set(key, value string) error
	Delete(key string) error
}

// Check tests one integration end to end and describes each step.
type Check func(ctx context.Context) string

// Command is an extra operator command, such as /sshkey. It receives the text
// after the command name.
type Command func(ctx context.Context, args string) string

type Settings struct {
	store    Store // nil when no encrypted store is configured
	known    []tools.Setting
	checks   map[string]Check
	commands map[string]Command
}

func New(store Store, known []tools.Setting, checks map[string]Check, commands map[string]Command) *Settings {
	var uniq []tools.Setting
	for _, s := range known {
		if !slices.ContainsFunc(uniq, func(u tools.Setting) bool { return u.Key == s.Key }) {
			uniq = append(uniq, s)
		}
	}
	slices.SortFunc(uniq, func(a, b tools.Setting) int { return strings.Compare(a.Key, b.Key) })
	return &Settings{store, uniq, checks, commands}
}

// Result tells the channel what to answer and whether to delete the message,
// which may contain a secret.
type Result struct {
	Reply   string
	Delete  bool
	Handled bool
	// Ephemeral asks the channel to delete the answer after a short while.
	Ephemeral bool
	// Key and Outcome describe a settings change for the log; never the value.
	Key     string
	Outcome string
}

func (s *Settings) Handle(ctx context.Context, text string) Result {
	cmd, rest, _ := strings.Cut(strings.TrimSpace(text), " ")
	switch cmd {
	case "/set":
		return s.set(rest)
	case "/unset":
		return s.unset(strings.TrimSpace(rest))
	case "/config":
		return Result{Reply: s.list(false), Handled: true}
	case "/showconfig":
		return Result{Reply: s.list(true), Handled: true, Ephemeral: true, Outcome: "shown"}
	case "/check":
		return Result{Reply: s.check(ctx), Handled: true}
	}
	if c, ok := s.commands[cmd]; ok {
		return Result{Reply: c(ctx, strings.TrimSpace(rest)), Handled: true}
	}
	return Result{}
}

func (s *Settings) check(ctx context.Context) string {
	if len(s.checks) == 0 {
		return "Nada que comprobar / Nothing to check."
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var b strings.Builder
	for _, name := range slices.Sorted(maps.Keys(s.checks)) {
		fmt.Fprintf(&b, "%s:\n%s\n", name, s.checks[name](ctx))
	}
	return strings.TrimSpace(b.String())
}

func (s *Settings) find(key string) (tools.Setting, bool) {
	i := slices.IndexFunc(s.known, func(t tools.Setting) bool { return t.Key == key })
	if i < 0 {
		return tools.Setting{}, false
	}
	return s.known[i], true
}

func (s *Settings) set(rest string) Result {
	// Delete whatever happens: the message may hold a secret even if invalid.
	r := Result{Delete: true, Handled: true}
	if s.store == nil {
		r.Reply, r.Outcome = "No hay almacén cifrado configurado / No encrypted store is configured.", "no_store"
		return r
	}
	// Copy and paste can bring invisible characters along; they never belong
	// in a setting.
	rest = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, rest))
	// Any space or a new line ends the key, so multi-line values work.
	// "key value", "key = value" and "key=value" all work.
	key, value := rest, ""
	if i := strings.IndexFunc(rest, unicode.IsSpace); i >= 0 {
		key, value = rest[:i], strings.TrimSpace(rest[i:])
	}
	if k, v, ok := strings.Cut(key, "="); ok {
		key, value = k, strings.TrimSpace(v+" "+value)
	} else if strings.HasPrefix(value, "=") {
		value = strings.TrimSpace(value[1:])
	}
	value = unquote(value)
	st, ok := s.find(key)
	if ok {
		r.Key = key // only declared names reach the log
	}
	switch {
	case !ok:
		r.Reply, r.Outcome = "✗ Clave desconocida, no guardado / Unknown key, not saved. /config", "unknown_key"
	case value == "":
		r.Reply, r.Outcome = "✗ Falta el valor / Missing value: /set "+key+" <valor>", "missing_value"
	case st.Validate != nil && st.Validate(value) != nil:
		r.Reply = fmt.Sprintf("✗ Valor no válido, no guardado / Invalid value, not saved (%s): %v\n%s",
			key, st.Validate(value), explain(value, st.Secret))
		r.Outcome = "invalid_value"
	default:
		if err := s.store.Set(key, value); err != nil {
			r.Reply, r.Outcome = "✗ No he podido guardarlo / Could not save it.", "save_failed"
		} else {
			r.Reply, r.Outcome = "✓ Guardado / Saved: "+key+" = "+preview(value, st.Secret), "saved"
		}
	}
	return r
}

// unquote drops quotes or backquotes around the whole value.
func unquote(v string) string {
	for _, q := range [][2]string{{"`", "`"}, {`"`, `"`}, {"'", "'"}, {"“", "”"}, {"«", "»"}} {
		if strings.HasPrefix(v, q[0]) && strings.HasSuffix(v, q[1]) && len(v) > len(q[0])+len(q[1]) {
			return strings.TrimSpace(v[len(q[0]) : len(v)-len(q[1])])
		}
	}
	return v
}

// explain tells what was received, so a rejected value can be corrected.
// A secret is never shown: only its length and the characters that look out
// of place, by position.
func explain(v string, secret bool) string {
	if !secret {
		if len(v) > 120 {
			v = v[:120] + "…"
		}
		return fmt.Sprintf("Recibido / Received: %q", v)
	}
	var odd []string
	for i, r := range []rune(v) {
		if !(r < 128 && (unicode.IsLetter(r) || unicode.IsDigit(r))) && !strings.ContainsRune("-_.", r) {
			odd = append(odd, fmt.Sprintf("%U en la posición / at %d", r, i+1))
		}
		if len(odd) == 5 {
			break
		}
	}
	msg := fmt.Sprintf("Recibidos / Received: %d caracteres / chars", len([]rune(v)))
	if len(odd) > 0 {
		msg += "; caracteres raros / odd characters: " + strings.Join(odd, ", ")
	}
	return msg
}

// preview lets the operator check what was stored: secrets show only their
// ends, and short ones nothing.
func preview(v string, secret bool) string {
	if strings.Contains(v, "\n") {
		return fmt.Sprintf("(%d chars, %d lines)", len(v), strings.Count(v, "\n")+1)
	}
	if !secret {
		return v
	}
	if len(v) < 12 {
		return fmt.Sprintf("•••••• (%d chars)", len(v))
	}
	return fmt.Sprintf("%s…%s (%d chars)", v[:3], v[len(v)-3:], len(v))
}

func (s *Settings) unset(key string) Result {
	r := Result{Handled: true}
	if s.store == nil {
		r.Reply = "No hay almacén cifrado configurado / No encrypted store is configured."
		return r
	}
	if _, ok := s.find(key); !ok {
		r.Reply = "Clave desconocida / Unknown key. /config"
		return r
	}
	r.Key = key
	if err := s.store.Delete(key); err != nil {
		r.Reply, r.Outcome = "No he podido borrarlo / Could not delete it.", "delete_failed"
		return r
	}
	r.Reply, r.Outcome = "Borrado / Deleted: "+key, "deleted"
	return r
}

// list shows the settings. With reveal, secrets are shown in full; the
// channel deletes that answer after a short while.
func (s *Settings) list(reveal bool) string {
	if len(s.known) == 0 {
		return "Ninguna herramienta necesita ajustes / No tool needs settings."
	}
	var b strings.Builder
	b.WriteString("/set <clave> <valor>   /unset <clave>\n")
	for _, st := range s.known {
		state := "—"
		if s.store != nil {
			if v, ok := s.store.Get(st.Key); ok {
				state = "••••••"
				if !st.Secret || reveal {
					state = v
					if !reveal && (len(state) > 60 || strings.Contains(state, "\n")) {
						state = "(" + fmt.Sprint(len(v)) + " chars)"
					}
				}
			}
		}
		fmt.Fprintf(&b, "\n%s = %s\n   %s", st.Key, state, st.Help)
	}
	return b.String()
}
