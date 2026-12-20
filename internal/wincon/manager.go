package wincon

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/masterzen/winrm"
)

// SecretFunc returns the value of a named secret, for a host whose target
// author labels (Target.Author).
type SecretFunc func(ctx context.Context, author, name string) (string, error)

// Limits.
const (
	MaxOutput = 16 << 20
	MaxFile   = 64 << 20
)

// Manager keeps one WinRM client per target and closes idle ones.
type Manager struct {
	secret SecretFunc
	idle   time.Duration

	mu      sync.Mutex
	clients map[string]*client
	closed  bool
	stop    chan struct{}

	// Observe, if set, is told about every operation.
	Observe func(op string, d time.Duration, failed bool)
}

type client struct {
	target Target
	c      *winrm.Client
	opened time.Time
	used   time.Time
	busy   int
}

// Info describes a live client.
type Info struct {
	Key    string    `json:"key"`
	Target string    `json:"target"`
	Opened time.Time `json:"opened"`
	Used   time.Time `json:"used"`
}

// New returns a Manager; idle 0 means 10 minutes.
func New(secret SecretFunc, idle time.Duration) *Manager {
	if idle <= 0 {
		idle = 10 * time.Minute
	}
	m := &Manager{secret: secret, idle: idle, clients: map[string]*client{}, stop: make(chan struct{})}
	go func() {
		t := time.NewTicker(idle / 4)
		defer t.Stop()
		for {
			select {
			case <-m.stop:
				return
			case <-t.C:
				m.Reap(time.Now().Add(-m.idle))
			}
		}
	}()
	return m
}

func (m *Manager) observe(op string, start time.Time, err error) {
	if m.Observe != nil {
		m.Observe(op, time.Since(start), err != nil)
	}
}

// Reap drops clients unused since before.
func (m *Manager) Reap(before time.Time) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for k, c := range m.clients {
		if c.busy == 0 && c.used.Before(before) {
			delete(m.clients, k)
			n++
		}
	}
	return n
}

// List describes live clients.
func (m *Manager) List() []Info {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Info, 0, len(m.clients))
	for _, c := range m.clients {
		out = append(out, Info{Key: c.target.Key(), Target: c.target.String(), Opened: c.opened, Used: c.used})
	}
	return out
}

// Disconnect drops clients for t's endpoint.
func (m *Manager) Disconnect(t Target) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	found := false
	for k, c := range m.clients {
		if c.target.Addr() == t.Addr() {
			delete(m.clients, k)
			found = true
		}
	}
	return found
}

// Close drops every client and stops the reaper.
func (m *Manager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.closed {
		m.closed = true
		close(m.stop)
		m.clients = map[string]*client{}
	}
}

// pinConfig verifies the server certificate against pin. With no pin
// it refuses unless insecure; tofu records what it sees instead.
func pinConfig(pin string, insecure, tofu bool, seen *string) *tls.Config {
	return &tls.Config{
		InsecureSkipVerify: true, // mcpd:pinned: replaced by the pin check below
		MinVersion:         tls.VersionTLS12,
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			if len(raw) == 0 {
				return errors.New("server sent no certificate")
			}
			cert, err := x509.ParseCertificate(raw[0])
			if err != nil {
				return err
			}
			fp := Fingerprint(cert)
			if seen != nil {
				*seen = fp
			}
			switch {
			case pin != "" && fp != pin:
				return fmt.Errorf("certificate mismatch: got %s, pinned %s; the host was rebuilt or someone is intercepting the connection", fp, pin)
			case pin == "" && !insecure && !tofu:
				return fmt.Errorf("no pinned certificate (it presented %s); apply its rdp_host resource to pin it, or set insecure", fp)
			}
			return nil
		},
	}
}

// httpMargin is how much longer HTTP requests may take than a WinRM
// operation.
const httpMargin = 30 * time.Second

