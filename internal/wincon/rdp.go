package wincon

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"time"
)

// RDP security protocols (MS-RDPBCGR 2.2.1.1.1).
const (
	protoRDP      = 0x0
	protoSSL      = 0x1
	protoHybrid   = 0x2 // CredSSP (NLA)
	protoHybridEx = 0x8 // CredSSP with early user authorization
)

// RDPInfo is what an RDP handshake reveals about a server.
type RDPInfo struct {
	Addr        string    `json:"addr"`
	Security    string    `json:"security"` // rdp, tls, nla
	NLA         bool      `json:"nla"`
	CertPin     string    `json:"cert_pin,omitempty"`
	CertSubject string    `json:"cert_subject,omitempty"`
	CertExpires time.Time `json:"cert_expires,omitempty"`
	Millis      int64     `json:"millis"`
}

// ProbeRDP connects to an RDP server, negotiates security (asking for
// NLA or TLS) and, when TLS is used, returns its certificate. If pin is
// set, a different certificate is an error. No login is attempted.
func ProbeRDP(ctx context.Context, host string, port int, pin string, timeout time.Duration) (*RDPInfo, error) {
	if port == 0 {
		port = 3389
	}
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	start := time.Now()
	d := net.Dialer{Timeout: timeout}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("rdp %s: %w", addr, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))

	// TPKT + X.224 Connection Request + RDP_NEG_REQ.
	neg := []byte{0x01, 0x00, 0x08, 0x00, 0, 0, 0, 0}
	binary.LittleEndian.PutUint32(neg[4:], protoSSL|protoHybrid|protoHybridEx)
	x224 := append([]byte{byte(6 + len(neg)), 0xE0, 0, 0, 0, 0, 0}, neg...)
	pkt := append([]byte{3, 0, 0, 0}, x224...)
	binary.BigEndian.PutUint16(pkt[2:], uint16(len(pkt)))
	if _, err := conn.Write(pkt); err != nil {
		return nil, fmt.Errorf("rdp %s: %w", addr, err)
	}
	hdr := make([]byte, 4)
	if _, err := io.ReadFull(conn, hdr); err != nil {
		return nil, fmt.Errorf("rdp %s: no answer to connection request: %w", addr, err)
	}
	if hdr[0] != 3 {
		return nil, fmt.Errorf("rdp %s: not an RDP server (TPKT version %d)", addr, hdr[0])
	}
	n := int(binary.BigEndian.Uint16(hdr[2:]))
	if n < 11 || n > 512 {
		return nil, fmt.Errorf("rdp %s: bad reply length %d", addr, n)
	}
	body := make([]byte, n-4)
	if _, err := io.ReadFull(conn, body); err != nil {
		return nil, fmt.Errorf("rdp %s: %w", addr, err)
	}
	if body[1]&0xF0 != 0xD0 {
		return nil, fmt.Errorf("rdp %s: connection refused (X.224 code %#x)", addr, body[1])
	}
	info := &RDPInfo{Addr: addr, Security: "rdp"}
	selected := uint32(protoRDP)
	if len(body) >= 7+8 {
		resp := body[7:]
		switch resp[0] {
		case 0x02: // RDP_NEG_RSP
			selected = binary.LittleEndian.Uint32(resp[4:8])
		case 0x03: // RDP_NEG_FAILURE
			return nil, fmt.Errorf("rdp %s: server refused negotiation (code %d)", addr, binary.LittleEndian.Uint32(resp[4:8]))
		}
	}
	switch {
	case selected&(protoHybrid|protoHybridEx) != 0:
		info.Security, info.NLA = "nla", true
	case selected&protoSSL != 0:
		info.Security = "tls"
	default:
		info.Millis = time.Since(start).Milliseconds()
		return info, errors.New("rdp " + addr + ": server only offers legacy RDP security (no TLS): refuse to use it")
	}
	tc := tls.Client(conn, &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}) // mcpd:pinned: checked by pin below
	if err := tc.HandshakeContext(ctx); err != nil {
		return nil, fmt.Errorf("rdp %s: tls: %w", addr, err)
	}
	certs := tc.ConnectionState().PeerCertificates
	if len(certs) == 0 {
		return nil, fmt.Errorf("rdp %s: no certificate", addr)
	}
	leaf := certs[0]
	info.CertPin, info.CertSubject, info.CertExpires = Fingerprint(leaf), subject(leaf), leaf.NotAfter
	info.Millis = time.Since(start).Milliseconds()
	if pin != "" && pin != info.CertPin {
		return info, fmt.Errorf("rdp %s: certificate mismatch: got %s, pinned %s", addr, info.CertPin, pin)
	}
	return info, nil
}

func subject(c *x509.Certificate) string {
	if c.Subject.CommonName != "" {
		return c.Subject.CommonName
	}
	return c.Subject.String()
}
