package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

// Prompts and stdin reads end on Ctrl-C (the command's context) even
// while stdin stays silent.
func TestInputInterruptible(t *testing.T) {
	pr, pw := io.Pipe() // never written: a silent terminal
	defer pw.Close()
	ctx, cancel := context.WithCancel(context.Background())
	g := &globals{stdin: pr, stdout: io.Discard, stderr: io.Discard, ctx: ctx}
	time.AfterFunc(100*time.Millisecond, cancel)

	done := make(chan bool, 1)
	go func() { done <- g.confirm("Go on?") }()
	select {
	case ok := <-done:
		if ok {
			t.Fatal("interrupted prompt said yes")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("prompt ignored the interrupt")
	}
	if _, err := g.readValue("", ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("value read: %v", err)
	}
	if _, err := g.ask("Listen", "x"); !errors.Is(err, context.Canceled) {
		t.Fatalf("ask: %v", err)
	}
}

// Lines are read one per prompt: nothing is read ahead.
func TestReadLineOnDemand(t *testing.T) {
	g := &globals{stdin: strings.NewReader("y\nrest of input\n"), stdout: io.Discard, stderr: io.Discard}
	if !g.confirm("Go on?") {
		t.Fatal("yes not read")
	}
	if l, _ := g.readLine(); l != "rest of input\n" {
		t.Fatalf("next line %q", l)
	}
}

// Once interrupted, every later prompt ends at once, even with input
// waiting.
func TestReadLineAfterInterrupt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	g := &globals{stdin: strings.NewReader(strings.Repeat("y\n", 100)), stdout: io.Discard, stderr: io.Discard, ctx: ctx}
	for i := 0; i < 100; i++ {
		if g.confirm("Go on?") {
			t.Fatal("a prompt after the interrupt took a line")
		}
	}
}

// A question ended by Ctrl-C reports the interrupt, not a refusal, so
// the command exits 130 with "Interrupted.".
func TestDeclinedByInterrupt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	pr, pw := io.Pipe()
	defer pw.Close()
	g := &globals{stdin: pr, stdout: io.Discard, stderr: io.Discard, ctx: ctx}
	time.AfterFunc(50*time.Millisecond, cancel)
	if g.confirm("Go on?") {
		t.Fatal("yes")
	}
	if err := g.declined(); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted question: %v", err)
	}
	g2 := &globals{stdin: strings.NewReader("n\n"), stdout: io.Discard, stderr: io.Discard}
	if g2.confirm("Go on?") || !errors.Is(g2.declined(), errNotConfirmed) {
		t.Fatal("a no is a refusal")
	}
}

// An empty file is refused like empty piped input.
func TestReadValueEmptyFile(t *testing.T) {
	f := t.TempDir() + "/empty"
	if err := os.WriteFile(f, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	g := &globals{stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard}
	if v, err := g.readValue("", f); err == nil {
		t.Fatalf("empty file stored as %q", v)
	}
}

// Input over the limit is refused, not cut short and stored.
func TestReadAllOverLimit(t *testing.T) {
	g := &globals{stdin: strings.NewReader(strings.Repeat("a", 1<<20+1)), stdout: io.Discard, stderr: io.Discard}
	if v, err := g.readValue("", ""); err == nil {
		t.Fatalf("over-limit value stored, %d bytes", len(v))
	}
	g = &globals{stdin: strings.NewReader(strings.Repeat("a", 1<<20)), stdout: io.Discard, stderr: io.Discard}
	if v, err := g.readValue("", ""); err != nil || len(v) != 1<<20 {
		t.Fatalf("value at the limit: %d %v", len(v), err)
	}
}