func (m *Manager) newClient(ctx context.Context, t Target, tofu bool, seen *string) (*winrm.Client, error) {
	pw, err := m.secret(ctx, t.Author, t.PasswordSecret)
	if err != nil {
		return nil, fmt.Errorf("password: %w", err)
	}
	timeout, _ := t.timeout()
	// The HTTP timeout must outlast WinRM's operation timeout, or long-poll
	// receives race it and long commands fail at random.
	ep := &winrm.Endpoint{Host: t.Host, Port: t.port(), HTTPS: !t.HTTP, Timeout: timeout + httpMargin}
	if !t.HTTP {
		ep.Insecure = true // chain checks are replaced by the pin in TLSConfig
		ep.TLSConfig = pinConfig(t.CertPin, t.Insecure, tofu, seen)
	}
	p := *winrm.DefaultParameters // a copy: the default is a shared pointer
	params := &p
	params.Timeout = "PT" + strconv.Itoa(int(timeout.Seconds())) + "S"
	user := t.User
	if t.Auth != "basic" {
		if t.Domain != "" {
			user = t.Domain + `\` + t.User
		}
		params.TransportDecorator = func() winrm.Transporter { return &winrm.ClientNTLM{} }
	}
	return winrm.NewClientWithParameters(ep, user, pw, params)
}

func (m *Manager) acquire(ctx context.Context, t Target) (*client, func(), error) {
	if err := t.Validate(); err != nil {
		return nil, nil, err
	}
	key := t.Key()
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, nil, errors.New("connection manager is closed")
	}
	c, ok := m.clients[key]
	if !ok {
		m.mu.Unlock()
		wc, err := m.newClient(ctx, t, false, nil)
		if err != nil {
			return nil, nil, err
		}
		m.mu.Lock()
		if c, ok = m.clients[key]; !ok {
			c = &client{target: t, c: wc, opened: time.Now()}
			m.clients[key] = c
		}
	}
	c.busy++
	c.used = time.Now()
	m.mu.Unlock()
	var once sync.Once
	return c, func() {
		once.Do(func() {
			m.mu.Lock()
			c.busy--
			c.used = time.Now()
			m.mu.Unlock()
		})
	}, nil
}

// ExecRequest is one command.
type ExecRequest struct {
	Command string
	Shell   string // powershell (default) or cmd
	Stdin   string
	Timeout time.Duration
	// MaxOutput is how many bytes of stdout and of stderr are kept
	// (default 1 MiB).
	MaxOutput int
}

// ExecResult is a command's outcome; a non-zero exit is not an error.
type ExecResult struct {
	Target    string `json:"target"`
	Command   string `json:"command"`
	ExitCode  int    `json:"exit_code"`
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	Truncated bool   `json:"truncated,omitempty"`
	TimedOut  bool   `json:"timed_out,omitempty"`
	Millis    int64  `json:"millis"`
}

type capped struct {
	buf  bytes.Buffer // a named field: an embedded Buffer's ReadFrom would let io.Copy skip the cap
	max  int
	over bool
}

func (c *capped) Write(p []byte) (int, error) {
	if room := c.max - c.buf.Len(); room < len(p) {
		c.over = true
		if room > 0 {
			c.buf.Write(p[:room])
		}
		return len(p), nil
	}
	return c.buf.Write(p)
}

func (c *capped) String() string { return c.buf.String() }

// Check connects over HTTPS, accepting the certificate on this first
// contact, runs a trivial command and returns the certificate's pin.
func (m *Manager) Check(ctx context.Context, t Target) (string, error) {
	if err := t.Validate(); err != nil {
		return "", err
	}
	var seen string
	c, err := m.newClient(ctx, t, true, &seen)
	if err != nil {
		return "", err
	}
	if _, err := c.RunWithContext(ctx, "echo ok", &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		return "", fmt.Errorf("winrm %s: %w", t, err)
	}
	return seen, nil
}

// Exec runs one command.
func (m *Manager) Exec(ctx context.Context, t Target, r ExecRequest) (*ExecResult, error) {
	start := time.Now()
	res, err := m.exec(ctx, t, r)
	m.observe("winrm_exec", start, err)
	return res, err
}

func (m *Manager) exec(ctx context.Context, t Target, r ExecRequest) (*ExecResult, error) {
	if strings.TrimSpace(r.Command) == "" {
		return nil, errors.New("command is empty")
	}
	c, release, err := m.acquire(ctx, t)
	if err != nil {
		return nil, err
	}
	defer release()
	line := r.Command
	switch r.Shell {
	case "", "powershell":
		line = winrm.Powershell(r.Command)
	case "cmd":
	default:
		return nil, fmt.Errorf("shell %q: want powershell or cmd", r.Shell)
	}
	if r.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, r.Timeout)
		defer cancel()
	}
	limit := r.MaxOutput
	if limit <= 0 {
		limit = 1 << 20
	}
	stdout, stderr := &capped{max: limit}, &capped{max: limit}
	res := &ExecResult{Target: t.String(), Command: r.Command}
	begin := time.Now()
	var stdin *strings.Reader
	if r.Stdin != "" {
		stdin = strings.NewReader(r.Stdin)
	}
	var code int
	if stdin != nil {
		code, err = c.c.RunWithContextWithInput(ctx, line, stdout, stderr, stdin)
	} else {
		code, err = c.c.RunWithContext(ctx, line, stdout, stderr)
	}
	res.Millis = time.Since(begin).Milliseconds()
	res.Stdout, res.Stderr, res.ExitCode = stdout.String(), stderr.String(), code
	res.Truncated = stdout.over || stderr.over
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			res.TimedOut, res.ExitCode = true, -1
			return res, nil
		}
		if ctx.Err() != nil {
			res.ExitCode = -1 // cut short: the command did not succeed
		}
		var ne net.Error
		if errors.As(err, &ne) {
			m.Disconnect(t)
		}
		return res, fmt.Errorf("winrm %s: %w", t, err)
	}
	return res, nil
}

// legacyMove makes uploads take the Windows PowerShell 5.1 path even
// where the overwrite overload exists, so tests run it under pwsh 7.
var legacyMove = false

func psBool(b bool) string {
	if b {
		return "$true"
	}
	return "$false"
}

// psQuote quotes s as a PowerShell literal string.
// PSQuote makes s a PowerShell single-quoted literal. PowerShell treats
// U+2018, U+2019, U+201A and U+201B as single quotes too, so each of the
// five is doubled: doubling any one of them yields it literally.
func PSQuote(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('\'')
	for _, r := range s {
		if IsPSQuote(r) {
			b.WriteRune(r)
		}
		b.WriteRune(r)
	}
	b.WriteByte('\'')
	return b.String()
}

// IsPSQuote reports whether PowerShell reads r as a single quote.
func IsPSQuote(r rune) bool {
	switch r {
	case '\'', '\u2018', '\u2019', '\u201A', '\u201B':
		return true
	}
	return false
}

func psQuote(s string) string { return PSQuote(s) }

// FileInfo describes a remote file.
type FileInfo struct {
	Target string `json:"target"`
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256,omitempty"`
}

// Upload writes content to path: streamed to a temporary file over
// stdin, then moved into place in one step.
func (m *Manager) Upload(ctx context.Context, t Target, path string, content []byte) (*FileInfo, error) {
	if path == "" {
		return nil, errors.New("path is empty")
	}
	if len(content) > MaxFile {
		return nil, fmt.Errorf("file is %d bytes; the limit is %d", len(content), MaxFile)
	}
	// A temp name of its own, so concurrent uploads to one path do not
	// write each other's temp file; removed if anything fails. The hash
	// is of what this upload wrote, read before another can replace it.
	script := fmt.Sprintf(`$ErrorActionPreference='Stop'; $p=%s; $t=$p+'.mcpd-'+%s; `+
		`if (Test-Path -LiteralPath $p -PathType Container) { throw "$p is a directory" }; `+
		`try { [IO.File]::WriteAllBytes($t,[Convert]::FromBase64String([Console]::In.ReadToEnd().Trim())); `+
		`$h=(Get-FileHash -Algorithm SHA256 -LiteralPath $t).Hash; `+
		// One replacing move, not Move-Item -Force (delete, then move),
		// which concurrent uploads to one path race. Windows PowerShell
		// 5.1 (.NET Framework) has no overwrite overload: a plain Move
		// (which only creates, atomically), and if the file is there,
		// Replace. Its backup argument must be a real null: PowerShell
		// passes $null to a string parameter as "", which Replace refuses.
		`$ow=[IO.File].GetMethod('Move',[type[]]@([string],[string],[bool])); `+
		`if ($ow -and -not %s) { [IO.File]::Move($t,$p,$true) } `+
		`else { try { [IO.File]::Move($t,$p) } catch { if (Test-Path -LiteralPath $p -PathType Leaf) { [IO.File]::Replace($t,$p,[NullString]::Value) } else { throw } } } `+
		`} finally { if (Test-Path -LiteralPath $t) { Remove-Item -Force -LiteralPath $t } }; $h`, psQuote(path), psQuote(nonce()), psBool(legacyMove))
	res, err := m.Exec(ctx, t, ExecRequest{Command: script, Stdin: base64.StdEncoding.EncodeToString(content) + "\r\n"})
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		return nil, fmt.Errorf("upload %s:%s: %s", t, path, strings.TrimSpace(res.Stderr))
	}
	sum := strings.ToLower(strings.TrimSpace(res.Stdout))
	if want := Sum(content); sum != want {
		return nil, fmt.Errorf("upload %s:%s: hash %s after writing, want %s", t, path, sum, want)
	}
	return &FileInfo{Target: t.String(), Path: path, Size: int64(len(content)), SHA256: sum}, nil
}

// Download reads path, refusing files larger than max (0: MaxFile).
func (m *Manager) Download(ctx context.Context, t Target, path string, max int64) ([]byte, *FileInfo, error) {
	if max <= 0 || max > MaxFile {
		max = MaxFile
	}
	script := fmt.Sprintf(`$ErrorActionPreference='Stop'; $p=%s; $n=(Get-Item -LiteralPath $p).Length; `+
		`if ($n -gt %d) { [Console]::Error.WriteLine("file is $n bytes; the limit is %d"); exit 3 }; `+
		`"$n"; [Convert]::ToBase64String([IO.File]::ReadAllBytes($p))`, psQuote(path), max, max)
	// Room for the whole file in base64, plus the length line.
	res, err := m.Exec(ctx, t, ExecRequest{Command: script, MaxOutput: int(max/3+1)*4 + 64})
	if err != nil {
		return nil, nil, err
	}
	if res.ExitCode != 0 {
		return nil, nil, fmt.Errorf("%s:%s: %s", t, path, strings.TrimSpace(res.Stderr))
	}
	if res.Truncated {
		return nil, nil, fmt.Errorf("%s:%s: the file was cut off in transfer", t, path)
	}
	size, data, _ := strings.Cut(strings.TrimSpace(res.Stdout), "\n")
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(data))
	if err != nil {
		return nil, nil, fmt.Errorf("%s:%s: %w", t, path, err)
	}
	if n, err := strconv.ParseInt(strings.TrimSpace(size), 10, 64); err != nil || n != int64(len(b)) {
		return nil, nil, fmt.Errorf("%s:%s: got %d bytes of %s", t, path, len(b), strings.TrimSpace(size))
	}
	return b, &FileInfo{Target: t.String(), Path: path, Size: int64(len(b)), SHA256: Sum(b)}, nil
}

