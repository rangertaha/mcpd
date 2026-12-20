package connect

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// SecretFunc returns the value of a named secret, for a host whose target
// author labels (Target.Author).
type SecretFunc func(ctx context.Context, author, name string) (string, error)

// Limits on what one command returns.
const (
	DefaultOutput = 1 << 20  // bytes of stdout and of stderr kept per command
	MaxOutput     = 16 << 20 // largest output a caller may ask for
	MaxFile       = 64 << 20 // largest file read or written in one call
)

// Manager owns every connection. It is safe for concurrent use.
type Manager struct {
	secret SecretFunc
	idle   time.Duration

	mu     sync.Mutex
	conns  map[string]*conn
	shells map[string]*Shell
	closed bool
	stop   chan struct{}

	// Observe, if set, is told about every operation.
	Observe func(op string, d time.Duration, failed bool)
}

type conn struct {
	key        string
	target     Target
	client     *ssh.Client
	jump       *ssh.Client // bastion, if any
	sftp       *sftp.Client
	sftpSess   *ssh.Session // the channel under sftp; closing it ends stuck calls
	hostKey    string
	bastionKey string
	opened     time.Time
	used       time.Time
	busy       int
	mu         sync.Mutex // guards sftp creation
}

// Info describes a live connection.
type Info struct {
	Key     string    `json:"key"`
	Target  string    `json:"target"`
	HostKey string    `json:"host_key"`
	Opened  time.Time `json:"opened"`
	Used    time.Time `json:"used"`
	Busy    int       `json:"busy"`
	Shells  []string  `json:"shells,omitempty"`
}

// New returns a Manager. Connections idle for longer than idle are
// closed (0 means 10 minutes).
func New(secret SecretFunc, idle time.Duration) *Manager {
	if idle <= 0 {
		idle = 10 * time.Minute
	}
	m := &Manager{secret: secret, idle: idle, conns: map[string]*conn{}, shells: map[string]*Shell{}, stop: make(chan struct{})}
	go m.reap()
	return m
}

func (m *Manager) observe(op string, start time.Time, err error) {
	if m.Observe != nil {
		m.Observe(op, time.Since(start), err != nil)
	}
}

func (m *Manager) reap() {
	t := time.NewTicker(m.idle / 4)
	defer t.Stop()
	for {
		select {
		case <-m.stop:
			return
		case <-t.C:
			m.Reap(time.Now().Add(-m.idle))
		}
	}
}

// Reap closes connections and shells unused since before.
func (m *Manager) Reap(before time.Time) int {
	m.mu.Lock()
	var shells []*Shell
	for id, s := range m.shells {
		if s.idleSince().Before(before) && !s.running() {
			shells = append(shells, s)
			delete(m.shells, id)
		}
	}
	var conns []*conn
	for k, c := range m.conns {
		if c.busy == 0 && c.used.Before(before) && !m.hasShells(k) {
			conns = append(conns, c)
			delete(m.conns, k)
		}
	}
	m.mu.Unlock()
	for _, s := range shells {
		s.close()
	}
	for _, c := range conns {
		c.close()
	}
	return len(conns)
}

func (m *Manager) hasShells(key string) bool {
	for _, s := range m.shells {
		if s.conn.key == key {
			return true
		}
	}
	return false
}

// acquire returns a live connection to t, dialing if needed. Call the
// returned release when done.
func (m *Manager) acquire(ctx context.Context, t Target) (*conn, func(), error) {
	return m.acquireWith(ctx, t, false)
}

