package remote

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"nanoagent/internal/tools"
)

type mem struct {
	mu sync.Mutex
	m  map[string]string
}

func (s *mem) Get(k string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.m[k]
	return v, ok
}
func (s *mem) Set(k, v string) error { s.mu.Lock(); defer s.mu.Unlock(); s.m[k] = v; return nil }

// fakeSSH accepts one authorized key and answers "exec" requests: the command
// "fail" exits 3, "sleep" never ends, anything else is echoed back.
func fakeSSH(t *testing.T, authorized func() ssh.PublicKey) (addr string, hostKey ssh.PublicKey, ran *[]string) {
	t.Helper()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, _ := ssh.NewSignerFromKey(priv)
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(_ ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
		if a := authorized(); a != nil && string(a.Marshal()) == string(k.Marshal()) {
			return nil, nil
		}
		return nil, errors.New("denied")
	}}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	var mu sync.Mutex
	var cmds []string
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				_, chans, reqs, err := ssh.NewServerConn(c, cfg)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					ch, creqs, _ := nc.Accept()
					go func() {
						for r := range creqs {
							if r.Type != "exec" {
								_ = r.Reply(false, nil)
								continue
							}
							cmd := string(r.Payload[4:])
							mu.Lock()
							cmds = append(cmds, cmd)
							mu.Unlock()
							_ = r.Reply(true, nil)
							code := uint32(0)
							switch cmd {
							case "fail":
								code = 3
							case "sleep":
								time.Sleep(5 * time.Second)
							default:
								if strings.HasPrefix(cmd, "p='") { // the process search script
									_, _ = ch.Write([]byte(findOutput))
									break
								}
								_, _ = ch.Write([]byte("out:" + cmd + "\n"))
							}
							b := make([]byte, 4)
							binary.BigEndian.PutUint32(b, code)
							_, _ = ch.SendRequest("exit-status", false, b)
							ch.Close()
						}
					}()
				}
			}()
		}
	}()
	return ln.Addr().String(), signer.PublicKey(), &cmds
}

func setup(t *testing.T) (*Client, *mem, ssh.PublicKey, *[]string) {
	st := &mem{m: map[string]string{}}
	c := &Client{Store: st}
	addr, hk, ran := fakeSSH(t, func() ssh.PublicKey {
		s, err := c.signer()
		if err != nil {
			return nil
		}
		return s.PublicKey()
	})
	host, port, _ := net.SplitHostPort(addr)
	st.m[keyTargets] = "box=root@" + host + ":" + port
	return c, st, hk, ran
}

func TestTrustFlowAndRun(t *testing.T) {
	c, st, hk, _ := setup(t)
	ctx := context.Background()
	_, err := c.Run(ctx, "box", "uptime")
	if err == nil || !strings.Contains(err.Error(), ssh.FingerprintSHA256(hk)) || !strings.Contains(err.Error(), "/trust box") {
		t.Fatalf("unknown host accepted or not explained: %v", err)
	}
	if _, err := c.Trust("other"); err == nil {
		t.Fatal("trusted a machine never seen")
	}
	if fp, err := c.Trust("box"); err != nil || fp != ssh.FingerprintSHA256(hk) {
		t.Fatal(fp, err)
	}
	o, err := c.Run(ctx, "box", "uptime")
	if err != nil || o.Output != "out:uptime\n" || o.Exit != 0 {
		t.Fatalf("%+v %v", o, err)
	}
	if o, err := c.Run(ctx, "box", "fail"); err != nil || o.Exit != 3 {
		t.Fatalf("%+v %v", o, err)
	}
	if v, _ := st.Get(keyPrivate); !strings.Contains(v, "PRIVATE KEY") {
		t.Fatal("key not kept in the store")
	}
	if k, _ := c.PublicKey(); !strings.HasPrefix(k, "ssh-ed25519 ") {
		t.Fatal(k)
	}
	// A different key for the same name is refused again.
	st.m[keyKnown] = "box SHA256:somethingelse"
	if _, err := c.Run(ctx, "box", "uptime"); err == nil {
		t.Fatal("changed host key accepted")
	}
}

func TestRunErrors(t *testing.T) {
	c, _, _, _ := setup(t)
	_, _ = c.Run(context.Background(), "box", "x")
	_, _ = c.Trust("box")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := c.Run(ctx, "box", "sleep"); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 2*time.Second {
		t.Fatalf("not bounded: %v", err)
	}
	if _, err := c.Run(context.Background(), "nope", "x"); err == nil || !strings.Contains(err.Error(), "Known: local, box") {
		t.Fatal(err)
	}
	unauth := &Client{Store: &mem{m: map[string]string{keyTargets: c.Store.(*mem).m[keyTargets], keyKnown: c.Store.(*mem).m[keyKnown]}}}
	if _, err := unauth.Run(context.Background(), "box", "x"); err == nil || !strings.Contains(err.Error(), "/sshkey") {
		t.Fatal(err)
	}
}

func TestToolAsksBeforeChanging(t *testing.T) {
	c, _, _, ran := setup(t)
	_, _ = c.Run(context.Background(), "box", "x")
	_, _ = c.Trust("box")
	*ran = nil
	tool := RunCommand{Client: c}
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"target":"box","command":"systemctl restart nginx"}`)); !errors.Is(err, tools.ErrNeedsApproval) {
		t.Fatal(err)
	}
	if len(*ran) != 0 {
		t.Fatal("ran before approval")
	}
	r, err := tool.Execute(context.Background(), json.RawMessage(`{"target":"box","command":"uptime"}`))
	if err != nil || !strings.Contains(r.Text, "out:uptime") {
		t.Fatal(r.Text, err)
	}
	r, err = tool.ExecuteApproved(context.Background(), json.RawMessage(`{"target":"box","command":"systemctl restart nginx"}`))
	if err != nil || !strings.Contains(r.Text, "out:systemctl restart nginx") {
		t.Fatal(r.Text, err)
	}
	if target, action := tool.Describe(json.RawMessage(`{"target":"box","command":" reboot "}`)); target != "box" || action != "reboot" {
		t.Fatal(target, action)
	}
	if !strings.Contains(tool.Spec().Description, "Machines: local, box.") {
		t.Fatal(tool.Spec().Description)
	}
}

func TestParseTargets(t *testing.T) {
	ts, err := ParseTargets("node1=root@10.0.0.10, node2=root@node2.lan:2222\nvm-1=ubuntu@10.0.0.5")
	if err != nil || len(ts) != 3 || ts[1].Port != 2222 || ts[2].User != "ubuntu" {
		t.Fatal(ts, err)
	}
	for _, bad := range []string{"", "x", "a=b", "A=root@h", "a=root@h:0", "a=root@h:99999", "a=root@h,a=root@i", "a=root@h;rm"} {
		if _, err := ParseTargets(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