// Remove deletes path; a missing file is not an error.
func (m *Manager) Remove(ctx context.Context, t Target, path string) error {
	res, err := m.Exec(ctx, t, ExecRequest{Command: fmt.Sprintf(`Remove-Item -Force -ErrorAction SilentlyContinue -LiteralPath %s; exit 0`, psQuote(path))})
	if err == nil && res.ExitCode != 0 {
		err = fmt.Errorf("remove %s:%s: %s", t, path, strings.TrimSpace(res.Stderr))
	}
	return err
}

// Exists reports whether path exists, with its hash when it does.
func (m *Manager) Exists(ctx context.Context, t Target, path string) (string, bool, error) {
	res, err := m.Exec(ctx, t, ExecRequest{Command: fmt.Sprintf(`$p=%s; if (Test-Path -LiteralPath $p -PathType Leaf) { (Get-FileHash -Algorithm SHA256 -LiteralPath $p).Hash } else { 'MISSING' }`, psQuote(path))})
	if err != nil {
		return "", false, err
	}
	if res.TimedOut {
		return "", false, fmt.Errorf("check %s:%s: timed out", t, path)
	}
	out := strings.TrimSpace(res.Stdout)
	if res.ExitCode != 0 {
		return "", false, fmt.Errorf("check %s:%s: %s", t, path, strings.TrimSpace(res.Stderr))
	}
	if out == "MISSING" {
		return "", false, nil
	}
	sum := strings.ToLower(out)
	if !sha256Hex.MatchString(sum) {
		// A file it cannot read (locked, denied) gives no hash: say so,
		// rather than report a file with an empty hash.
		msg := strings.TrimSpace(res.Stderr)
		if msg == "" {
			msg = "no hash read"
		}
		return "", false, fmt.Errorf("check %s:%s: %s", t, path, msg)
	}
	return sum, true, nil
}

var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)
