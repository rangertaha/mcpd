package wincon

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/rangertaha/mcpd/internal/wincon/wintest"
)

func TestREPL(t *testing.T) {
	if wintest.PwshPath() == "" {
		t.Skip("pwsh not installed")
	}
	ctx := context.Background()
	w := wintest.NewWinRM(t, "admin", "s3cret")
	host, port := w.Addr()
	m := New(secrets(map[string]string{"pw": "s3cret"}), time.Minute)
	defer m.Close()
	tg := Target{Host: host, Port: port, User: "admin", PasswordSecret: "pw", Auth: "basic", CertPin: Fingerprint(w.Cert.Leaf)}

	r, err := m.NewREPL(ctx, tg)
	if err != nil || r.Cwd == "" || !strings.HasPrefix(r.Prompt(), "PS "+host+":") {
		t.Fatalf("new: %v %+v", err, r)
	}
	dir := t.TempDir()
	in := strings.NewReader("Set-Location " + psQuote(dir) + "\n(Get-Location).Path\n\nWrite-Error oops\nexit 5\nnot reached\n")
	var out, errb bytes.Buffer
	code, err := r.Interact(ctx, in, &out, &errb, nil)
	if err != nil || code != 5 {
		t.Fatalf("interact: %v %d", err, code)
	}
	if r.Cwd != dir || !strings.Contains(out.String(), "PS "+host+":"+dir+"> ") || !strings.Contains(out.String(), "> "+dir+"\n") {
		t.Fatalf("cwd not kept: %s\n%s", r.Cwd, out.String())
	}
	if !strings.Contains(errb.String(), "oops") || strings.Contains(out.String(), "not reached") {
		t.Fatalf("stderr: %q", errb.String())
	}

	// EOF ends the session with the last line's status.
	out.Reset()
	code, err = r.Interact(ctx, strings.NewReader("pwsh -NoProfile -Command 'exit 2'\n"), &out, io.Discard, nil)
	if err != nil || code != 2 {
		t.Fatalf("eof: %v %d", err, code)
	}

	// An interrupt cancels the running line; the session goes on.
	pr, pw := io.Pipe()
	intr := make(chan struct{}, 1)
	errb.Reset()
	done := make(chan int)
	go func() {
		c, _ := r.Interact(ctx, pr, io.Discard, &errb, intr)
		done <- c
	}()
	pw.Write([]byte("Start-Sleep 30\n"))
	time.Sleep(1500 * time.Millisecond)
	intr <- struct{}{}
	pw.Write([]byte("exit 0\n"))
	select {
	case c := <-done:
		if c != 0 || !strings.Contains(errb.String(), "cancelled") {
			t.Fatalf("interrupt: %d %q", c, errb.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatal("interrupt did not cancel the line")
	}
}

// splitCwd never panics; the output it returns is a prefix of the input,
// and a found directory is one line.
func FuzzSplitCwd(f *testing.F) {
	const m = "@@MCPD-CWD@@abc@"
	f.Add("hello\r\n\r\n" + m + "C:\\Users\\x\r\n")
	f.Add(m)
	f.Add("x" + m + "a\nb")
	f.Add("")
	f.Fuzz(func(t *testing.T, out string) {
		o, cwd := splitCwd(out, m)
		if !strings.HasPrefix(out, o) {
			t.Fatalf("output %q not a prefix of %q", o, out)
		}
		if strings.ContainsAny(cwd, "\r\n") {
			t.Fatalf("cwd %q spans lines", cwd)
		}
	})
}
