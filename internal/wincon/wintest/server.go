// Package wintest provides test doubles for Windows hosts: a WinRM
// endpoint that runs PowerShell with a local pwsh, and an RDP listener
// that answers security negotiation and TLS.
package wintest

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"html"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Cert makes a self-signed certificate for name.
func Cert(t testing.TB, name string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), DNSNames: []string{name}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(der)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}
}

// PwshPath is the PowerShell used to run commands, or "" if none.
func PwshPath() string {
	p, _ := exec.LookPath("pwsh")
	return p
}

// WinRM is a fake WinRM endpoint (basic auth, HTTPS).
type WinRM struct {
	Server   *httptest.Server
	User     string
	Password string
	Cert     tls.Certificate

	mu       sync.Mutex
	commands map[string]*proc
	n        int
	Ran      []string // commands as given (PowerShell decoded)
}

type proc struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	out   bytes.Buffer
	errb  bytes.Buffer
	mu    sync.Mutex
	done  chan struct{}
	code  int
}

// NewWinRM starts a fake WinRM server.
func NewWinRM(t testing.TB, user, password string) *WinRM {
	w := &WinRM{User: user, Password: password, Cert: Cert(t, "win.test"), commands: map[string]*proc{}}
	w.Server = httptest.NewUnstartedServer(http.HandlerFunc(w.serve))
	w.Server.TLS = &tls.Config{Certificates: []tls.Certificate{w.Cert}}
	w.Server.Config.ErrorLog = log.New(io.Discard, "", 0) // rejected pins show up as handshake errors
	w.Server.StartTLS()
	t.Cleanup(w.Server.Close)
	return w
}

// Addr is host and port.
func (w *WinRM) Addr() (string, int) {
	a := w.Server.Listener.Addr().(*net.TCPAddr)
	return a.IP.String(), a.Port
}

var (
	reAction   = regexp.MustCompile(`<a:Action[^>]*>([^<]+)</a:Action>`)
	reCmdID    = regexp.MustCompile(`CommandId="([^"]+)"`)
	reCommand  = regexp.MustCompile(`(?s)<rsp:Command><!\[CDATA\[(.*?)\]\]></rsp:Command>`)
	reArg      = regexp.MustCompile(`(?s)<rsp:Arguments><!\[CDATA\[(.*?)\]\]></rsp:Arguments>`)
	reStdin    = regexp.MustCompile(`(?s)<rsp:Stream Name="stdin"[^>]*?(End="true")?[^>]*>([^<]*)</rsp:Stream>`)
	reStdinEnd = regexp.MustCompile(`<rsp:Stream[^>]*End="true"`)
)

const envelope = `<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns:a="http://schemas.xmlsoap.org/ws/2004/08/addressing" xmlns:w="http://schemas.dmtf.org/wbem/wsman/1/wsman.xsd" xmlns:rsp="http://schemas.microsoft.com/wbem/wsman/1/windows/shell"><s:Header><a:Action>%s</a:Action></s:Header><s:Body>%s</s:Body></s:Envelope>`

const shellNS = "http://schemas.microsoft.com/wbem/wsman/1/windows/shell/"

