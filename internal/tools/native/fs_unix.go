//go:build unix

package native

import "syscall"

// A FIFO without a writer would otherwise block the open forever.
const openFlags = syscall.O_NONBLOCK
