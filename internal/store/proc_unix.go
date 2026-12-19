//go:build !windows

package store

import "syscall"

// errNoSuchProcess is the error for a PID with no process.
var errNoSuchProcess error = syscall.ESRCH
