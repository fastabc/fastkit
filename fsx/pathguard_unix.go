//go:build unix

package fsx

import "syscall"

// A blocking FIFO open waits for a writer before we can inspect its mode.
const nonblock = syscall.O_NONBLOCK
