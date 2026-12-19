package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// An empty token file (a crash between creating and writing it, or a
// person clearing it) gets a new token, never the empty one, with which
// no request could authenticate (header values are trimmed, so none
// equals "Bearer "); a short token is refused; a good one is kept.
func TestLoadTokenNeverEmpty(t *testing.T) {
	p := filepath.Join(t.TempDir(), "http.token")
	if err := os.WriteFile(p, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tok, err := loadToken(p)
	if err != nil || len(tok) != 64 {
		t.Fatalf("empty file: %q %v", tok, err)
	}
	if b, _ := os.ReadFile(p); strings.TrimSpace(string(b)) != tok {
		t.Fatalf("new token not stored: %q", b)
	}
	if again, err := loadToken(p); err != nil || again != tok {
		t.Fatalf("stored token not kept: %q %v", again, err)
	}
	if err := os.WriteFile(p, []byte("short\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadToken(p); err == nil {
		t.Fatal("short token accepted")
	}
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o600 {
		t.Fatalf("token file mode %o", fi.Mode().Perm())
	}
}

// A provider verb given a positional name says how to call it: with
// --ref, not an empty usage line.
func TestUsageNamesRequiredFlags(t *testing.T) {
	base := t.TempDir()
	for k, v := range map[string]string{"MCPD_CONFIG_DIR": base + "/c", "MCPD_STATE_DIR": base + "/s", "MCPD_CACHE_DIR": base + "/k",
		"MCPD_RUNTIME_DIR": base + "/r", "MCPD_SECRET_KEY": "", "CREDENTIALS_DIRECTORY": ""} {
		t.Setenv(k, v)
	}
	var out, errb bytes.Buffer
	if code := runCLIContext(context.Background(), []string{"mcpd", "p", "ssh", "host", "get", "web"}, strings.NewReader(""), &out, &errb); code == 0 {
		t.Fatal("positional name accepted")
	}
	if msg := errb.String(); !strings.Contains(msg, "--ref") {
		t.Fatalf("usage hint: %s", msg)
	}
}
