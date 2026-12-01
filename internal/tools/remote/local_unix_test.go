//go:build unix

package remote

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"nanoagent/internal/tools"
)

func TestLocalTarget(t *testing.T) {
	c := &Client{Store: &mem{m: map[string]string{}}}
	o, err := c.Run(context.Background(), Local, "echo hi; exit 4")
	if err != nil || o.Output != "hi\n" || o.Exit != 4 || o.Target != Local {
		t.Fatalf("%+v %v", o, err)
	}
	// A timeout kills the whole process group, children included.
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := c.Run(ctx, Local, "sleep 30 & sleep 30; wait"); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 4*time.Second {
		t.Fatalf("not bounded: %v after %v", err, time.Since(start))
	}
	// Changes on the local machine also need approval.
	tool := RunCommand{Client: c}
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"target":"local","command":"touch /tmp/x"}`)); !errors.Is(err, tools.ErrNeedsApproval) {
		t.Fatal(err)
	}
	if r, err := tool.Execute(context.Background(), json.RawMessage(`{"target":"local","command":"uname -s"}`)); err != nil || !strings.Contains(r.Text, "Linux") && !strings.Contains(r.Text, "Darwin") {
		t.Fatal(r.Text, err)
	}
}

func TestPlaceholdersAreRefused(t *testing.T) {
	tool := RunCommand{Client: &Client{Store: &mem{m: map[string]string{}}}}
	_, err := tool.Execute(context.Background(), json.RawMessage(`{"command":"pct exec <vmid> -- systemctl restart nginx"}`))
	if err == nil || errors.Is(err, tools.ErrNeedsApproval) || !strings.Contains(err.Error(), "placeholder") {
		t.Fatal(err)
	}
}
