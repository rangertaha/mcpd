// Package sshtest runs a small SSH server for tests: password and key
// login, exec, shell, SFTP and jump-host forwarding. Commands run on the
// local machine as the current user.
package sshtest

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"os/exec"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// Server is a running test server.
type Server struct {
	Addr       string // host:port
	Host       string
	Port       int
	User       string
	Password   string
	PrivateKey string // OpenSSH PEM of a key the server accepts
	HostKey    ssh.PublicKey
	Logins     atomic.Int32 // successful authentications
	NoForward  atomic.Bool  // refuse port forwarding, as AllowTcpForwarding no
	SFTPHang   atomic.Bool  // accept the sftp subsystem but never answer
	SFTPStall  atomic.Bool  // stop answering sftp requests (after the handshake)
	sftpChans  []ssh.Channel
	ln         net.Listener
	mu         sync.Mutex
	ptys       []PTY
	resizes    [][2]uint32
	wg         sync.WaitGroup
	conns      []net.Conn  // open client connections, closed at cleanup
	closing    atomic.Bool // set at cleanup: stalled handlers give up
}

// Start runs a server until the test ends.
func Start(t testing.TB) *Server {
	t.Helper()
	_, hostPriv, _ := ed25519.GenerateKey(rand.Reader)
	hostSigner, _ := ssh.NewSignerFromKey(hostPriv)
	clientPub, clientPriv, _ := ed25519.GenerateKey(rand.Reader)
	block, err := ssh.MarshalPrivateKey(clientPriv, "")
	if err != nil {
		t.Fatal(err)
	}
	authorized, _ := ssh.NewPublicKey(clientPub)
	s := &Server{User: "tester", Password: "s3cret", PrivateKey: string(pem.EncodeToMemory(block)), HostKey: hostSigner.PublicKey()}
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
			if c.User() == s.User && string(pw) == s.Password {
				s.Logins.Add(1)
				return nil, nil
			}
			return nil, fmt.Errorf("denied")
		},
		PublicKeyCallback: func(c ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
			if c.User() == s.User && string(k.Marshal()) == string(authorized.Marshal()) {
				s.Logins.Add(1)
				return nil, nil
			}
			return nil, fmt.Errorf("denied")
		},
	}
	cfg.AddHostKey(hostSigner)
	s.ln, err = net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s.Addr = s.ln.Addr().String()
	s.Host = "127.0.0.1"
	s.Port = s.ln.Addr().(*net.TCPAddr).Port
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			c, err := s.ln.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			if s.closing.Load() { // accepted as cleanup began
				s.mu.Unlock()
				c.Close()
				return
			}
			s.conns = append(s.conns, c)
			s.mu.Unlock()
			s.wg.Add(1)
			go func() { defer s.wg.Done(); s.serve(c, cfg) }()
		}
	}()
	// Every connection and session handler is done before the test's
	// cleanup goes on (its temp directories are removed next), so none
	// writes files after the test.
	t.Cleanup(func() {
		s.mu.Lock()
		s.closing.Store(true)
		s.mu.Unlock()
		s.ln.Close()
		s.mu.Lock()
		for _, c := range s.conns {
			c.Close()
		}
		s.mu.Unlock()
		done := make(chan struct{})
		go func() { s.wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Log("sshtest: handlers still running 10s after close")
		}
	})
	return s
}

func (s *Server) serve(c net.Conn, cfg *ssh.ServerConfig) {
	sc, chans, reqs, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		c.Close()
		return
	}
	defer sc.Close()
	go func() {
		for r := range reqs {
			if r.WantReply {
				r.Reply(r.Type == "keepalive@openssh.com", nil)
			}
		}
	}()
	for nc := range chans {
		switch nc.ChannelType() {
		case "session":
			ch, creqs, err := nc.Accept()
			if err != nil {
				continue
			}
			s.wg.Add(1)
			go func() { defer s.wg.Done(); s.session(ch, creqs) }()
		case "direct-tcpip":
			if s.NoForward.Load() {
				nc.Reject(ssh.Prohibited, "administratively prohibited")
				continue
			}
			var p struct {
				Host       string
				Port       uint32
				OriginHost string
				OriginPort uint32
			}
			if err := ssh.Unmarshal(nc.ExtraData(), &p); err != nil {
				nc.Reject(ssh.ConnectionFailed, "bad request")
				continue
			}
			target, err := net.Dial("tcp", net.JoinHostPort(p.Host, fmt.Sprint(p.Port)))
			if err != nil {
				nc.Reject(ssh.ConnectionFailed, err.Error())
				continue
			}
			ch, creqs, err := nc.Accept()
			if err != nil {
				target.Close()
				continue
			}
			go ssh.DiscardRequests(creqs)
			go func() {
				var wg sync.WaitGroup
				wg.Add(2)
				go func() { defer wg.Done(); io.Copy(ch, target); ch.CloseWrite() }()
				go func() { defer wg.Done(); io.Copy(target, ch); target.Close() }()
				wg.Wait()
				ch.Close()
			}()
		default:
			nc.Reject(ssh.UnknownChannelType, "unsupported")
		}
	}
}

