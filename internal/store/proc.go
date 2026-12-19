package store

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// procID identifies a process beyond its PID, which is reused across
// boots, containers and PID namespaces.
type procID struct {
	Boot  string // kernel boot id
	PidNS string // PID namespace
	Start int64  // start time, in clock ticks since boot
}

// self is this process's identity, read once.
var self = func() procID {
	return procID{Boot: bootID(), PidNS: pidNS(), Start: procStart(os.Getpid())}
}()

func bootID() string {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func pidNS() string {
	ns, err := os.Readlink("/proc/self/ns/pid")
	if err != nil {
		return ""
	}
	return ns
}

// procStart reads a process's start time from /proc (field 22 of stat),
// or 0 when it cannot.
func procStart(pid int) int64 {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')') // the command name may hold spaces
	if i < 0 {
		return 0
	}
	f := strings.Fields(s[i+1:])
	if len(f) < 20 { // fields 3.. follow ")": starttime is the 20th of them
		return 0
	}
	n, err := strconv.ParseInt(f[19], 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// liveness says what this host can tell about run r's process: alive,
// dead, or unknown (decide by heartbeat). Only a full identity match
// within the same boot and PID namespace is trusted.
func liveness(r Run, host string) (alive, known bool) {
	if r.Host != host || r.PID <= 0 {
		return false, false
	}
	if r.Boot == "" || self.Boot == "" {
		// No boot id (no /proc: macOS, BSD). A PID that no longer exists
		// is a dead run; one that exists may be reused, so the heartbeat
		// decides.
		if pidGone(r.PID) {
			return false, true
		}
		return false, false
	}
	if r.Boot != self.Boot {
		return false, true // the machine rebooted since
	}
	if r.PidNS == "" || r.PidNS != self.PidNS || r.ProcStart == 0 {
		return false, false // another container or namespace: cannot see it
	}
	return procStart(r.PID) == r.ProcStart, true
}

// pidGone says whether no process has this PID. Only a definite "no
// such process" counts: any other error (access denied for an elevated or
// another user's process, on Windows) means it may exist, and the
// heartbeat decides.
func pidGone(pid int) bool {
	p, err := os.FindProcess(pid)
	if err != nil {
		return noProcess(err)
	}
	return noProcess(p.Signal(syscall.Signal(0)))
}

// noProcess says whether err means the process does not exist.
func noProcess(err error) bool {
	return err != nil && (errors.Is(err, os.ErrProcessDone) || errors.Is(err, errNoSuchProcess))
}