func (m *Manager) acquireWith(ctx context.Context, t Target, tofu bool) (*conn, func(), error) {
	if err := t.Validate(); err != nil {
		return nil, nil, err
	}
	key := t.Key()
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, nil, errors.New("connection manager is closed")
	}
	if c, ok := m.conns[key]; ok {
		c.busy++
		c.used = time.Now()
		m.mu.Unlock()
		// Check the connection is alive outside the lock: a half-open peer
		// must not stall the manager. A dead one is replaced.
		if alive(c.client, 5*time.Second) {
			return c, m.releaser(c), nil
		}
		m.mu.Lock()
		c.busy--
		if m.conns[key] == c {
			delete(m.conns, key)
		}
		m.mu.Unlock()
		go c.close()
	} else {
		m.mu.Unlock()
	}

	start := time.Now()
	c, err := m.dial(ctx, t, tofu)
	m.observe("dial", start, err)
	if err != nil {
		return nil, nil, err
	}
	m.mu.Lock()
	if old, ok := m.conns[key]; ok {
		// Another caller dialed first; use theirs.
		m.mu.Unlock()
		c.close()
		m.mu.Lock()
		old.busy++
		old.used = time.Now()
		m.mu.Unlock()
		return old, m.releaser(old), nil
	}
	c.busy++
	m.conns[key] = c
	m.mu.Unlock()
	return c, m.releaser(c), nil
}

// alive sends a keepalive and waits up to d for the reply.
func alive(c *ssh.Client, d time.Duration) bool {
	done := make(chan error, 1)
	go func() {
		_, _, err := c.SendRequest("keepalive@openssh.com", true, nil)
		done <- err
	}()
	select {
	case err := <-done:
		return err == nil
	case <-time.After(d):
		return false
	}
}

// handshake runs an SSH client handshake on raw, closing raw if it does
// not finish within the timeout or before ctx ends. Deadlines on raw are
// not enough: connections through a bastion do not support them.
func handshake(ctx context.Context, raw net.Conn, addr string, cfg *ssh.ClientConfig, timeout time.Duration) (*ssh.Client, error) {
	type result struct {
		c   ssh.Conn
		ch  <-chan ssh.NewChannel
		req <-chan *ssh.Request
		err error
	}
	done := make(chan result, 1)
	go func() {
		c, ch, req, err := ssh.NewClientConn(raw, addr, cfg)
		done <- result{c, ch, req, err}
	}()
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case r := <-done:
		if r.err != nil {
			raw.Close()
			return nil, r.err
		}
		return ssh.NewClient(r.c, r.ch, r.req), nil
	case <-t.C:
		raw.Close()
		<-done
		return nil, fmt.Errorf("handshake with %s timed out after %s", addr, timeout)
	case <-ctx.Done():
		raw.Close()
		<-done
		return nil, ctx.Err()
	}
}

func (m *Manager) releaser(c *conn) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			c.busy--
			c.used = time.Now()
			m.mu.Unlock()
		})
	}
}

func (m *Manager) auth(ctx context.Context, author, user, password, key, passphrase string, useAgent bool) ([]ssh.AuthMethod, func(), error) {
	var methods []ssh.AuthMethod
	cleanup := func() {}
	if key != "" {
		k, err := m.secret(ctx, author, key)
		if err != nil {
			return nil, cleanup, fmt.Errorf("private key: %w", err)
		}
		var signer ssh.Signer
		if passphrase != "" {
			pp, err := m.secret(ctx, author, passphrase)
			if err != nil {
				return nil, cleanup, fmt.Errorf("passphrase: %w", err)
			}
			signer, err = ssh.ParsePrivateKeyWithPassphrase([]byte(k), []byte(pp))
			if err != nil {
				return nil, cleanup, fmt.Errorf("private key %s: %w", key, err)
			}
		} else if signer, err = ssh.ParsePrivateKey([]byte(k)); err != nil {
			return nil, cleanup, fmt.Errorf("private key %s: %w", key, err)
		}
		methods = append(methods, ssh.PublicKeys(signer))
	}
	if useAgent {
		sock := os.Getenv("SSH_AUTH_SOCK")
		if sock == "" {
			return nil, cleanup, errors.New("agent is set but SSH_AUTH_SOCK is not")
		}
		ac, err := net.Dial("unix", sock)
		if err != nil {
			return nil, cleanup, fmt.Errorf("ssh agent: %w", err)
		}
		cleanup = func() { ac.Close() }
		methods = append(methods, ssh.PublicKeysCallback(agent.NewClient(ac).Signers))
	}
	if password != "" {
		pw, err := m.secret(ctx, author, password)
		if err != nil {
			return nil, cleanup, fmt.Errorf("password: %w", err)
		}
		methods = append(methods, ssh.Password(pw), ssh.KeyboardInteractive(func(_, _ string, qs []string, _ []bool) ([]string, error) {
			out := make([]string, len(qs))
			for i := range qs {
				out[i] = pw
			}
			return out, nil
		}))
	}
	_ = user
	return methods, cleanup, nil
}

