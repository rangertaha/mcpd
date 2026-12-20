package wincon

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/masterzen/winrm"
	"github.com/zclconf/go-cty/cty"

	"github.com/rangertaha/mcpd/internal/wincon/wintest"
)

func secrets(m map[string]string) SecretFunc {
	return func(_ context.Context, _, name string) (string, error) {
		if v, ok := m[name]; ok {
			return v, nil
		}
		return "", errNoSecret(name)
	}
}

type errNoSecret string

func (e errNoSecret) Error() string { return "no secret " + string(e) }

func TestValidate(t *testing.T) {
	ok := Target{Host: "h", User: "u", PasswordSecret: "p"}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	if ok.Addr() != "h:5986" {
		t.Fatal(ok.Addr())
	}
	bad := map[string]Target{
		"host":       {User: "u", PasswordSecret: "p"},
		"user":       {Host: "h", PasswordSecret: "p"},
		"secret":     {Host: "h", User: "u"},
		"plain HTTP": {Host: "h", User: "u", PasswordSecret: "p", HTTP: true},
		"auth":       {Host: "h", User: "u", PasswordSecret: "p", Auth: "kerberos"},
		"sha256":     {Host: "h", User: "u", PasswordSecret: "p", CertPin: "abc"},
		"duration":   {Host: "h", User: "u", PasswordSecret: "p", Timeout: "soon"},
	}
	for want, tg := range bad {
		if err := tg.Validate(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
	http := Target{Host: "h", User: "u", PasswordSecret: "p", HTTP: true, Insecure: true}
	if err := http.Validate(); err != nil || http.Addr() != "h:5985" {
		t.Fatal(err, http.Addr())
	}
	d := Target{Host: "h", Port: 1, User: "u", Domain: "CORP", PasswordSecret: "p", Auth: "basic", CertPin: "sha256:00", Timeout: "5s"}
	back, err := FromValue(d.Value())
	if err != nil || back != d || d.String() != `CORP\u@h:1` {
		t.Fatalf("%+v %v %s", back, err, d.String())
	}
	if _, err := FromValue(cty.NullVal(Type)); err == nil {
		t.Fatal("null accepted")
	}
}

func TestRDPProbe(t *testing.T) {
	ctx := context.Background()
	r := wintest.NewRDP(t)
	info, err := ProbeRDP(ctx, "127.0.0.1", r.Port(), "", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !info.NLA || info.Security != "nla" || info.CertSubject != "rdp.test" || !strings.HasPrefix(info.CertPin, "sha256:") {
		t.Fatalf("%+v", info)
	}
	if _, err := ProbeRDP(ctx, "127.0.0.1", r.Port(), info.CertPin, 0); err != nil {
		t.Fatalf("pinned: %v", err)
	}
	if _, err := ProbeRDP(ctx, "127.0.0.1", r.Port(), "sha256:00", 0); err == nil || !strings.Contains(err.Error(), "mismatch") {
		t.Fatalf("mismatch: %v", err)
	}
	r.SetSelect(1)
	if info, err := ProbeRDP(ctx, "127.0.0.1", r.Port(), "", 0); err != nil || info.NLA || info.Security != "tls" {
		t.Fatalf("tls: %+v %v", info, err)
	}
	r.SetSelect(0)
	if _, err := ProbeRDP(ctx, "127.0.0.1", r.Port(), "", 0); err == nil || !strings.Contains(err.Error(), "legacy") {
		t.Fatalf("legacy: %v", err)
	}
	r.SetSelect(-1)
	if _, err := ProbeRDP(ctx, "127.0.0.1", r.Port(), "", 0); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("failure: %v", err)
	}
	r.Listener.Close()
	if _, err := ProbeRDP(ctx, "127.0.0.1", r.Port(), "", time.Second); err == nil {
		t.Fatal("closed port")
	}
}

func TestWinRM(t *testing.T) {
	if wintest.PwshPath() == "" {
		t.Skip("pwsh not installed")
	}
	ctx := context.Background()
	w := wintest.NewWinRM(t, "admin", "s3cret")
	host, port := w.Addr()
	m := New(secrets(map[string]string{"pw": "s3cret", "bad": "nope"}), time.Minute)
	defer m.Close()
	var opsMu sync.Mutex
	var ops []string
	m.Observe = func(op string, _ time.Duration, _ bool) { opsMu.Lock(); ops = append(ops, op); opsMu.Unlock() }
	tg := Target{Host: host, Port: port, User: "admin", PasswordSecret: "pw", Auth: "basic"}

	// Unpinned certificates are refused; Check pins on first contact.
	if _, err := m.Exec(ctx, tg, ExecRequest{Command: "'hi'"}); err == nil || !strings.Contains(err.Error(), "no pinned certificate") {
		t.Fatalf("unpinned: %v", err)
	}
	m.Disconnect(tg)
	pin, err := m.Check(ctx, tg)
	if err != nil || pin != Fingerprint(w.Cert.Leaf) {
		t.Fatalf("check: %s %v", pin, err)
	}
	tg.CertPin = pin

	res, err := m.Exec(ctx, tg, ExecRequest{Command: "Write-Output ('a'+'b'); [Console]::Error.WriteLine('warn'); exit 3"})
	if err != nil || strings.TrimSpace(res.Stdout) != "ab" || !strings.Contains(res.Stderr, "warn") || res.ExitCode != 3 {
		t.Fatalf("exec: %+v %v", res, err)
	}
	if res, err := m.Exec(ctx, tg, ExecRequest{Command: "echo from-cmd", Shell: "cmd"}); err != nil || strings.TrimSpace(res.Stdout) != "from-cmd" {
		t.Fatalf("cmd: %+v %v", res, err)
	}
	if res, err := m.Exec(ctx, tg, ExecRequest{Command: "[Console]::In.ReadToEnd().Trim().ToUpper()", Stdin: "quiet\n"}); err != nil || strings.TrimSpace(res.Stdout) != "QUIET" {
		t.Fatalf("stdin: %+v %v", res, err)
	}
	if _, err := m.Exec(ctx, tg, ExecRequest{Command: "x", Shell: "bash"}); err == nil {
		t.Fatal("bad shell accepted")
	}
	if res, err := m.Exec(ctx, tg, ExecRequest{Command: "Start-Sleep 20", Timeout: 1500 * time.Millisecond}); err != nil || !res.TimedOut {
		t.Fatalf("timeout: %+v %v", res, err)
	}
	if len(m.List()) != 1 {
		t.Fatalf("clients %v", m.List())
	}

	// Files.
	dir := t.TempDir()
	path := dir + "/it's here.bin"
	data := []byte{0, 1, 2, 'x', 0xff}
	fi, err := m.Upload(ctx, tg, path, data)
	if err != nil || fi.SHA256 != Sum(data) || fi.Size != 5 {
		t.Fatalf("upload: %+v %v", fi, err)
	}
	got, info, err := m.Download(ctx, tg, path, 0)
	if err != nil || string(got) != string(data) || info.SHA256 != Sum(data) {
		t.Fatalf("download: %q %v", got, err)
	}
	// Concurrent uploads to one path each write their own temp file, and
	// a failed upload leaves none behind.
	for round := 0; round < 3; round++ {
		var wg sync.WaitGroup
		errs := make([]error, 8)
		for i := range errs {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				_, errs[i] = m.Upload(ctx, tg, dir+"/same.txt", bytes.Repeat([]byte{byte('a' + i)}, 200000))
			}(i)
		}
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("concurrent upload %d (round %d): %v", i, round, err)
			}
		}
	}
	if err := os.Mkdir(dir+"/adir", 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Upload(ctx, tg, dir+"/adir", data); err == nil {
		t.Fatal("upload over a directory succeeded")
	}
	if left, _ := filepath.Glob(dir + "/*.mcpd-*"); len(left) != 0 || func() bool { e, _ := os.ReadDir(dir + "/adir"); return len(e) > 0 }() {
		t.Fatalf("temp files left: %v", left)
	}
	// Output past the cap is cut, and says so.
	if res, err := m.Exec(ctx, tg, ExecRequest{Command: "'x' * 3000000", MaxOutput: 1000}); err != nil || len(res.Stdout) != 1000 || !res.Truncated {
		t.Fatalf("cap: %d bytes, truncated=%v, %v", len(res.Stdout), res.Truncated, err)
	}
	// Larger than the 1 MiB command output cap once base64 encoded.
	big := make([]byte, 2<<20)
	for i := range big {
		big[i] = byte(i * 7)
	}
	bigPath := dir + "/big.bin"
	if err := os.WriteFile(bigPath, big, 0o644); err != nil {
		t.Fatal(err)
	}
	if got, _, err := m.Download(ctx, tg, bigPath, 0); err != nil || len(got) != len(big) || Sum(got) != Sum(big) {
		t.Fatalf("big download: %d bytes, %v", len(got), err)
	}
	if _, _, err := m.Download(ctx, tg, path, 2); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("limit: %v", err)
	}
	if sum, ok, err := m.Exists(ctx, tg, path); err != nil || !ok || sum != Sum(data) {
		t.Fatalf("exists: %s %v %v", sum, ok, err)
	}
	if err := m.Remove(ctx, tg, path); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := m.Exists(ctx, tg, path); err != nil || ok {
		t.Fatalf("removed: %v %v", ok, err)
	}
	// A file it cannot read is an error, not a file with no hash.
	locked := dir + "/locked.bin"
	if err := os.WriteFile(locked, data, 0o000); err != nil {
		t.Fatal(err)
	}
	if sum, ok, err := m.Exists(ctx, tg, locked); err == nil {
		t.Fatalf("unreadable file: sum %q, exists %v", sum, ok)
	}
	if err := m.Remove(ctx, tg, path); err != nil {
		t.Fatalf("remove missing: %v", err)
	}

	// Wrong pin, wrong password.
	wrong := tg
	wrong.CertPin = "sha256:00"
	if _, err := m.Exec(ctx, wrong, ExecRequest{Command: "'x'"}); err == nil || !strings.Contains(err.Error(), "mismatch") {
		t.Fatalf("pin mismatch: %v", err)
	}
	badpw := tg
	badpw.PasswordSecret = "bad"
	if _, err := m.Exec(ctx, badpw, ExecRequest{Command: "'x'"}); err == nil {
		t.Fatal("bad password accepted")
	}
	opsMu.Lock()
	nops := len(ops)
	opsMu.Unlock()
	if nops == 0 {
		t.Fatal("no metrics observed")
	}
	if n := m.Reap(time.Now().Add(time.Hour)); n == 0 || len(m.List()) != 0 {
		t.Fatalf("reap %d", n)
	}
	m.Close()
	if _, err := m.Exec(ctx, tg, ExecRequest{Command: "'x'"}); err == nil {
		t.Fatal("closed manager ran a command")
	}
}

