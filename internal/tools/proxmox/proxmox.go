// Package proxmox provides read-only Proxmox VE tools. The client issues GET
// requests to one fixed endpoint and nothing else.
package proxmox

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"nanoagent/internal/tools"
)

const (
	maxBody   = 2 << 20
	maxGuests = 40
)

var (
	tokenID     = regexp.MustCompile(`^[A-Za-z0-9._-]+@[A-Za-z0-9._-]+![A-Za-z0-9._-]+$`)
	tokenSecret = regexp.MustCompile(`^[A-Za-z0-9-]{8,128}$`)
)

// Settings are shared by both tools.
func Settings() []tools.Setting {
	return []tools.Setting{
		{Key: "proxmox.endpoint", Help: "https://host:8006", Validate: func(s string) error { _, err := endpoint(s); return err }},
		{Key: "proxmox.token_id", Help: "user@realm!name", Validate: match(tokenID, "use user@realm!name")},
		{Key: "proxmox.token_secret", Secret: true, Help: "token secret (UUID)", Validate: match(tokenSecret, "unexpected format")},
		{Key: "proxmox.fingerprint", Help: "SHA-256 certificate fingerprint (Node > System > Certificates)", Validate: func(s string) error { _, err := fingerprint(s); return err }},
		{Key: "proxmox.ca", Help: "CA certificate in PEM (alternative to fingerprint)", Validate: func(s string) error {
			if !x509.NewCertPool().AppendCertsFromPEM([]byte(s)) {
				return errors.New("not a PEM certificate")
			}
			return nil
		}},
	}
}

func match(re *regexp.Regexp, msg string) func(string) error {
	return func(s string) error {
		if !re.MatchString(s) {
			return errors.New(msg)
		}
		return nil
	}
}

func endpoint(s string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimRight(s, "/"))
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("use https://host:port, nothing else")
	}
	return u, nil
}

func fingerprint(s string) ([]byte, error) {
	b, err := hex.DecodeString(strings.ReplaceAll(strings.TrimSpace(s), ":", ""))
	if err != nil || len(b) != sha256.Size {
		return nil, errors.New("use the SHA-256 fingerprint, e.g. AB:CD:...")
	}
	return b, nil
}

type client struct {
	base  *url.URL
	auth  string
	http  *http.Client
	write bool
}

// Check runs a real read and reports each step, for the /check command.
// It never prints secret values.
func Check(ctx context.Context, st tools.SettingsReader) string {
	c, err := newClient(st)
	if err != nil {
		return "✗ " + err.Error()
	}
	gs, err := c.guests(ctx)
	if err != nil {
		return "✓ settings present\n✗ " + err.Error()
	}
	lxc, running := 0, 0
	for _, g := range gs {
		if g.Type == "lxc" {
			lxc++
		}
		if g.Status == "running" {
			running++
		}
	}
	out := fmt.Sprintf("✓ settings present\n✓ TLS trusted, token accepted\n✓ %d guests (%d LXC, %d VM), %d running",
		len(gs), lxc, len(gs)-lxc, running)
	if len(gs) == 0 {
		out += "\n⚠ " + emptyHint
	}
	return out
}

// newClient reads the settings on every call, so changes apply without a restart.
func newClient(st tools.SettingsReader) (*client, error) {
	return newClientWith(st, "proxmox.token_id", "proxmox.token_secret", false)
}

// newClientWith builds a client for one of the two tokens: the read-only one,
// or the write token used only after the operator approves an action.
func newClientWith(st tools.SettingsReader, idKey, secretKey string, write bool) (*client, error) {
	get := func(k string) string { v, _ := st.Get(k); return v }
	ep, id, secret, fp, ca := get("proxmox.endpoint"), get(idKey), get(secretKey),
		get("proxmox.fingerprint"), get("proxmox.ca")
	var missing []string
	for _, kv := range [][2]string{{"proxmox.endpoint", ep}, {idKey, id}, {secretKey, secret}} {
		if kv[1] == "" {
			missing = append(missing, kv[0])
		}
	}
	if fp == "" && ca == "" {
		missing = append(missing, "proxmox.fingerprint (or proxmox.ca)")
	}
	if len(missing) > 0 {
		if write {
			return nil, tools.Failure("I have no permission to change Proxmox: no write token is configured (" +
				strings.Join(missing, ", ") + "). You can add one with /set; until then I cannot do this.")
		}
		return nil, tools.Failure(fmt.Sprintf("Proxmox is not configured: missing %s (see /config)", strings.Join(missing, ", ")))
	}
	u, err := endpoint(ep)
	if err != nil {
		return nil, tools.Failure("proxmox.endpoint is invalid")
	}
	tc := &tls.Config{MinVersion: tls.VersionTLS12}
	if ca != "" {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM([]byte(ca)) {
			return nil, tools.Failure("proxmox.ca is not a PEM certificate")
		}
		tc.RootCAs = pool
	} else {
		want, err := fingerprint(fp)
		if err != nil {
			return nil, tools.Failure("proxmox.fingerprint is invalid")
		}
		// Pinning replaces chain validation; the certificate must match exactly.
		tc.InsecureSkipVerify = true
		tc.VerifyConnection = func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errPin
			}
			got := sha256.Sum256(cs.PeerCertificates[0].Raw)
			if !bytes.Equal(got[:], want) {
				return errPin
			}
			return nil
		}
	}
	tr := &http.Transport{TLSClientConfig: tc, Proxy: nil, MaxIdleConns: 1, DisableKeepAlives: true}
	return &client{
		base: u, auth: "PVEAPIToken=" + id + "=" + secret, write: write,
		http: &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}, nil
}