// hostKeyCallback verifies against pinned. With no pin it accepts and
// records the key only on first contact (tofu, when the caller will pin
// it) or when insecure is set; otherwise it refuses.
func hostKeyCallback(pinned string, insecure, tofu bool, seen *string) (ssh.HostKeyCallback, error) {
	if pinned != "" {
		want, err := ParseKey(pinned)
		if err != nil {
			return nil, err
		}
		return func(host string, _ net.Addr, got ssh.PublicKey) error {
			*seen = FormatKey(got)
			if !bytes.Equal(got.Marshal(), want.Marshal()) {
				return fmt.Errorf("host key mismatch for %s: got %s %s, pinned %s; the host was reinstalled or someone is intercepting the connection",
					host, got.Type(), ssh.FingerprintSHA256(got), ssh.FingerprintSHA256(want))
			}
			return nil
		}, nil
	}
	return func(host string, _ net.Addr, got ssh.PublicKey) error {
		*seen = FormatKey(got)
		if insecure || tofu {
			return nil
		}
		return fmt.Errorf("no pinned host key for %s (it presented %s); apply its ssh_host resource to pin it, or set insecure", host, ssh.FingerprintSHA256(got))
	}, nil
}

func (m *Manager) dial(ctx context.Context, t Target, tofu bool) (*conn, error) {
	timeout, _ := t.timeout()
	c := &conn{key: t.Key(), target: t, opened: time.Now(), used: time.Now()}
	d := net.Dialer{Timeout: timeout}

	var raw net.Conn
	var err error
	if t.BastionHost != "" {
		bt := Target{Host: t.BastionHost, Port: t.BastionPort, User: t.BastionUser, HostKey: t.BastionHostKey, Insecure: t.Insecure}
		if bt.User == "" {
			bt.User = t.User
		}
		methods, cleanup, err := m.auth(ctx, t.Author, bt.User, t.BastionPasswordSecret, t.BastionPrivateKeySecret, "", t.Agent)
		defer cleanup()
		if err != nil {
			return nil, fmt.Errorf("bastion %s: %w", bt, err)
		}
		cb, err := hostKeyCallback(bt.HostKey, t.Insecure, tofu, &c.bastionKey)
		if err != nil {
			return nil, err
		}
		bc, err := d.DialContext(ctx, "tcp", bt.Addr())
		if err != nil {
			return nil, fmt.Errorf("bastion %s: %w", bt, err)
		}
		if c.jump, err = handshake(ctx, bc, bt.Addr(), &ssh.ClientConfig{User: bt.User, Auth: methods, HostKeyCallback: cb, Timeout: timeout}, timeout); err != nil {
			return nil, fmt.Errorf("bastion %s: %w", bt, err)
		}
		if raw, err = c.jump.DialContext(ctx, "tcp", t.Addr()); err != nil {
			c.jump.Close()
			return nil, fmt.Errorf("%s via bastion %s: %w", t.Addr(), bt, err)
		}
	} else if raw, err = d.DialContext(ctx, "tcp", t.Addr()); err != nil {
		return nil, fmt.Errorf("dial %s: %w", t.Addr(), err)
	}

	methods, cleanup, err := m.auth(ctx, t.Author, t.User, t.PasswordSecret, t.PrivateKeySecret, t.PassphraseSecret, t.Agent)
	defer cleanup()
	if err != nil {
		raw.Close()
		c.close()
		return nil, err
	}
	cb, err := hostKeyCallback(t.HostKey, t.Insecure, tofu, &c.hostKey)
	if err != nil {
		raw.Close()
		c.close()
		return nil, err
	}
	if c.client, err = handshake(ctx, raw, t.Addr(), &ssh.ClientConfig{User: t.User, Auth: methods, HostKeyCallback: cb, Timeout: timeout}, timeout); err != nil {
		c.close()
		return nil, fmt.Errorf("ssh %s: %w", t, err)
	}
	return c, nil
}

