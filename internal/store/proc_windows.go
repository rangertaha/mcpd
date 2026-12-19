//go:build windows

package store

import "syscall"

// errNoSuchProcess is what OpenProcess returns for a PID with no process
// (ERROR_INVALID_PARAMETER); access denied means the process exists.
var errNoSuchProcess error = syscall.Errno(87)