// PTY is a terminal a client asked for.
type PTY struct {
	Term       string
	Cols, Rows uint32
}

// PTYs returns the terminals clients asked for.
func (s *Server) PTYs() []PTY {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]PTY(nil), s.ptys...)
}

// Resizes returns the window sizes (cols, rows) clients reported.
func (s *Server) Resizes() [][2]uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][2]uint32(nil), s.resizes...)
}

func (s *Server) session(ch ssh.Channel, reqs <-chan *ssh.Request) {
	defer ch.Close()
	var cmd *exec.Cmd
	for r := range reqs {
		switch r.Type {
		case "exec", "shell":
			script := ""
			if r.Type == "exec" {
				var p struct{ Command string }
				ssh.Unmarshal(r.Payload, &p)
				script = p.Command
				cmd = exec.Command("/bin/sh", "-c", script)
			} else {
				cmd = exec.Command("/bin/sh")
			}
			// Copy stdin ourselves: exec.Cmd would otherwise wait for the
			// client to close it before reporting the exit, as sshd doesn't.
			cmd.Stdout, cmd.Stderr = ch, ch.Stderr()
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			stdin, err := cmd.StdinPipe()
			if err != nil {
				r.Reply(false, nil)
				return
			}
			if err := cmd.Start(); err != nil {
				r.Reply(false, nil)
				return
			}
			go func() { io.Copy(stdin, ch); stdin.Close() }()
			r.Reply(true, nil)
			go func() {
				code := 0
				if err := cmd.Wait(); err != nil {
					if ee, ok := err.(*exec.ExitError); ok {
						code = ee.ExitCode()
						if code < 0 {
							code = 137
						}
					} else {
						code = 255
					}
				}
				status := make([]byte, 4)
				binary.BigEndian.PutUint32(status, uint32(code))
				ch.SendRequest("exit-status", false, status)
				ch.Close()
			}()
		case "subsystem":
			var p struct{ Name string }
			ssh.Unmarshal(r.Payload, &p)
			if p.Name != "sftp" {
				r.Reply(false, nil)
				return
			}
			r.Reply(true, nil)
			if s.SFTPHang.Load() {
				io.Copy(io.Discard, ch)
				return
			}
			s.mu.Lock()
			s.sftpChans = append(s.sftpChans, ch)
			s.mu.Unlock()
			srv, err := sftp.NewServer(stallRW{ch, &s.SFTPStall, &s.closing})
			if err != nil {
				return
			}
			srv.Serve()
			srv.Close()
			return
		case "pty-req":
			var p struct {
				Term             string
				Cols, Rows, W, H uint32
				Modes            string
			}
			ssh.Unmarshal(r.Payload, &p)
			s.mu.Lock()
			s.ptys = append(s.ptys, PTY{Term: p.Term, Cols: p.Cols, Rows: p.Rows})
			s.mu.Unlock()
			r.Reply(true, nil)
		case "window-change":
			var p struct{ Cols, Rows, W, H uint32 }
			ssh.Unmarshal(r.Payload, &p)
			s.mu.Lock()
			s.resizes = append(s.resizes, [2]uint32{p.Cols, p.Rows})
			s.mu.Unlock()
		case "signal":
			if cmd != nil && cmd.Process != nil {
				syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			}
		default:
			if r.WantReply {
				r.Reply(r.Type == "env" || r.Type == "pty-req" || r.Type == "auth-agent-req@openssh.com", nil)
			}
		}
	}
	if cmd != nil && cmd.Process != nil {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}

// KillSFTP ends every running sftp subsystem, as a crashed sftp-server.
func (s *Server) KillSFTP() {
	s.mu.Lock()
	chans := s.sftpChans
	s.sftpChans = nil
	s.mu.Unlock()
	for _, ch := range chans {
		ch.Close()
	}
}

// stallRW stops reading requests while stall is set, as a hung server.
type stallRW struct {
	ssh.Channel
	stall, closing *atomic.Bool
}

func (r stallRW) Read(p []byte) (int, error) {
	for r.stall.Load() && !r.closing.Load() {
		time.Sleep(10 * time.Millisecond)
	}
	return r.Channel.Read(p)
}