func (c *conn) close() {
	c.mu.Lock()
	sc, sess := c.sftp, c.sftpSess
	c.sftp, c.sftpSess = nil, nil
	c.mu.Unlock()
	if sess != nil {
		sess.Close()
	}
	if c.client != nil {
		c.client.Close()
	}
	if c.jump != nil {
		c.jump.Close()
	}
	if sc != nil {
		sc.Close() // returns once its calls have ended, which closing did
	}
}

// sftpStart bounds starting the SFTP subsystem: a host whose subsystem
// hangs must not block every file operation on the connection.
var sftpStart = 30 * time.Second

func (c *conn) sftpClient(ctx context.Context) (*sftp.Client, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sftp != nil {
		return c.sftp, nil
	}
	type result struct {
		s    *sftp.Client
		sess *ssh.Session
		err  error
	}
	done := make(chan result, 1)
	abandoned := make(chan struct{})
	started := make(chan struct{})
	go func() {
		// Opening the session and requesting the subsystem can hang on a
		// half-open peer too, so the whole start runs here, bounded.
		sess, err := c.client.NewSession()
		if err != nil {
			done <- result{err: err}
			return
		}
		w, err1 := sess.StdinPipe()
		r, err2 := sess.StdoutPipe()
		if err := errors.Join(err1, err2, sess.RequestSubsystem("sftp")); err != nil {
			sess.Close()
			done <- result{err: err}
			return
		}
		go func() { // ends a hung handshake; gone once it is over
			select {
			case <-abandoned:
				sess.Close()
			case <-started:
			}
		}()
		s, err := sftp.NewClientPipe(r, w)
		close(started)
		if err != nil {
			sess.Close()
		}
		done <- result{s, sess, err}
	}()
	timer := time.NewTimer(sftpStart)
	defer timer.Stop()
	var res result
	select {
	case res = <-done:
	case <-timer.C:
		close(abandoned)
		go func() { // close a client that arrives late
			if r := <-done; r.s != nil {
				r.s.Close()
			}
		}()
		return nil, fmt.Errorf("sftp on %s: the server did not start it within %s", c.target, sftpStart)
	case <-ctx.Done():
		close(abandoned)
		go func() {
			if r := <-done; r.s != nil {
				r.s.Close()
			}
		}()
		return nil, ctx.Err()
	}
	if res.err != nil {
		return nil, fmt.Errorf("sftp on %s: %w", c.target, res.err)
	}
	c.sftp, c.sftpSess = res.s, res.sess
	go func() {
		// When the subsystem ends, forget the client, so the next file
		// operation starts a new one instead of failing forever.
		_ = res.s.Wait()
		res.sess.Close()
		c.dropSFTP(res.s)
	}()
	return res.s, nil
}

// dropSFTP forgets sc if it is still the connection's client and closes
// it. The session goes first: Client.Close waits for calls in flight,
// and only closing the channel under them ends calls that are stuck.
func (c *conn) dropSFTP(sc *sftp.Client) {
	c.mu.Lock()
	var sess *ssh.Session
	if c.sftp == sc {
		sess = c.sftpSess
		c.sftp, c.sftpSess = nil, nil
	}
	c.mu.Unlock()
	if sess != nil {
		sess.Close()
	}
	go sc.Close()
}

// sftpOp bounds one file operation: a hung server or half-open peer
// must not hold the tool call (and the connection) forever.
var sftpOp = 10 * time.Minute

type downloaded struct {
	b  []byte
	fi *FileInfo
}

// errAbandoned: the caller stopped waiting for a file operation, which
// may still finish on the server.
var errAbandoned = errors.New("stopped waiting; the operation may still finish on the host")

// errUnresponsive: the server stopped answering mid-operation, so the
// client was dropped and the operation's own cleanup could not run.
var errUnresponsive = errors.New("the server stopped answering")

// sftpProbe bounds the check that a server still answers.
var sftpProbe = 15 * time.Second

