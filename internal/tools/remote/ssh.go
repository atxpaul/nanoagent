// Package remote runs shell commands on the operator's machines over SSH.
// Recognized queries run directly; anything else needs explicit approval.
package remote

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"nanoagent/internal/tools"
)

const (
	keyPrivate = "ssh.private_key" // managed here, never settable or shown
	keyKnown   = "ssh.known_hosts" // managed by /trust
	keyTargets = "ssh.targets"
	maxOutput  = 16 << 10
)

// Store is the encrypted settings store; this package also writes to it.
type Store interface {
	Get(key string) (string, bool)
	Set(key, value string) error
}

// Target is a machine the agent may reach.
type Target struct {
	Name, User, Host string
	Port             int
}

var targetRe = regexp.MustCompile(`^([a-z0-9][a-z0-9-]{0,31})=([a-z_][a-z0-9_.-]{0,31})@([A-Za-z0-9.-]+)(?::(\d{1,5}))?$`)

// ParseTargets reads "name=user@host[:port]" entries separated by commas,
// spaces or new lines.
func ParseTargets(s string) ([]Target, error) {
	var out []Target
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' }) {
		m := targetRe.FindStringSubmatch(strings.TrimSpace(f))
		if m == nil {
			return nil, fmt.Errorf("%q: use name=user@host or name=user@host:port", f)
		}
		port := 22
		if m[4] != "" {
			p, err := strconv.Atoi(m[4])
			if err != nil || p < 1 || p > 65535 {
				return nil, fmt.Errorf("%q: invalid port", f)
			}
			port = p
		}
		if slices.ContainsFunc(out, func(t Target) bool { return t.Name == m[1] }) {
			return nil, fmt.Errorf("%q: duplicate name", m[1])
		}
		out = append(out, Target{m[1], m[2], m[3], port})
	}
	if len(out) == 0 {
		return nil, errors.New("no targets")
	}
	return out, nil
}

func Settings() []tools.Setting {
	return []tools.Setting{{
		Key:  keyTargets,
		Help: "machines for commands: name=user@host[:port], comma separated (e.g. node1=root@10.0.0.10)",
		Validate: func(s string) error {
			_, err := ParseTargets(s)
			return err
		},
	}}
}

// Client holds the key pair and remembers host keys seen but not yet trusted.
type Client struct {
	Store Store

	mu      sync.Mutex
	pending map[string]pendingKey // target name -> last unknown host key
}

type pendingKey struct {
	key  ssh.PublicKey
	seen time.Time
}

func (c *Client) signer() (ssh.Signer, error) {
	if pemText, ok := c.Store.Get(keyPrivate); ok {
		return ssh.ParsePrivateKey([]byte(pemText))
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	block, err := ssh.MarshalPrivateKey(priv, "nanoagent")
	if err != nil {
		return nil, err
	}
	if err := c.Store.Set(keyPrivate, string(pem.EncodeToMemory(block))); err != nil {
		return nil, err
	}
	return ssh.NewSignerFromKey(priv)
}

// PublicKey returns the authorized_keys line to install on each target.
func (c *Client) PublicKey() (string, error) {
	s, err := c.signer()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(s.PublicKey()))) + " nanoagent", nil
}

func (c *Client) target(name string) (Target, error) {
	if name == Local {
		return Target{Name: Local}, nil
	}
	v, _ := c.Store.Get(keyTargets)
	if v == "" {
		return Target{}, tools.Failure("target is where the command runs, not what it checks: use local. Other machines need /set ssh.targets name=user@host,...")
	}
	ts, err := ParseTargets(v)
	if err != nil {
		return Target{}, tools.Failure("ssh.targets is invalid")
	}
	i := slices.IndexFunc(ts, func(t Target) bool { return t.Name == name })
	if i < 0 {
		names := make([]string, len(ts))
		for j, t := range ts {
			names[j] = t.Name
		}
		return Target{}, tools.Failure("unknown machine " + strconv.Quote(name) + "; target is where the command runs, not what it checks. Known: local, " + strings.Join(names, ", "))
	}
	return ts[i], nil
}

// Targets lists the configured machine names, for the tool description.
func (c *Client) Targets() []string {
	v, _ := c.Store.Get(keyTargets)
	ts, _ := ParseTargets(v)
	out := []string{Local}
	for _, t := range ts {
		out = append(out, t.Name)
	}
	return out
}

func (c *Client) known(name string) []string {
	v, _ := c.Store.Get(keyKnown)
	var out []string
	for _, l := range strings.Split(v, "\n") {
		if f := strings.Fields(l); len(f) == 2 && f[0] == name {
			out = append(out, f[1])
		}
	}
	return out
}

// hostKey accepts only keys trusted with /trust and remembers unknown ones.
func (c *Client) hostKey(name string) ssh.HostKeyCallback {
	return func(_ string, _ net.Addr, key ssh.PublicKey) error {
		fp := ssh.FingerprintSHA256(key)
		if slices.Contains(c.known(name), fp) {
			return nil
		}
		c.mu.Lock()
		if c.pending == nil {
			c.pending = map[string]pendingKey{}
		}
		c.pending[name] = pendingKey{key, time.Now()}
		c.mu.Unlock()
		return &unknownHost{name, fp}
	}
}

type unknownHost struct{ name, fp string }

func (e *unknownHost) Error() string { return "unknown host key" }

