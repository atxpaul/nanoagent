package update

import (
	"context"
	"fmt"
	"strings"
	"time"

	"nanoagent/internal/tools"
)

// Settings are entered with /set and kept in the encrypted store.
func Settings() []tools.Setting {
	return []tools.Setting{
		{Key: "github.repo", Help: "repositorio con las releases, owner/name / repository with the releases", Validate: ValidRepo},
		{Key: "github.token", Secret: true, Help: "token de GitHub de solo lectura (Contents: read), para repos privados / read-only token for private repositories", Validate: ValidToken},
	}
}

// Approval prefixes: the button carries the exact version, so an old message
// can never install something other than what it showed.
const (
	approveUpdate   = "upd:"
	approveRollback = "rb:"
)

// Command answers /version, /update and /rollback. approval, when set, is the
// action to confirm with buttons.
func (u *Updater) Command(ctx context.Context, text string) (reply, approval string, handled bool) {
	cmd, arg, _ := strings.Cut(strings.TrimSpace(text), " ")
	arg = strings.TrimSpace(arg)
	switch cmd {
	case "/version":
		return u.describe(), "", true
	case "/update":
		if !u.Enabled() {
			return "✗ " + errNotEnabled.Error(), "", true
		}
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		r, err := u.Check(ctx, arg)
		if err != nil {
			return "✗ No he podido consultar las releases: " + err.Error(), "", true
		}
		cur := u.Current()
		if r.Tag == cur {
			return "Ya estás en la última versión: " + cur, "", true
		}
		var b strings.Builder
		fmt.Fprintf(&b, "Actualizar %s → %s", orDash(cur), r.Tag)
		if !r.Published.IsZero() {
			fmt.Fprintf(&b, " (publicada el %s)", r.Published.Format("2006-01-02"))
		}
		if notes := strings.TrimSpace(r.Notes); notes != "" {
			if len(notes) > 1500 {
				notes = strings.ToValidUTF8(notes[:1500], "") + "\n…"
			}
			b.WriteString("\n\n" + notes)
		}
		b.WriteString("\n\nSe descarga, se comprueba el checksum y que acepta tu config, y reinicio. " +
			"Si no arranca, vuelvo solo a " + orDash(cur) + ".")
		return b.String(), approveUpdate + r.Tag, true
	case "/rollback":
		if !u.Enabled() {
			return "✗ " + errNotEnabled.Error(), "", true
		}
		s := u.ReadState()
		cur := u.Current()
		if s.Previous == "" || s.Previous == cur {
			return "No hay una versión anterior a la que volver. Instaladas: " + strings.Join(u.Installed(), ", "), "", true
		}
		return fmt.Sprintf("Volver de %s a %s y reiniciar.", cur, s.Previous), approveRollback + s.Previous, true
	}
	return "", "", false
}

// Apply runs a confirmed /update or /rollback. restart asks the caller to
// restart the service so the new version runs.
func (u *Updater) Apply(ctx context.Context, approval, chat string) (reply string, restart, handled bool) {
	switch {
	case strings.HasPrefix(approval, approveUpdate):
		tag := strings.TrimPrefix(approval, approveUpdate)
		ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
		defer cancel()
		v, err := u.Install(ctx, tag, chat)
		if err != nil {
			return "✗ Actualización cancelada: " + err.Error(), false, true
		}
		return "✓ " + v + " instalada. Reinicio para aplicarla; te aviso cuando esté en marcha.", true, true
	case strings.HasPrefix(approval, approveRollback):
		want := strings.TrimPrefix(approval, approveRollback)
		if s := u.ReadState(); s.Previous != want {
			return "✗ Ese botón es antiguo: la versión anterior ya no es " + want + ". Usa /rollback otra vez.", false, true
		}
		from, to, err := u.Rollback(chat)
		if err != nil {
			return "✗ Rollback cancelado: " + err.Error(), false, true
		}
		return fmt.Sprintf("↩ Vuelvo de %s a %s. Reinicio; te aviso cuando esté en marcha.", from, to), true, true
	}
	return "", false, false
}

// Cancelled answers the Cancel button.
func Cancelled(approval string) (string, bool) {
	if strings.HasPrefix(approval, approveUpdate) || strings.HasPrefix(approval, approveRollback) {
		return "Cancelado: no he cambiado nada.", true
	}
	return "", false
}

// Startup returns a message about an automatic rollback done by prestart.sh.
func (u *Updater) Startup() (text, chat string) {
	if !u.Enabled() {
		return "", ""
	}
	e, ok := u.TakeEvent()
	if !ok || e.Event != EventRolledBack {
		return "", ""
	}
	return fmt.Sprintf("⚠ La versión %s no llegó a arrancar; he vuelto a %s. Revisa el log con make logs.",
		orDash(e.Failed), orDash(u.Current())), e.Chat
}

// Confirmed is the message after an update has stayed up.
func Confirmed(version string) string {
	return "✓ Actualizado: ya funciona " + version + ". Si algo va mal, /rollback."
}

func (u *Updater) describe() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Versión en marcha: %s", orDash(u.Version))
	if !u.Enabled() {
		b.WriteString("\n(sin versiones instaladas: el servicio no usa aún el formato con /update y /rollback)")
		return b.String()
	}
	s := u.ReadState()
	if s.Previous != "" {
		fmt.Fprintf(&b, "\nAnterior (para /rollback): %s", s.Previous)
	}
	if s.Pending != "" {
		fmt.Fprintf(&b, "\nPendiente de confirmar: %s", s.Pending)
	}
	if inst := u.Installed(); len(inst) > 0 {
		fmt.Fprintf(&b, "\nInstaladas: %s", strings.Join(inst, ", "))
	}
	return b.String()
}

func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}