// sftpDo runs fn with the connection's SFTP client, which other calls
// share. If ctx ends, only this call stops waiting: fn's own context
// ends, so it stops before committing anything (an upload never moves
// into place) and cleans up; it keeps the connection in use until it
// returns, so the idle reaper does not cut it off. If fn outlasts sftpOp and the server no
// longer answers a quick request, the client is closed and dropped,
// which ends fn's blocked calls; the next operation starts a new one. A
// server that still answers is only slow, and is left to finish.
func sftpDo[T any](ctx context.Context, m *Manager, c *conn, fn func(context.Context, *sftp.Client) (T, error)) (T, error) {
	var zero T
	sc, err := c.sftpClient(ctx)
	if err != nil {
		return zero, err
	}
	type result struct {
		v   T
		err error
	}
	opCtx, abandon := context.WithCancel(context.WithoutCancel(ctx))
	release := m.hold(c)
	done := make(chan result, 1)
	go func() {
		defer release()
		defer abandon()
		v, err := fn(opCtx, sc)
		done <- result{v, err}
	}()
	out := make(chan result, 1)
	limit, probe := sftpOp, sftpProbe
	go func() {
		timer := time.NewTimer(limit)
		defer timer.Stop()
		for {
			select {
			case r := <-done:
				out <- r
				return
			case <-timer.C:
				if c.answers(sc, probe) {
					timer.Reset(limit)
					continue
				}
				c.dropSFTP(sc)
				out <- result{err: fmt.Errorf("file operation on %s: %w", c.target, errUnresponsive)}
				return
			}
		}
	}()
	select {
	case r := <-out:
		return r.v, r.err
	case <-ctx.Done():
		abandon()
		return zero, fmt.Errorf("file operation on %s: %w: %w", c.target, ctx.Err(), errAbandoned)
	}
}

// hold marks c in use until the returned func is called.
func (m *Manager) hold(c *conn) func() {
	m.mu.Lock()
	c.busy++
	m.mu.Unlock()
	return m.releaser(c)
}

// ctxReader fails reads once ctx ends, so an abandoned transfer stops.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (r ctxReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

// answers says whether the server replies to a cheap request in time.
func (c *conn) answers(sc *sftp.Client, within time.Duration) bool {
	done := make(chan error, 1)
	go func() {
		_, err := sc.Getwd()
		done <- err
	}()
	select {
	case err := <-done:
		return err == nil
	case <-time.After(within):
		return false
	}
}

// HostKeys are the keys a host (and its bastion) presented.
type HostKeys struct {
	Host    string `json:"host"`
	Bastion string `json:"bastion,omitempty"`
}

// Check connects and returns the keys presented, in authorized_keys
// format. Keys not pinned in t are accepted on this first contact only:
// the caller pins them. Its connection is not kept.
func (m *Manager) Check(ctx context.Context, t Target) (HostKeys, error) {
	if err := t.Validate(); err != nil {
		return HostKeys{}, err
	}
	start := time.Now()
	c, err := m.dial(ctx, t, true)
	m.observe("dial", start, err)
	if err != nil {
		return HostKeys{}, err
	}
	defer c.close()
	return HostKeys{Host: c.hostKey, Bastion: c.bastionKey}, nil
}

// ExecRequest is one command.
type ExecRequest struct {
	Command   string
	Stdin     string
	Env       map[string]string
	Dir       string
	Timeout   time.Duration // 0: no limit beyond ctx
	MaxOutput int           // bytes per stream; 0: DefaultOutput
}

// ExecResult is a command's outcome. A non-zero exit is not an error.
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

// Exec runs one command in a fresh session on a pooled connection.
func (m *Manager) Exec(ctx context.Context, t Target, r ExecRequest) (*ExecResult, error) {
	start := time.Now()
	res, err := m.exec(ctx, t, r)
	m.observe("exec", start, err)
	return res, err
}