func (w *WinRM) serve(rw http.ResponseWriter, r *http.Request) {
	u, p, ok := r.BasicAuth()
	if !ok || u != w.User || p != w.Password {
		rw.Header().Set("WWW-Authenticate", `Basic realm="WSMAN"`)
		rw.WriteHeader(http.StatusUnauthorized)
		return
	}
	b, _ := io.ReadAll(r.Body)
	body := string(b)
	m := reAction.FindStringSubmatch(body)
	if m == nil {
		http.Error(rw, "no action", 400)
		return
	}
	reply := func(action, content string) {
		rw.Header().Set("Content-Type", "application/soap+xml;charset=UTF-8")
		fmt.Fprintf(rw, envelope, action, content)
	}
	switch m[1] {
	case "http://schemas.xmlsoap.org/ws/2004/09/transfer/Create":
		w.mu.Lock()
		w.n++
		id := fmt.Sprintf("SHELL-%d", w.n)
		w.mu.Unlock()
		reply("http://schemas.xmlsoap.org/ws/2004/09/transfer/CreateResponse", `<rsp:Shell><rsp:ShellId>`+id+`</rsp:ShellId></rsp:Shell>`)
	case "http://schemas.xmlsoap.org/ws/2004/09/transfer/Delete":
		reply("http://schemas.xmlsoap.org/ws/2004/09/transfer/DeleteResponse", "")
	case shellNS + "Command":
		cm := reCommand.FindStringSubmatch(body)
		if cm == nil {
			http.Error(rw, "no command", 400)
			return
		}
		line := html.UnescapeString(cm[1])
		for _, a := range reArg.FindAllStringSubmatch(body, -1) {
			line += " " + a[1]
		}
		pr, shown, err := w.start(line)
		if err != nil {
			http.Error(rw, err.Error(), 500)
			return
		}
		w.mu.Lock()
		w.n++
		id := fmt.Sprintf("CMD-%d", w.n)
		w.commands[id] = pr
		w.Ran = append(w.Ran, shown)
		w.mu.Unlock()
		reply(shellNS+"CommandResponse", `<rsp:CommandResponse><rsp:CommandId>`+id+`</rsp:CommandId></rsp:CommandResponse>`)
	case shellNS + "Send":
		pr := w.proc(body)
		if pr == nil {
			http.Error(rw, "no command", 400)
			return
		}
		if sm := reStdin.FindStringSubmatch(body); sm != nil {
			data, _ := base64.StdEncoding.DecodeString(sm[2])
			_, _ = pr.stdin.Write(data)
		}
		if reStdinEnd.MatchString(body) {
			_ = pr.stdin.Close()
		}
		reply(shellNS+"SendResponse", `<rsp:SendResponse/>`)
	case shellNS + "Receive":
		pr := w.proc(body)
		if pr == nil {
			http.Error(rw, "no command", 400)
			return
		}
		id := reCmdID.FindStringSubmatch(body)[1]
		finished := false
		select {
		case <-pr.done:
			finished = true
		case <-time.After(500 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		pr.mu.Lock()
		out, errs := pr.out.Bytes(), pr.errb.Bytes()
		var sb strings.Builder
		if len(out) > 0 {
			fmt.Fprintf(&sb, `<rsp:Stream Name="stdout" CommandId="%s">%s</rsp:Stream>`, id, base64.StdEncoding.EncodeToString(out))
		}
		if len(errs) > 0 {
			fmt.Fprintf(&sb, `<rsp:Stream Name="stderr" CommandId="%s">%s</rsp:Stream>`, id, base64.StdEncoding.EncodeToString(errs))
		}
		pr.out.Reset()
		pr.errb.Reset()
		pr.mu.Unlock()
		if finished {
			fmt.Fprintf(&sb, `<rsp:CommandState CommandId="%s" State="%sCommandState/Done"><rsp:ExitCode>%d</rsp:ExitCode></rsp:CommandState>`, id, shellNS, pr.code)
		} else {
			fmt.Fprintf(&sb, `<rsp:CommandState CommandId="%s" State="%sCommandState/Running"/>`, id, shellNS)
		}
		reply(shellNS+"ReceiveResponse", `<rsp:ReceiveResponse>`+sb.String()+`</rsp:ReceiveResponse>`)
	case shellNS + "Signal":
		if pr := w.proc(body); pr != nil && pr.cmd.Process != nil {
			select {
			case <-pr.done:
			default:
				_ = pr.cmd.Process.Kill()
			}
		}
		reply(shellNS+"SignalResponse", `<rsp:SignalResponse/>`)
	default:
		http.Error(rw, "unsupported action "+m[1], 400)
	}
}

func (w *WinRM) proc(body string) *proc {
	m := reCmdID.FindStringSubmatch(body)
	if m == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.commands[m[1]]
}

type lockedWriter struct {
	mu *sync.Mutex
	b  *bytes.Buffer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

// start runs a command line: "powershell.exe -EncodedCommand X" with
// pwsh, anything else (cmd) with sh.
func (w *WinRM) start(line string) (*proc, string, error) {
	var cmd *exec.Cmd
	shown := line
	if enc, ok := strings.CutPrefix(line, "powershell.exe -EncodedCommand "); ok {
		raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(enc))
		if err != nil {
			return nil, "", err
		}
		u16 := make([]uint16, len(raw)/2)
		for i := range u16 {
			u16[i] = binary.LittleEndian.Uint16(raw[2*i:])
		}
		shown = string(utf16Decode(u16))
		cmd = exec.Command(PwshPath(), "-NoProfile", "-NonInteractive", "-EncodedCommand", strings.TrimSpace(enc))
	} else {
		cmd = exec.Command("sh", "-c", line)
	}
	pr := &proc{cmd: cmd, done: make(chan struct{})}
	cmd.Stdout = lockedWriter{&pr.mu, &pr.out}
	cmd.Stderr = lockedWriter{&pr.mu, &pr.errb}
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, "", err
	}
	pr.stdin = in
	if err := cmd.Start(); err != nil {
		return nil, "", err
	}
	go func() {
		err := cmd.Wait()
		pr.code = 0
		if err != nil {
			pr.code = 1
			if ee, ok := err.(*exec.ExitError); ok {
				pr.code = ee.ExitCode()
			}
		}
		close(pr.done)
	}()
	return pr, shown, nil
}

func utf16Decode(u []uint16) []rune {
	out := make([]rune, 0, len(u))
	for i := 0; i < len(u); i++ {
		c := u[i]
		if c >= 0xD800 && c < 0xDC00 && i+1 < len(u) {
			out = append(out, (rune(c)-0xD800)<<10+(rune(u[i+1])-0xDC00)+0x10000)
			i++
			continue
		}
		out = append(out, rune(c))
	}
	return out
}

// RDP is a fake RDP listener.
type RDP struct {
	Listener net.Listener
	Cert     tls.Certificate
	sel      atomic.Int32
}

// SetSelect sets the security protocol the server chooses: 2 (NLA, the
// default), 1 (TLS), 0 (legacy), or -1 to refuse negotiation.
func (r *RDP) SetSelect(v int) { r.sel.Store(int32(v)) }

// NewRDP starts a fake RDP listener.
func NewRDP(t testing.TB) *RDP {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &RDP{Listener: l, Cert: Cert(t, "rdp.test")}
	r.SetSelect(2)
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go r.handle(c)
		}
	}()
	return r
}

