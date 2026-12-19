package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"golang.org/x/term"
)

// lineReader reads stdin a line at a time, only when asked, so a prompt
// can give up on Ctrl-C (the command's context) while the read blocks.
type lineReader struct {
	once sync.Once
	req  chan struct{}
	res  chan lineResult
}

type lineResult struct {
	line string
	err  error
}

// readLine reads one line from stdin, or returns the context's error
// once the command is interrupted.
func (g *globals) readLine() (string, error) {
	g.lines.once.Do(func() {
		g.lines.req, g.lines.res = make(chan struct{}), make(chan lineResult, 1)
		go func() {
			r := bufio.NewReader(g.stdin)
			for range g.lines.req {
				line, err := r.ReadString('\n')
				g.lines.res <- lineResult{line, err}
			}
		}()
	})
	ctx := g.context()
	if err := ctx.Err(); err != nil {
		// select picks at random among ready cases: once interrupted,
		// no prompt may take a line.
		return "", err
	}
	select {
	case g.lines.req <- struct{}{}:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	select {
	case r := <-g.lines.res:
		return r.line, r.err
	case <-ctx.Done():
		fmt.Fprintln(g.stderr)
		return "", ctx.Err()
	}
}

func (g *globals) context() context.Context {
	if g.ctx != nil {
		return g.ctx
	}
	return context.Background()
}

// readAll reads all of stdin, giving up on Ctrl-C. More than limit bytes
// is an error, never a silently cut value.
func (g *globals) readAll(limit int64) ([]byte, error) {
	type result struct {
		b   []byte
		err error
	}
	done := make(chan result, 1)
	go func() {
		b, err := io.ReadAll(io.LimitReader(g.stdin, limit+1))
		if err == nil && int64(len(b)) > limit {
			b, err = nil, fmt.Errorf("input is over the %d MiB limit", limit>>20)
		}
		done <- result{b, err}
	}()
	ctx := g.context()
	select {
	case r := <-done:
		return r.b, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// readValue returns a secret or other value from --value, --file, or
// stdin. On a terminal it prompts and reads without echoing the value.
func (g *globals) readValue(value, file string) (string, error) {
	switch {
	case value != "":
		return value, nil
	case file != "":
		b, err := os.ReadFile(file)
		if err != nil {
			return "", err
		}
		v := strings.TrimRight(string(b), "\r\n")
		if v == "" {
			return "", fmt.Errorf("%s is empty", file)
		}
		return v, nil
	}
	if f, ok := g.stdin.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		return g.readHidden(int(f.Fd()))
	}
	b, err := g.readAll(1 << 20)
	if err != nil {
		return "", err
	}
	v := strings.TrimRight(string(b), "\r\n")
	if v == "" {
		return "", errors.New("no value: pass --value, --file, or pipe it on stdin")
	}
	return v, nil
}

// readHidden prompts and reads a line from the terminal without echo. On
// Ctrl-C the terminal's settings are put back before returning.
func (g *globals) readHidden(fd int) (string, error) {
	state, err := term.GetState(fd)
	if err != nil {
		return "", err
	}
	fmt.Fprint(g.stderr, "Value (not shown): ")
	type result struct {
		b   []byte
		err error
	}
	done := make(chan result, 1)
	go func() {
		b, err := term.ReadPassword(fd)
		done <- result{b, err}
	}()
	ctx := g.context()
	select {
	case r := <-done:
		fmt.Fprintln(g.stderr)
		if r.err != nil {
			return "", r.err
		}
		if len(r.b) == 0 {
			return "", errors.New("no value given")
		}
		return string(r.b), nil
	case <-ctx.Done():
		_ = term.Restore(fd, state)
		fmt.Fprintln(g.stderr)
		return "", ctx.Err()
	}
}
