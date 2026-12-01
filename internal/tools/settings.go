package tools

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// Setting is a value a tool needs at run time, such as an endpoint or a token.
// Settings are entered by the operator over a channel and kept encrypted.
type Setting struct {
	Key      string // namespaced, e.g. "proxmox.endpoint"
	Secret   bool   // never shown back
	Help     string
	Validate func(string) error
}

// Configurable is implemented by tools that read settings.
type Configurable interface {
	Settings() []Setting
}

// SettingsReader is the read side of the encrypted store.
type SettingsReader interface {
	Get(key string) (string, bool)
}

// ErrNeedsApproval is returned by a tool that must not act without the
// operator's consent. The agent then asks, and runs ExecuteApproved only if
// the operator agrees to exactly what was shown.
var ErrNeedsApproval = errors.New("needs the operator's approval")

// Approvable is implemented by tools that can ask for approval.
type Approvable interface {
	ExecuteApproved(ctx context.Context, args json.RawMessage) (ToolResult, error)
	// Describe returns where the action runs and what it does, as shown to the operator.
	Describe(args json.RawMessage) (target, action string)
}

// Timeouter lets a tool need more than the default tool timeout.
type Timeouter interface {
	Timeout() time.Duration
}
