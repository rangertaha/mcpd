package wincon

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

const cwdMarker = "@@MCPD-CWD@@"

// REPL is a line-by-line PowerShell session over WinRM. WinRM has no
// terminal, so each line runs as its own command; the working directory
// carries over.
type REPL struct {
	m    *Manager
	t    Target
	Cwd  string
	Last int // exit code of the last line
}

// NewREPL starts a session in the user's home directory.
func (m *Manager) NewREPL(ctx context.Context, t Target) (*REPL, error) {
	res, err := m.Exec(ctx, t, ExecRequest{Command: "(Get-Location).Path"})
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		return nil, fmt.Errorf("%s: %s", t, strings.TrimSpace(res.Stderr))
	}
	return &REPL{m: m, t: t, Cwd: strings.TrimSpace(res.Stdout)}, nil
}

// Prompt is shown before each line.
func (r *REPL) Prompt() string { return fmt.Sprintf("PS %s:%s> ", r.t.Host, r.Cwd) }

// Run runs one line and returns its output.
func (r *REPL) Run(ctx context.Context, line string) (stdout, stderr string, err error) {
	script := "Set-Location -LiteralPath " + psQuote(r.Cwd) + "\n" +
		"try {\n" + line + "\n} finally { [Console]::Out.WriteLine(); [Console]::Out.WriteLine('" + cwdMarker + "' + (Get-Location).Path) }\n" +
		"if ($LASTEXITCODE) { exit $LASTEXITCODE }"
	res, err := r.m.Exec(ctx, r.t, ExecRequest{Command: script})
	if err != nil {
		return "", "", err
	}
	out := res.Stdout
	if i := strings.LastIndex(out, cwdMarker); i >= 0 {
		rest := strings.TrimRight(out[i+len(cwdMarker):], "\r\n")
		out = strings.TrimSuffix(strings.TrimSuffix(out[:i], "\n"), "\r")
		if rest != "" {
			r.Cwd = rest
		}
	}
	r.Last = res.ExitCode
	if res.TimedOut {
		r.Last = 130
	}
	return out, res.Stderr, nil
}

// Interact reads lines from in until EOF or "exit [N]", printing output
// as each line finishes. interrupt cancels the line being run, not the
// session. It returns the exit code to report.
func (r *REPL) Interact(ctx context.Context, in io.Reader, out, errw io.Writer, interrupt <-chan struct{}) (int, error) {
	lines := make(chan string)
	readErr := make(chan error, 1)
	go func() {
		sc := bufio.NewScanner(in)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			lines <- sc.Text()
		}
		readErr <- sc.Err()
		close(lines)
	}()
	for {
		fmt.Fprint(out, r.Prompt())
		var line string
		select {
		case <-ctx.Done():
			return 130, ctx.Err()
		case <-interrupt:
			fmt.Fprintln(out)
			continue
		case l, ok := <-lines:
			if !ok {
				fmt.Fprintln(out)
				if err := <-readErr; err != nil {
					return r.Last, err
				}
				return r.Last, nil
			}
			line = strings.TrimSpace(l)
		}
		switch {
		case line == "":
			continue
		case line == "exit" || strings.HasPrefix(line, "exit "):
			code := r.Last
			if n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "exit"))); err == nil {
				code = n
			}
			return code, nil
		}
		lctx, cancel := context.WithCancel(ctx)
		stop := make(chan struct{})
		go func() {
			select {
			case <-interrupt:
				cancel()
			case <-stop:
			}
		}()
		stdout, stderr, err := r.Run(lctx, line)
		close(stop)
		interrupted := lctx.Err() != nil && ctx.Err() == nil
		cancel()
		switch {
		case interrupted:
			fmt.Fprintln(errw, "^C (command cancelled)")
			r.Last = 130
		case err != nil:
			if errors.Is(err, context.Canceled) && ctx.Err() != nil {
				return 130, ctx.Err()
			}
			fmt.Fprintln(errw, "error:", err)
			r.Last = 1
		default:
			if stdout != "" {
				fmt.Fprintln(out, stdout)
			}
			if s := strings.TrimRight(stderr, "\r\n"); s != "" {
				fmt.Fprintln(errw, s)
			}
		}
	}
}
