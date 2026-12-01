//go:build unix

package remote

import (
	"os/exec"
	"syscall"
	"time"
)

// isolate puts the shell and its children in their own process group, so a
// timeout kills the whole tree, not only the shell.
func isolate(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.Cancel = func() error { return syscall.Kill(-c.Process.Pid, syscall.SIGKILL) }
	c.WaitDelay = 2 * time.Second
}
