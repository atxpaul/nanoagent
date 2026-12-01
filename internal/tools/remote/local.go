package remote

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"time"

	"nanoagent/internal/tools"
)

// Local is the built-in target: the agent's own machine, as its own
// unprivileged account and inside the service sandbox.
const Local = "local"

// runLocal executes cmd with /bin/sh. The command was either classified as a
// query or approved by the operator, as for remote targets.
func runLocal(ctx context.Context, cmd string) (Output, error) {
	start := time.Now()
	c := exec.CommandContext(ctx, "/bin/sh", "-c", cmd)
	c.Env = []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C.UTF-8"}
	c.Dir = "/"
	var out capped
	c.Stdout, c.Stderr = &out, &out
	isolate(c) // own process group, killed as a whole on timeout
	err := c.Run()
	if ctx.Err() != nil {
		return Output{}, ctx.Err()
	}
	o := Output{Target: Local, Command: cmd, Seconds: float64(time.Since(start).Milliseconds()) / 1000}
	o.Output, o.Truncated = strings.ToValidUTF8(out.buf.String(), "?"), out.cut
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee):
		o.Exit = ee.ExitCode()
	default:
		return Output{}, tools.Failure("the command could not be started")
	}
	return o, nil
}