// Building a client must not change the library's shared defaults: an
// NTLM client would otherwise make later basic-auth clients use NTLM.
func TestClientParamsAreCopies(t *testing.T) {
	before := *winrm.DefaultParameters
	m := New(secrets(map[string]string{"pw": "x"}), time.Minute)
	defer m.Close()
	var seen string
	for _, tg := range []Target{
		{Host: "h", User: "u", PasswordSecret: "pw", Auth: "ntlm", Timeout: "5s"},
		{Host: "h", User: "u", PasswordSecret: "pw", Auth: "basic", Timeout: "90s"},
	} {
		if _, err := m.newClient(context.Background(), tg, true, &seen); err != nil {
			t.Fatal(err)
		}
	}
	after := *winrm.DefaultParameters
	if after.Timeout != before.Timeout || (after.TransportDecorator == nil) != (before.TransportDecorator == nil) {
		t.Fatalf("defaults changed: %+v -> %+v", before, after)
	}
}

// A command cut short by cancellation never reports exit code 0.
func TestWinRMCancelNotSuccess(t *testing.T) {
	if wintest.PwshPath() == "" {
		t.Skip("pwsh not installed")
	}
	w := wintest.NewWinRM(t, "admin", "s3cret")
	host, port := w.Addr()
	m := New(secrets(map[string]string{"pw": "s3cret"}), time.Minute)
	defer m.Close()
	tg := Target{Host: host, Port: port, User: "admin", PasswordSecret: "pw", Auth: "basic"}
	pin, err := m.Check(context.Background(), tg)
	if err != nil {
		t.Fatal(err)
	}
	tg.CertPin = pin
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(500*time.Millisecond, cancel)
	res, err := m.Exec(ctx, tg, ExecRequest{Command: "Start-Sleep -Seconds 20"})
	if err == nil || res == nil || res.ExitCode == 0 {
		t.Fatalf("cancelled command: %+v %v", res, err)
	}
	// The same with input on stdin, which takes another path.
	ctx, cancel = context.WithCancel(context.Background())
	time.AfterFunc(500*time.Millisecond, cancel)
	res, err = m.Exec(ctx, tg, ExecRequest{Command: "Start-Sleep -Seconds 20", Stdin: "x\n"})
	if err == nil || res == nil || res.ExitCode == 0 {
		t.Fatalf("cancelled command with input: %+v %v", res, err)
	}
}