func (m *Manager) exec(ctx context.Context, t Target, r ExecRequest) (*ExecResult, error) {
	if err := CheckEnv(r.Env, r.Dir); err != nil {
		return nil, err
	}
	if strings.TrimSpace(r.Command) == "" {
		return nil, errors.New("command is empty")
	}
	c, release, err := m.acquire(ctx, t)
	if err != nil {
		return nil, err
	}
	defer release()
	s, err := c.client.NewSession()
	if err != nil {
		return nil, fmt.Errorf("session on %s: %w", t, err)
	}
	defer s.Close()
	limit := clampOutput(r.MaxOutput)
	stdout, stderr := &capped{max: limit}, &capped{max: limit}
	s.Stdout, s.Stderr = stdout, stderr
	if r.Stdin != "" {
		s.Stdin = strings.NewReader(r.Stdin)
	}
	if r.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, r.Timeout)
		defer cancel()
	}
	start := time.Now()
	done := make(chan error, 1)
	go func() { done <- s.Run(Script(r.Command, r.Dir, r.Env)) }()
	res := &ExecResult{Target: t.String(), Command: r.Command}
	select {
	case err = <-done:
	case <-ctx.Done():
		_ = s.Signal(ssh.SIGKILL)
		s.Close()
		<-done
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, ctx.Err()
		}
		res.TimedOut = true
		res.ExitCode = -1
		err = nil
	}
	res.Millis = time.Since(start).Milliseconds()
	res.Stdout, res.Stderr = stdout.String(), stderr.String()
	res.Truncated = stdout.over || stderr.over
	var ee *ssh.ExitError
	var missing *ssh.ExitMissingError
	switch {
	case err == nil:
	case errors.As(err, &ee):
		res.ExitCode = ee.ExitStatus()
	case errors.As(err, &missing):
		res.ExitCode = -1
	default:
		return res, fmt.Errorf("run on %s: %w", t, err)
	}
	return res, nil
}

func clampOutput(n int) int {
	if n <= 0 {
		return DefaultOutput
	}
	return min(n, MaxOutput)
}

// Script builds a POSIX shell command line that sets env and dir first.
// Env is exported in the command because most servers refuse setenv.
func Script(cmd, dir string, env map[string]string) string {
	var b strings.Builder
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(&b, "export %s=%s; ", k, Quote(env[k]))
	}
	if dir != "" {
		fmt.Fprintf(&b, "cd %s && ", Quote(dir))
	}
	b.WriteString(cmd)
	return b.String()
}

// Quote quotes s for a POSIX shell.
func Quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// capped keeps the first max bytes written.
type capped struct {
	buf  bytes.Buffer
	max  int
	over bool
	mu   sync.Mutex
}

func (c *capped) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if room := c.max - c.buf.Len(); room < len(p) {
		c.over = true
		if room > 0 {
			c.buf.Write(p[:room])
		}
		return len(p), nil
	}
	return c.buf.Write(p)
}

func (c *capped) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

// FileInfo describes a remote file.
type FileInfo struct {
	Target string `json:"target"`
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	Mode   string `json:"mode"`
	SHA256 string `json:"sha256,omitempty"`
}

// Upload writes content to path atomically (temporary file, then rename)
// and sets its mode (0 keeps 0644).
func (m *Manager) Upload(ctx context.Context, t Target, path string, content []byte, mode os.FileMode) (*FileInfo, error) {
	start := time.Now()
	fi, err := m.upload(ctx, t, path, content, mode)
	m.observe("upload", start, err)
	return fi, err
}

