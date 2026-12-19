package connect

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

// Shell is a long-lived POSIX shell on a host. Working directory,
// variables and functions persist between commands, so an agent can
// investigate step by step (cd, export, source) as a person would.
type Shell struct {
	ID     string `json:"id"`
	Target string `json:"target"`

	conn    *conn
	release func()
	sess    *ssh.Session
	stdin   io.WriteCloser
	out     chan line
	done    chan struct{}
	once    sync.Once
	opened  time.Time

	mu      sync.Mutex // one command at a time
	stateMu sync.Mutex
	used    time.Time
	busy    bool
	dead    error
}

// Shell command time limits.
const (
	DefaultShellTimeout = 2 * time.Minute
	MaxShellTimeout     = time.Hour
)

type line struct {
	stream byte // 'o' or 'e'
	text   string
	err    error
}

// ShellInfo describes an open shell.
type ShellInfo struct {
	ID     string    `json:"id"`
	Target string    `json:"target"`
	Opened time.Time `json:"opened"`
	Used   time.Time `json:"used"`
	Busy   bool      `json:"busy"`
}

// OpenShell starts a shell on t. It stays open until CloseShell, the
// connection closes, or it sits idle past the manager's idle time.
func (m *Manager) OpenShell(ctx context.Context, t Target) (*ShellInfo, error) {
	c, release, err := m.acquire(ctx, t)
	if err != nil {
		return nil, err
	}
	sess, err := c.client.NewSession()
	if err != nil {
		release()
		return nil, fmt.Errorf("session on %s: %w", t, err)
	}
	stdin, err := sess.StdinPipe()
	if err != nil {
		sess.Close()
		release()
		return nil, err
	}
	stdout, _ := sess.StdoutPipe()
	stderr, _ := sess.StderrPipe()
	if err := sess.Start("exec /bin/sh"); err != nil {
		sess.Close()
		release()
		return nil, fmt.Errorf("start shell on %s: %w", t, err)
	}
	s := &Shell{ID: "sh-" + nonce()[:8], Target: t.String(), conn: c, release: release, sess: sess, stdin: stdin,
		out: make(chan line, 256), done: make(chan struct{}), opened: time.Now(), used: time.Now()}
	var wg sync.WaitGroup
	wg.Add(2)
	pump := func(r io.Reader, stream byte) {
		defer wg.Done()
		br := bufio.NewReaderSize(r, 64<<10)
		for {
			// A line longer than the buffer comes in pieces, so output
			// without newlines cannot grow memory without bound. Markers
			// start a fresh short line, so they always arrive whole.
			b, err := br.ReadSlice('\n')
			if errors.Is(err, bufio.ErrBufferFull) {
				err = nil
			}
			text := string(b)
			if text != "" {
				select {
				case s.out <- line{stream: stream, text: text}:
				case <-s.done:
					return
				}
			}
			if err != nil {
				return
			}
		}
	}
	go pump(stdout, 'o')
	go pump(stderr, 'e')
	go func() {
		wg.Wait()
		err := sess.Wait()
		if err == nil {
			err = errors.New("shell exited")
		}
		select {
		case s.out <- line{err: err}:
		case <-s.done:
		}
	}()
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		s.close()
		return nil, errors.New("connection manager is closed")
	}
	m.shells[s.ID] = s
	m.mu.Unlock()
	info := s.info()
	return &info, nil
}

func (s *Shell) info() ShellInfo {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return ShellInfo{ID: s.ID, Target: s.Target, Opened: s.opened, Used: s.used, Busy: s.busy}
}

func (s *Shell) idleSince() time.Time {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.used
}

func (s *Shell) running() bool {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.busy
}

func (s *Shell) close() {
	s.once.Do(func() {
		close(s.done)
		s.stdin.Close()
		s.sess.Close()
		s.release()
	})
}

// ShellExec runs one command in an open shell and returns its output
// and exit code. On timeout the shell is closed, since the command may
// still hold it; open a new one to continue.
func (m *Manager) ShellExec(ctx context.Context, id, command string, timeout time.Duration, maxOutput int) (*ExecResult, error) {
	start := time.Now()
	res, err := m.shellExec(ctx, id, command, timeout, maxOutput)
	m.observe("shell", start, err)
	return res, err
}

