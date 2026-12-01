//go:build unix

package native

import (
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// The case that ruled out the PicoClaw import: a FIFO must not block.
func TestFIFODoesNotBlock(t *testing.T) {
	read, list, _, ws := fixture(t)
	if err := syscall.Mkfifo(filepath.Join(ws, "pipe"), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan [2]error, 1)
	go func() {
		_, e1 := run(read, t.Context(), path1("pipe"))
		_, e2 := run(list, t.Context(), path1("pipe"))
		done <- [2]error{e1, e2}
	}()
	select {
	case e := <-done:
		if e[0] == nil || e[1] == nil {
			t.Fatal(e)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blocked on a FIFO")
	}
}