func (m *Manager) upload(ctx context.Context, t Target, path string, content []byte, mode os.FileMode) (*FileInfo, error) {
	if path == "" {
		return nil, errors.New("path is empty")
	}
	if len(content) > MaxFile {
		return nil, fmt.Errorf("file is %d bytes; the limit is %d", len(content), MaxFile)
	}
	if mode == 0 {
		mode = 0o644
	}
	c, release, err := m.acquire(ctx, t)
	if err != nil {
		return nil, err
	}
	defer release()
	tmp := fmt.Sprintf("%s.mcpd-%s", path, nonce())
	fi, err := sftpDo(ctx, m, c, func(ctx context.Context, sc *sftp.Client) (*FileInfo, error) {
		f, err := sc.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
		if err != nil {
			return nil, fmt.Errorf("%s:%s: %w", t, tmp, err)
		}
		// Set the mode before any content is written, so a private file is
		// never readable by others, even briefly.
		if err := f.Chmod(mode); err != nil {
			f.Close()
			_ = sc.Remove(tmp)
			return nil, fmt.Errorf("chmod %s:%s: %w", t, path, err)
		}
		// In chunks, so an abandoned upload stops early.
		if _, err := io.Copy(f, ctxReader{ctx, bytes.NewReader(content)}); err != nil {
			f.Close()
			_ = sc.Remove(tmp)
			return nil, fmt.Errorf("write %s:%s: %w", t, path, err)
		}
		if err := f.Close(); err != nil {
			_ = sc.Remove(tmp)
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			// Abandoned: never move into place, where it could overwrite
			// a newer upload made since.
			_ = sc.Remove(tmp)
			return nil, err
		}
		if err := replaceFile(sc, tmp, path); err != nil {
			_ = sc.Remove(tmp)
			return nil, fmt.Errorf("rename to %s:%s: %w", t, path, err)
		}
		return &FileInfo{Target: t.String(), Path: path, Size: int64(len(content)), Mode: fmt.Sprintf("%04o", mode.Perm()), SHA256: Sum(content)}, nil
	})
	if errors.Is(err, errUnresponsive) {
		// Its cleanup could not run: say what may be left.
		err = fmt.Errorf("%w; a partial copy may be left at %s, and the original at %s.old", err, tmp, tmp)
	}
	return fi, err
}

// Download reads up to max bytes of path (0: MaxFile). It fails if the
// file is larger.
func (m *Manager) Download(ctx context.Context, t Target, path string, max int64) ([]byte, *FileInfo, error) {
	start := time.Now()
	b, fi, err := m.download(ctx, t, path, max)
	m.observe("download", start, err)
	return b, fi, err
}

func (m *Manager) download(ctx context.Context, t Target, path string, max int64) ([]byte, *FileInfo, error) {
	if max <= 0 || max > MaxFile {
		max = MaxFile
	}
	c, release, err := m.acquire(ctx, t)
	if err != nil {
		return nil, nil, err
	}
	defer release()
	r, err := sftpDo(ctx, m, c, func(ctx context.Context, sc *sftp.Client) (downloaded, error) {
		st, err := sc.Stat(path)
		if err != nil {
			return downloaded{}, fmt.Errorf("%s:%s: %w", t, path, err)
		}
		if st.IsDir() {
			return downloaded{}, fmt.Errorf("%s:%s is a directory", t, path)
		}
		if st.Size() > max {
			return downloaded{}, fmt.Errorf("%s:%s is %d bytes; the limit is %d", t, path, st.Size(), max)
		}
		f, err := sc.Open(path)
		if err != nil {
			return downloaded{}, fmt.Errorf("%s:%s: %w", t, path, err)
		}
		defer f.Close()
		b, err := io.ReadAll(io.LimitReader(ctxReader{ctx, f}, max+1))
		if err != nil {
			return downloaded{}, err
		}
		if int64(len(b)) > max {
			return downloaded{}, fmt.Errorf("%s:%s grew past %d bytes while reading", t, path, max)
		}
		return downloaded{b, &FileInfo{Target: t.String(), Path: path, Size: int64(len(b)), Mode: fmt.Sprintf("%04o", st.Mode().Perm()), SHA256: Sum(b)}}, nil
	})
	return r.b, r.fi, err
}

// Stat describes path, or returns nil if it does not exist.
func (m *Manager) Stat(ctx context.Context, t Target, path string) (*FileInfo, error) {
	c, release, err := m.acquire(ctx, t)
	if err != nil {
		return nil, err
	}
	defer release()
	return sftpDo(ctx, m, c, func(_ context.Context, sc *sftp.Client) (*FileInfo, error) {
		st, err := sc.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("%s:%s: %w", t, path, err)
		}
		return &FileInfo{Target: t.String(), Path: path, Size: st.Size(), Mode: fmt.Sprintf("%04o", st.Mode().Perm())}, nil
	})
}

