package connect

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// Size is a terminal window size.
type Size struct{ Cols, Rows int }

// Term is the local side of an interactive session.
type Term struct {
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	// TTY asks the host for a pseudo-terminal of this type and size;
	// Resize carries later window changes.
	TTY    bool
	Type   string // TERM, default xterm-256color
	Size   Size
	Resize <-chan Size
}

// Session options.
type SessionOptions struct {
	Command      string // run this instead of a login shell
	ForwardAgent bool   // forward the local SSH agent (SSH_AUTH_SOCK)
}

// Interactive runs a login shell (or one command) on a host, connected
// to the local terminal, and returns its exit status. Cancelling ctx
// ends the session.
func (m *Manager) Interactive(ctx context.Context, t Target, term Term, o SessionOptions) (int, error) {
	var c *conn
	if o.ForwardAgent {
		// A connection of its own: the agent handler is per connection,
		// and on a shared one the host could keep using the local agent
		// after this session, through other users' sessions.
		if err := t.Validate(); err != nil {
			return -1, err
		}
		start := time.Now()
		dc, err := m.dial(ctx, t, false)
		m.observe("dial", start, err)
		if err != nil {
			return -1, err
		}
		defer dc.close()
		c = dc
	} else {
		pc, release, err := m.acquire(ctx, t)
		if err != nil {
			return -1, err
		}
		defer release()
		c = pc
	}
	sess, err := c.client.NewSession()
	if err != nil {
		return -1, fmt.Errorf("session on %s: %w", t, err)
	}
	defer sess.Close()
	if o.ForwardAgent {
		sock := os.Getenv("SSH_AUTH_SOCK")
		if sock == "" {
			return -1, errors.New("agent forwarding asked for, but SSH_AUTH_SOCK is not set")
		}
		ac, err := net.Dial("unix", sock)
		if err != nil {
			return -1, fmt.Errorf("ssh agent: %w", err)
		}
		defer ac.Close()
		if err := agent.ForwardToAgent(c.client, agent.NewClient(ac)); err != nil {
			return -1, err
		}
		if err := agent.RequestAgentForwarding(sess); err != nil {
			return -1, fmt.Errorf("agent forwarding refused by %s: %w", t, err)
		}
	}
	if term.TTY {
		typ := term.Type
		if typ == "" {
			typ = "xterm-256color"
		}
		cols, rows := term.Size.Cols, term.Size.Rows
		if cols <= 0 || rows <= 0 {
			cols, rows = 80, 24
		}
		modes := ssh.TerminalModes{ssh.ECHO: 1, ssh.TTY_OP_ISPEED: 38400, ssh.TTY_OP_OSPEED: 38400}
		if err := sess.RequestPty(typ, rows, cols, modes); err != nil {
			return -1, fmt.Errorf("terminal on %s: %w", t, err)
		}
	}
	sess.Stdout, sess.Stderr = term.Stdout, term.Stderr
	stdin, err := sess.StdinPipe()
	if err != nil {
		return -1, err
	}
	if term.Stdin != nil {
		go func() {
			_, _ = io.Copy(stdin, term.Stdin)
			_ = stdin.Close()
		}()
	} else {
		_ = stdin.Close()
	}
	if o.Command != "" {
		err = sess.Start(o.Command)
	} else {
		err = sess.Shell()
	}
	if err != nil {
		return -1, fmt.Errorf("start on %s: %w", t, err)
	}
	done := make(chan error, 1)
	go func() { done <- sess.Wait() }()
	for {
		select {
		case sz, ok := <-term.Resize:
			if !ok {
				term.Resize = nil
				continue
			}
			_ = sess.WindowChange(sz.Rows, sz.Cols)
		case <-ctx.Done():
			_ = sess.Signal(ssh.SIGKILL)
			_ = sess.Close()
			<-done
			return 130, ctx.Err()
		case err := <-done:
			var ee *ssh.ExitError
			switch {
			case err == nil:
				return 0, nil
			case errors.As(err, &ee):
				return ee.ExitStatus(), nil
			}
			var missing *ssh.ExitMissingError
			if errors.As(err, &missing) {
				return -1, fmt.Errorf("%s closed the session without an exit status", t)
			}
			return -1, err
		}
	}
}
