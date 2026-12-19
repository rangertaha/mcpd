package connect

import (
	"net"
	"testing"
	"time"
)

func FuzzParseForward(f *testing.F) {
	for _, s := range []string{"8080:db:5432", "0.0.0.0:80:web:80", "[::1]:8080:[fe80::1]:22", "5432:5432", ":", "a:b:c:d:e", "99999:x:1"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		sp, err := ParseForward(s)
		if err == nil {
			if sp.Port < 0 || sp.Port > 65535 || sp.RemotePort < 1 || sp.RemotePort > 65535 || sp.RemoteHost == "" || sp.Bind == "" {
				t.Fatalf("%q accepted as %+v", s, sp)
			}
			_ = sp.String()
		}
		if d, err := ParseDynamic(s); err == nil && (d.Port < 0 || d.Port > 65535 || d.Bind == "") {
			t.Fatalf("dynamic %q: %+v", s, d)
		}
	})
}

// The SOCKS handshake must never hang or panic on hostile clients.
func FuzzSocksHandshake(f *testing.F) {
	f.Add([]byte{5, 1, 0, 5, 1, 0, 3, 4, 'h', 'o', 's', 't', 0, 80})
	f.Add([]byte{5, 1, 0, 5, 1, 0, 1, 127, 0, 0, 1, 0, 22})
	f.Add([]byte{5, 1, 0, 5, 1, 0, 4, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 1, 187})
	f.Add([]byte{4, 1})
	f.Fuzz(func(t *testing.T, in []byte) {
		a, b := net.Pipe()
		defer a.Close()
		go func() {
			defer b.Close()
			b.SetDeadline(time.Now().Add(time.Second))
			b.Write(in)
			buf := make([]byte, 512)
			for {
				if _, err := b.Read(buf); err != nil {
					return
				}
			}
		}()
		a.SetDeadline(time.Now().Add(time.Second))
		host, port, err := socksHandshake(a)
		if err == nil && (host == "" || port < 0 || port > 65535) {
			t.Fatalf("accepted %v as %q:%d", in, host, port)
		}
	})
}