// Remove deletes path; a missing file is not an error.
func (m *Manager) Remove(ctx context.Context, t Target, path string) error {
	c, release, err := m.acquire(ctx, t)
	if err != nil {
		return err
	}
	defer release()
	_, err = sftpDo(ctx, m, c, func(ctx context.Context, sc *sftp.Client) (struct{}, error) {
		if err := ctx.Err(); err != nil {
			return struct{}{}, err
		}
		if err := sc.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return struct{}{}, fmt.Errorf("%s:%s: %w", t, path, err)
		}
		return struct{}{}, nil
	})
	return err
}

// Copy copies a file between two targets through mcpd.
func (m *Manager) Copy(ctx context.Context, from Target, fromPath string, to Target, toPath string, mode os.FileMode) (*FileInfo, error) {
	b, fi, err := m.Download(ctx, from, fromPath, MaxFile)
	if err != nil {
		return nil, err
	}
	if mode == 0 {
		var p uint32
		fmt.Sscanf(fi.Mode, "%o", &p)
		mode = os.FileMode(p)
	}
	return m.Upload(ctx, to, toPath, b, mode)
}

// List describes live connections, newest first.
func (m *Manager) List() []Info {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Info, 0, len(m.conns))
	for _, c := range m.conns {
		i := Info{Key: c.key, Target: c.target.String(), HostKey: c.hostKey, Opened: c.opened, Used: c.used, Busy: c.busy}
		for id, s := range m.shells {
			if s.conn == c {
				i.Shells = append(i.Shells, id)
			}
		}
		sort.Strings(i.Shells)
		out = append(out, i)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Opened.After(out[b].Opened) })
	return out
}

// Disconnect closes every connection to t's endpoint (user@host:port),
// whatever credentials it used, and their shells. It reports whether
// there was one.
func (m *Manager) Disconnect(t Target) bool {
	end := t.String()
	m.mu.Lock()
	var conns []*conn
	for k, c := range m.conns {
		if c.target.String() == end {
			conns = append(conns, c)
			delete(m.conns, k)
		}
	}
	var shells []*Shell
	for id, s := range m.shells {
		if s.conn.target.String() == end {
			shells = append(shells, s)
			delete(m.shells, id)
		}
	}
	m.mu.Unlock()
	for _, s := range shells {
		s.close()
	}
	for _, c := range conns {
		c.close()
	}
	return len(conns) > 0
}

// Close closes everything and stops the reaper.
func (m *Manager) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	close(m.stop)
	conns, shells := m.conns, m.shells
	m.conns, m.shells = map[string]*conn{}, map[string]*Shell{}
	m.mu.Unlock()
	for _, s := range shells {
		s.close()
	}
	for _, c := range conns {
		c.close()
	}
}

func nonce() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// replaceFile renames tmp over path. Without posix-rename@openssh.com, a
// plain rename fails if path exists, so path is removed first; any other
// failure leaves path as it was.
// renamer is the part of an SFTP client replaceFile uses.
type renamer interface {
	HasExtension(name string) (string, bool)
	PosixRename(oldname, newname string) error
	Rename(oldname, newname string) error
	Lstat(p string) (os.FileInfo, error)
	Remove(p string) error
}

func replaceFile(sc renamer, tmp, path string) error {
	if _, ok := sc.HasExtension("posix-rename@openssh.com"); ok {
		return sc.PosixRename(tmp, path)
	}
	err := sc.Rename(tmp, path)
	if err == nil {
		return nil
	}
	if st, serr := sc.Lstat(path); serr != nil || st.IsDir() {
		return err // not there to replace, or a directory: keep it
	}
	// Plain SFTP rename will not overwrite. Move the original aside
	// rather than delete it, so a failed second rename can put it back.
	backup := tmp + ".old"
	if rerr := sc.Rename(path, backup); rerr != nil {
		return err
	}
	if rerr := sc.Rename(tmp, path); rerr != nil {
		if berr := sc.Rename(backup, path); berr != nil {
			return fmt.Errorf("%w; the original is kept at %s", rerr, backup)
		}
		return rerr
	}
	_ = sc.Remove(backup)
	return nil
}
