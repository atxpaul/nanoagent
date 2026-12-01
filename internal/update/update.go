// Package update installs released builds of the agent and goes back to the
// previous one, without root.
//
// Layout, inside the service's state directory:
//
//	releases/<version>/nanoagent   one directory per installed version
//	current -> releases/<version>  what systemd starts
//	update.state                   key=value lines, shared with prestart.sh
//
// A new version starts as pending. deploy/prestart.sh runs before every start
// and, if a pending version has failed to come up three times, points current
// back to the previous one. Once the agent has run for a while, Confirm clears
// the pending mark.
package update

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	keep       = 3 // installed versions kept, besides those still referenced
	stateFile  = "update.state"
	releaseDir = "releases"
	binName    = "nanoagent"
)

// Event names written to the state for the next start to announce.
const (
	EventRolledBack = "rolled_back" // written by prestart.sh
)

var versionRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,63}$`)

// Updater manages the versions in Root.
type Updater struct {
	Root    string // state directory, e.g. /var/lib/nanoagent
	Version string // version of the running binary
	Config  string // config file passed to the new binary for validation
	GitHub  *GitHub
	// Validate checks a downloaded binary before it is activated. Nil uses
	// validateBinary, which runs it against the current config.
	Validate func(ctx context.Context, bin string) error
	Now      func() time.Time

	mu sync.Mutex // one install or rollback at a time
}

// Enabled reports whether the service runs from the versioned layout.
func (u *Updater) Enabled() bool {
	if u == nil || u.Root == "" {
		return false
	}
	_, err := os.Readlink(filepath.Join(u.Root, "current"))
	return err == nil
}

// Current is the version current points to.
func (u *Updater) Current() string {
	t, err := os.Readlink(filepath.Join(u.Root, "current"))
	if err != nil {
		return ""
	}
	return filepath.Base(t)
}

// State is the content of update.state.
type State struct {
	Previous string // version to go back to
	Pending  string // version not yet confirmed healthy
	Attempts int    // starts of Pending so far, counted by prestart.sh
	Event    string // something to announce on the next start
	Failed   string // version that failed, for EventRolledBack
	Chat     string // where to announce
}

func (u *Updater) path(parts ...string) string {
	return filepath.Join(append([]string{u.Root}, parts...)...)
}

// ReadState never fails: a missing or damaged file is an empty state.
func (u *Updater) ReadState() State {
	b, err := os.ReadFile(u.path(stateFile))
	if err != nil {
		return State{}
	}
	var s State
	for _, l := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(l), "=")
		if !ok {
			continue
		}
		switch k {
		case "previous":
			s.Previous = clean(v)
		case "pending":
			s.Pending = clean(v)
		case "attempts":
			s.Attempts, _ = strconv.Atoi(v)
		case "event":
			s.Event = clean(v)
		case "failed":
			s.Failed = clean(v)
		case "chat":
			if _, err := strconv.ParseInt(v, 10, 64); err == nil {
				s.Chat = v
			}
		}
	}
	return s
}

// clean drops values that are not version-like: the file is also written by
// a shell script.
func clean(v string) string {
	if versionRe.MatchString(v) {
		return v
	}
	return ""
}

// WriteState replaces the file atomically.
func (u *Updater) WriteState(s State) error {
	text := fmt.Sprintf("previous=%s\npending=%s\nattempts=%d\nevent=%s\nfailed=%s\nchat=%s\n",
		s.Previous, s.Pending, s.Attempts, s.Event, s.Failed, s.Chat)
	tmp := u.path(stateFile + ".tmp")
	if err := os.WriteFile(tmp, []byte(text), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, u.path(stateFile))
}

// Installed lists the versions on disk, newest first.
func (u *Updater) Installed() []string {
	es, err := os.ReadDir(u.path(releaseDir))
	if err != nil {
		return nil
	}
	type v struct {
		name string
		at   time.Time
	}
	var vs []v
	for _, e := range es {
		if !e.IsDir() || !versionRe.MatchString(e.Name()) {
			continue
		}
		if _, err := os.Stat(u.path(releaseDir, e.Name(), binName)); err != nil {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		vs = append(vs, v{e.Name(), info.ModTime()})
	}
	sort.Slice(vs, func(i, j int) bool { return vs[i].at.After(vs[j].at) })
	out := make([]string, len(vs))
	for i, x := range vs {
		out[i] = x.name
	}
	return out
}

// switchTo points current at version, atomically.
func (u *Updater) switchTo(version string) error {
	tmp := u.path("current.tmp")
	_ = os.Remove(tmp)
	if err := os.Symlink(filepath.Join(releaseDir, version), tmp); err != nil {
		return err
	}
	return os.Rename(tmp, u.path("current"))
}

// Release describes what an install would bring.
type Release struct {
	Tag, Name, Notes, URL string
	Published             time.Time
}

// Check returns the release to install: tag, or the latest when empty.
func (u *Updater) Check(ctx context.Context, tag string) (Release, error) {
	if u.GitHub == nil {
		return Release{}, errors.New("no GitHub repository configured")
	}
	r, err := u.GitHub.release(ctx, tag)
	if err != nil {
		return Release{}, err
	}
	return Release{Tag: r.Tag, Name: r.Name, Notes: r.Body, URL: r.HTMLURL, Published: r.Published}, nil
}

// Install downloads tag, checks it and makes it current, pending. The caller
// restarts the service afterwards. chat is where to announce the result.
func (u *Updater) Install(ctx context.Context, tag, chat string) (string, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.Enabled() {
		return "", errNotEnabled
	}
	if u.GitHub == nil {
		return "", errors.New("no GitHub repository configured")
	}
	r, err := u.GitHub.release(ctx, tag)
	if err != nil {
		return "", err
	}
	if !versionRe.MatchString(r.Tag) {
		return "", fmt.Errorf("release tag %q is not usable as a version", r.Tag)
	}
	cur := u.Current()
	if r.Tag == cur {
		return "", fmt.Errorf("%s is already installed", r.Tag)
	}
	bin, err := u.GitHub.download(ctx, r)
	if err != nil {
		return "", err
	}
	dir := u.path(releaseDir, r.Tag)
	tmp := dir + ".tmp"
	_ = os.RemoveAll(tmp)
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	if err := os.WriteFile(filepath.Join(tmp, binName), bin, 0o755); err != nil {
		return "", err
	}
	validate := u.Validate
	if validate == nil {
		validate = u.validateBinary
	}
	if err := validate(ctx, filepath.Join(tmp, binName)); err != nil {
		return "", fmt.Errorf("the new version failed its check, nothing changed: %w", err)
	}
	_ = os.RemoveAll(dir) // a failed earlier attempt of the same tag
	if err := os.Rename(tmp, dir); err != nil {
		return "", err
	}
	if err := u.activate(r.Tag, cur, chat); err != nil {
		return "", err
	}
	u.prune()
	return r.Tag, nil
}

// Rollback makes the previous version current, pending like any change.
func (u *Updater) Rollback(chat string) (from, to string, err error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.Enabled() {
		return "", "", errNotEnabled
	}
	s := u.ReadState()
	from, to = u.Current(), s.Previous
	if to == "" || to == from {
		return from, "", errors.New("there is no previous version to go back to")
	}
	if _, err := os.Stat(u.path(releaseDir, to, binName)); err != nil {
		return from, "", fmt.Errorf("version %s is no longer installed", to)
	}
	return from, to, u.activate(to, from, chat)
}

func (u *Updater) activate(version, previous, chat string) error {
	s := u.ReadState()
	if chat == "" {
		chat = s.Chat
	}
	// The state goes first: if the switch fails, prestart.sh finds nothing
	// pending that is not current, and a restart keeps the old version.
	if err := u.WriteState(State{Previous: previous, Pending: version, Chat: chat}); err != nil {
		return err
	}
	return u.switchTo(version)
}

// prune removes old versions, never current, previous or pending ones.
func (u *Updater) prune() {
	s := u.ReadState()
	var kept []string
	for _, v := range []string{u.Current(), s.Previous, s.Pending} {
		if v != "" && !slices.Contains(kept, v) {
			kept = append(kept, v)
		}
	}
	for _, v := range u.Installed() { // newest first
		switch {
		case slices.Contains(kept, v):
		case len(kept) < keep:
			kept = append(kept, v)
		default:
			_ = os.RemoveAll(u.path(releaseDir, v))
		}
	}
}

// Confirm marks the running version as good. It returns the version to
// announce, if this start completed an update.
func (u *Updater) Confirm() (version, chat string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	s := u.ReadState()
	cur := u.Current()
	if s.Pending == "" || s.Pending != cur {
		return "", ""
	}
	s.Pending, s.Attempts = "", 0
	if err := u.WriteState(s); err != nil {
		return "", ""
	}
	return cur, s.Chat
}

// TakeEvent returns and clears an event left for this start, such as an
// automatic rollback.
func (u *Updater) TakeEvent() (State, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	s := u.ReadState()
	if s.Event == "" {
		return s, false
	}
	e := s
	s.Event, s.Failed = "", ""
	_ = u.WriteState(s)
	return e, true
}

var errNotEnabled = errors.New("the service does not run from the versioned layout; deploy once with make deploy")

// validateBinary runs the new binary against the current config: it must
// start, read the config and list its tools.
func (u *Updater) validateBinary(ctx context.Context, bin string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	args := []string{"tools", "list"}
	if u.Config != "" {
		args = append(args, "--config", u.Config)
	}
	out, err := exec.CommandContext(ctx, bin, args...).CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return fmt.Errorf("%v: %s", err, msg)
	}
	return nil
}