func (m *Manager) shellExec(ctx context.Context, id, command string, timeout time.Duration, maxOutput int) (*ExecResult, error) {
	m.mu.Lock()
	s, ok := m.shells[id]
	m.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("no shell %s (it may have been closed after sitting idle; open a new one)", id)
	}
	if strings.TrimSpace(command) == "" {
		return nil, errors.New("command is empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dead != nil {
		return nil, fmt.Errorf("shell %s is closed: %v", id, s.dead)
	}
	s.stateMu.Lock()
	s.busy = true
	s.stateMu.Unlock()
	defer func() {
		s.stateMu.Lock()
		s.busy = false
		s.used = time.Now()
		s.stateMu.Unlock()
	}()

	// Output printed between commands (background jobs) is not this
	// command's: discard what is already queued.
	for drained := false; !drained; {
		select {
		case l := <-s.out:
			if l.err != nil {
				s.dead = l.err
				m.dropShell(id)
				return nil, fmt.Errorf("shell %s is closed: %v", id, l.err)
			}
		default:
			drained = true
		}
	}

	// Run the command in the current shell, then print a marker with its
	// exit code on stdout and a marker on stderr, so both streams are
	// read to the end of this command. The command runs through eval of a
	// quoted string (via command, so an error is not fatal), so a syntax error or unterminated quote cannot
	// swallow the markers, with stdin from /dev/null, so it cannot read
	// the control stream.
	mark := "__MCPD_" + nonce() + "__"
	script := fmt.Sprintf("command eval %s </dev/null\n__mcpd_rc=$?; printf '\\n%s %%d\\n' \"$__mcpd_rc\"; printf '\\n%s\\n' >&2\n", Quote(command), mark, mark)
	if _, err := io.WriteString(s.stdin, script); err != nil {
		s.dead = err
		m.dropShell(id)
		return nil, fmt.Errorf("shell %s: %w", id, err)
	}
	if timeout <= 0 || timeout > MaxShellTimeout {
		timeout = min(max(timeout, DefaultShellTimeout), MaxShellTimeout)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	limit := clampOutput(maxOutput)
	stdout, stderr := &capped{max: limit}, &capped{max: limit}
	res := &ExecResult{Target: s.Target, Command: command}
	start := time.Now()
	gotOut, gotErr := false, false
	for !gotOut || !gotErr {
		select {
		case <-ctx.Done():
			s.dead = errors.New("command timed out")
			m.dropShell(id)
			res.TimedOut, res.ExitCode = true, -1
			res.Stdout, res.Stderr, res.Truncated = stdout.String(), stderr.String(), stdout.over || stderr.over
			res.Millis = time.Since(start).Milliseconds()
			return res, nil
		case l := <-s.out:
			if l.err != nil {
				s.dead = l.err
				m.dropShell(id)
				res.Stdout, res.Stderr = stdout.String(), stderr.String()
				res.ExitCode = -1
				res.Millis = time.Since(start).Milliseconds()
				return res, nil // the command ended the shell (exit, exec)
			}
			t := strings.TrimSuffix(l.text, "\n")
			if l.stream == 'o' && strings.HasPrefix(t, mark+" ") {
				res.ExitCode, _ = strconv.Atoi(strings.TrimPrefix(t, mark+" "))
				gotOut = true
				continue
			}
			if l.stream == 'e' && t == mark {
				gotErr = true
				continue
			}
			if l.stream == 'o' {
				stdout.Write([]byte(l.text))
			} else {
				stderr.Write([]byte(l.text))
			}
		}
	}
	// The marker printf starts with a newline; drop the one it added.
	res.Stdout, res.Stderr = trimMarkerNewline(stdout.String()), trimMarkerNewline(stderr.String())
	res.Truncated = stdout.over || stderr.over
	res.Millis = time.Since(start).Milliseconds()
	return res, nil
}

func (m *Manager) dropShell(id string) {
	m.mu.Lock()
	s, ok := m.shells[id]
	delete(m.shells, id)
	m.mu.Unlock()
	if ok {
		go s.close()
	}
}

// CloseShell closes a shell.
func (m *Manager) CloseShell(id string) error {
	m.mu.Lock()
	s, ok := m.shells[id]
	delete(m.shells, id)
	m.mu.Unlock()
	if !ok {
		return fmt.Errorf("no shell %s", id)
	}
	s.close()
	return nil
}

// Shells lists open shells.
func (m *Manager) Shells() []ShellInfo {
	m.mu.Lock()
	ss := make([]*Shell, 0, len(m.shells))
	for _, s := range m.shells {
		ss = append(ss, s)
	}
	m.mu.Unlock()
	out := make([]ShellInfo, 0, len(ss))
	for _, s := range ss {
		out = append(out, s.info())
	}
	return out
}

// trimMarkerNewline removes the newline the marker printf added and ends
// non-empty output with exactly the newlines the command printed (or
// one, if it printed none).
func trimMarkerNewline(s string) string {
	s = strings.TrimSuffix(s, "\n")
	if s != "" && !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	return s
}