var errPin = errors.New("certificate fingerprint mismatch")

func (c *client) get(ctx context.Context, path string, query url.Values, out any) error {
	return c.do(ctx, http.MethodGet, path, query, nil, out)
}

// do sends one request. Only a write client may use a method other than GET.
func (c *client) do(ctx context.Context, method, path string, query, form url.Values, out any) error {
	if method != http.MethodGet && !c.write {
		return tools.Failure("read-only client")
	}
	u := *c.base
	u.Path, u.RawQuery = "/api2/json"+path, query.Encode()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return tools.Failure("Proxmox request could not be built")
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.Header.Set("Authorization", c.auth)
	resp, err := c.http.Do(req)
	if err != nil {
		var cert *tls.CertificateVerificationError
		var ne net.Error
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.Is(err, errPin), errors.As(err, &cert):
			return tools.Failure("Proxmox certificate is not trusted (check proxmox.fingerprint or proxmox.ca)")
		case errors.As(err, &ne) && ne.Timeout():
			return tools.Failure("Proxmox did not answer in time")
		}
		return tools.Failure("Proxmox is unreachable")
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return tools.Failure("Proxmox rejected the API token")
	case resp.StatusCode == http.StatusForbidden:
		if c.write {
			return tools.Failure("the write token lacks permission for this action")
		}
		return tools.Failure("the API token lacks permission (needs the PVEAuditor role)")
	case resp.StatusCode != http.StatusOK && c.write:
		// Proxmox explains rejected changes ("parameter verification failed"),
		// which the model needs in order to correct the call.
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		var e struct {
			Message string            `json:"message"`
			Errors  map[string]string `json:"errors"`
		}
		_ = json.Unmarshal(b, &e)
		msg := strings.TrimSpace(resp.Status + " " + e.Message)
		for k, v := range e.Errors {
			msg += "; " + k + ": " + strings.TrimSpace(v)
		}
		return tools.Failure("Proxmox refused the change: " + shorten(printableText(msg), 400))
	case resp.StatusCode != http.StatusOK:
		return tools.Failure(fmt.Sprintf("Proxmox answered HTTP %d", resp.StatusCode))
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(b) > maxBody {
		return tools.Failure("Proxmox response could not be read")
	}
	if err := json.Unmarshal(b, out); err != nil {
		return tools.Failure("Proxmox response was not understood")
	}
	return nil
}

// Guest is the normalized record shown to the model and to formatters.
type Guest struct {
	VMID    int     `json:"vmid"`
	Name    string  `json:"name"`
	Type    string  `json:"type"`
	Status  string  `json:"status"`
	Node    string  `json:"node"`
	CPUPct  float64 `json:"cpu_pct"`
	MemPct  float64 `json:"mem_pct"`
	MemGiB  float64 `json:"mem_gib"`
	MaxGiB  float64 `json:"max_mem_gib"`
	UptimeH float64 `json:"uptime_h"`
}

func (c *client) guests(ctx context.Context) ([]Guest, error) {
	var r struct {
		Data []struct {
			VMID     int     `json:"vmid"`
			Name     string  `json:"name"`
			Type     string  `json:"type"`
			Status   string  `json:"status"`
			Node     string  `json:"node"`
			CPU      float64 `json:"cpu"`
			Mem      float64 `json:"mem"`
			MaxMem   float64 `json:"maxmem"`
			Uptime   float64 `json:"uptime"`
			Template int     `json:"template"`
		} `json:"data"`
	}
	if err := c.get(ctx, "/cluster/resources", url.Values{"type": {"vm"}}, &r); err != nil {
		return nil, err
	}
	var out []Guest
	for _, d := range r.Data {
		if d.Template == 1 || (d.Type != "lxc" && d.Type != "qemu") {
			continue
		}
		g := Guest{VMID: d.VMID, Name: d.Name, Type: d.Type, Status: d.Status, Node: d.Node,
			CPUPct: round(d.CPU * 100), MemGiB: round(d.Mem / (1 << 30)), MaxGiB: round(d.MaxMem / (1 << 30)), UptimeH: round(d.Uptime / 3600)}
		if d.MaxMem > 0 {
			g.MemPct = round(d.Mem / d.MaxMem * 100)
		}
		out = append(out, g)
	}
	slices.SortFunc(out, func(a, b Guest) int { return a.VMID - b.VMID })
	return out, nil
}

func round(f float64) float64 { return float64(int(f*10+0.5)) / 10 }