// The Windows PowerShell 5.1 move (no overwrite overload) creates,
// overwrites, and survives concurrent uploads to one path.
func TestWinRMLegacyMove(t *testing.T) {
	if wintest.PwshPath() == "" {
		t.Skip("pwsh not installed")
	}
	legacyMove = true
	defer func() { legacyMove = false }()
	w := wintest.NewWinRM(t, "admin", "s3cret")
	host, port := w.Addr()
	m := New(secrets(map[string]string{"pw": "s3cret"}), time.Minute)
	defer m.Close()
	tg := Target{Host: host, Port: port, User: "admin", PasswordSecret: "pw", Auth: "basic"}
	ctx := context.Background()
	pin, err := m.Check(ctx, tg)
	if err != nil {
		t.Fatal(err)
	}
	tg.CertPin = pin
	dir := t.TempDir()
	for _, v := range []string{"first", "second"} {
		if _, err := m.Upload(ctx, tg, dir+"/f.txt", []byte(v)); err != nil {
			t.Fatalf("upload %s: %v", v, err)
		}
		if b, _ := os.ReadFile(dir + "/f.txt"); string(b) != v {
			t.Fatalf("after %s: %q", v, b)
		}
	}
	for round := 0; round < 3; round++ {
		var wg sync.WaitGroup
		errs := make([]error, 8)
		for i := range errs {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				_, errs[i] = m.Upload(ctx, tg, fmt.Sprintf("%s/new%d.txt", dir, round), []byte{byte('a' + i)})
			}(i)
		}
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("concurrent first upload %d (round %d): %v", i, round, err)
			}
		}
	}
	if left, _ := filepath.Glob(dir + "/*.mcpd-*"); len(left) > 0 {
		t.Fatalf("temp files left: %v", left)
	}
}
