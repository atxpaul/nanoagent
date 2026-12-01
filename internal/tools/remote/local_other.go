//go:build !unix

package remote

import (
	"os/exec"
	"time"
)

func isolate(c *exec.Cmd) { c.WaitDelay = 2 * time.Second }