// Trust records the host key last offered by name, if seen in the last ten
// minutes. The operator must have compared the fingerprint shown.
func (c *Client) Trust(name string) (string, error) {
	c.mu.Lock()
	p, ok := c.pending[name]
	c.mu.Unlock()
	if !ok || time.Since(p.seen) > 10*time.Minute {
		return "", errors.New("no recent unknown key for that machine: run /check first")
	}
	fp := ssh.FingerprintSHA256(p.key)
	v, _ := c.Store.Get(keyKnown)
	lines := slices.DeleteFunc(strings.Split(v, "\n"), func(l string) bool { return strings.HasPrefix(l, name+" ") || l == "" })
	if err := c.Store.Set(keyKnown, strings.Join(append(lines, name+" "+fp), "\n")); err != nil {
		return "", err
	}
	c.mu.Lock()
	delete(c.pending, name)
	c.mu.Unlock()
	return fp, nil
}

// Output is the result of one command.
type Output struct {
	Target    string  `json:"target"`
	Command   string  `json:"command"`
	Exit      int     `json:"exit"`
	Output    string  `json:"output"`
	Truncated bool    `json:"truncated,omitempty"`
	Seconds   float64 `json:"seconds"`
}

type capped struct {
	buf bytes.Buffer
	cut bool
}

func (w *capped) Write(p []byte) (int, error) {
	if room := maxOutput - w.buf.Len(); room < len(p) {
		w.buf.Write(p[:max(room, 0)])
		w.cut = true
	} else {
		w.buf.Write(p)
	}
	return len(p), nil
}

// Run executes cmd on the named target, bounded by ctx.
func (c *Client) Run(ctx context.Context, name, cmd string) (Output, error) {
	t, err := c.target(name)
	if err != nil {
		return Output{}, err
	}
	if t.Name == Local {
		return runLocal(ctx, cmd)
	}
	signer, err := c.signer()
	if err != nil {
		return Output{}, tools.Failure("SSH key unavailable")
	}
	cfg := &ssh.ClientConfig{
		User: t.User, Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: c.hostKey(t.Name), Timeout: 8 * time.Second,
	}
	start := time.Now()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(t.Host, strconv.Itoa(t.Port)))
	if err != nil {
		if ctx.Err() != nil {
			return Output{}, ctx.Err()
		}
		return Output{}, tools.Failure(t.Name + " is unreachable over SSH")
	}
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second)) // handshake only
	sc, chans, reqs, err := ssh.NewClientConn(conn, t.Host, cfg)
	if err != nil {
		conn.Close()
		var uh *unknownHost
		if errors.As(err, &uh) {
			return Output{}, tools.Failure(fmt.Sprintf("%s has an untrusted host key %s; if it matches, send /trust %s", t.Name, uh.fp, t.Name))
		}
		if strings.Contains(err.Error(), "unable to authenticate") {
			return Output{}, tools.Failure(t.Name + " rejected the agent's SSH key (install it with /sshkey)")
		}
		return Output{}, tools.Failure("SSH handshake with " + t.Name + " failed")
	}
	_ = conn.SetDeadline(time.Time{})
	client := ssh.NewClient(sc, chans, reqs)
	defer client.Close()
	sess, err := client.NewSession()
	if err != nil {
		return Output{}, tools.Failure("could not open an SSH session on " + t.Name)
	}
	defer sess.Close()
	var out capped
	sess.Stdout, sess.Stderr = &out, &out
	done := make(chan error, 1)
	go func() { done <- sess.Run(cmd) }()
	res := Output{Target: t.Name, Command: cmd}
	select {
	case err = <-done:
	case <-ctx.Done():
		// Ask the remote side to stop, then drop the connection. A server may
		// ignore the signal; closing the session ends our side regardless.
		_ = sess.Signal(ssh.SIGKILL)
		client.Close()
		return Output{}, ctx.Err()
	}
	res.Seconds = float64(time.Since(start).Milliseconds()) / 1000
	res.Output, res.Truncated = strings.ToValidUTF8(out.buf.String(), "?"), out.cut
	var ee *ssh.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee):
		res.Exit = ee.ExitStatus()
	default:
		return Output{}, tools.Failure("the command did not complete on " + t.Name)
	}
	return res, nil
}

// Check tries every target and reports host keys awaiting /trust.
func (c *Client) Check(ctx context.Context) string {
	var b strings.Builder
	if o, err := runLocal(ctx, "hostname"); err == nil {
		fmt.Fprintf(&b, "✓ local: %s", strings.TrimSpace(o.Output))
	} else {
		fmt.Fprintf(&b, "✗ local: %v", err)
	}
	v, _ := c.Store.Get(keyTargets)
	ts, err := ParseTargets(v)
	if err != nil {
		return b.String() + "\n– no SSH machines configured (/set ssh.targets)"
	}
	b.WriteByte('\n')
	for i, t := range ts {
		if i > 0 {
			b.WriteByte('\n')
		}
		cctx, cancel := context.WithTimeout(ctx, 12*time.Second)
		o, err := c.Run(cctx, t.Name, "hostname")
		cancel()
		if err != nil {
			fmt.Fprintf(&b, "✗ %s: %v", t.Name, err)
			continue
		}
		fmt.Fprintf(&b, "✓ %s: %s", t.Name, strings.TrimSpace(o.Output))
	}
	return b.String()
}