// Port is the listening port.
func (r *RDP) Port() int { return r.Listener.Addr().(*net.TCPAddr).Port }

func (r *RDP) handle(c net.Conn) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	hdr := make([]byte, 4)
	if _, err := io.ReadFull(c, hdr); err != nil {
		return
	}
	body := make([]byte, int(binary.BigEndian.Uint16(hdr[2:]))-4)
	if _, err := io.ReadFull(c, body); err != nil {
		return
	}
	sel := int(r.sel.Load())
	neg := make([]byte, 8)
	if sel < 0 {
		neg[0] = 0x03
		binary.LittleEndian.PutUint32(neg[4:], 5) // HYBRID_REQUIRED_BY_SERVER
	} else {
		neg[0] = 0x02
		binary.LittleEndian.PutUint32(neg[4:], uint32(sel))
	}
	neg[2] = 8
	x224 := append([]byte{6 + 8, 0xD0, 0, 0, 0x12, 0x34, 0}, neg...)
	pkt := append([]byte{3, 0, 0, 0}, x224...)
	binary.BigEndian.PutUint16(pkt[2:], uint16(len(pkt)))
	if _, err := c.Write(pkt); err != nil || sel <= 0 {
		return
	}
	tc := tls.Server(c, &tls.Config{Certificates: []tls.Certificate{r.Cert}})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = tc.HandshakeContext(ctx)
	_, _ = io.Copy(io.Discard, tc)
}
