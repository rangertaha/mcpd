//go:build unix

package paths

import (
	"os"
	"syscall"
)

// ownerUID returns the user id owning p, if it exists.
func ownerUID(p string) (int, bool) {
	fi, err := os.Stat(p)
	if err != nil {
		return 0, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return int(st.Uid), true
}
