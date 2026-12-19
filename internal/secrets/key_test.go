package secrets

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"
)

func TestSealOpen(t *testing.T) {
	s, err := New(bytes.Repeat([]byte{7}, KeySize))
	if err != nil {
		t.Fatal(err)
	}
	box, err := s.Seal("aws", "token", []byte("hunter2"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(box, []byte("hunter2")) {
		t.Fatal("plaintext visible in ciphertext")
	}
	got, err := s.Open("aws", "token", box)
	if err != nil || string(got) != "hunter2" {
		t.Fatalf("got %q, %v", got, err)
	}
	if _, err := s.Open("gcp", "token", box); err == nil {
		t.Fatal("opened under another scope")
	}
	if _, err := s.Open("aws", "other", box); err == nil {
		t.Fatal("opened under another name")
	}
	if _, err := s.Open("", "x", []byte("short")); err == nil {
		t.Fatal("opened short input")
	}
	if _, err := New([]byte("short")); err == nil {
		t.Fatal("accepted short key")
	}
}

func TestLoadKeyCreatesAndReuses(t *testing.T) {
	t.Setenv("MCPD_SECRET_KEY", "")
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	p := filepath.Join(t.TempDir(), "sub", "secret.key")
	k1, err := LoadKey(p)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(p)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("key file mode: %v %v", fi.Mode(), err)
	}
	k2, err := LoadKey(p)
	if err != nil || !bytes.Equal(k1, k2) {
		t.Fatal("key changed between loads")
	}
}

func TestLoadKeySources(t *testing.T) {
	key := bytes.Repeat([]byte{1}, KeySize)
	enc := base64.StdEncoding.EncodeToString(key)

	t.Setenv("MCPD_SECRET_KEY", enc)
	if k, err := LoadKey("/nonexistent/key"); err != nil || !bytes.Equal(k, key) {
		t.Fatalf("env: %v", err)
	}
	t.Setenv("MCPD_SECRET_KEY", "!!!")
	if _, err := LoadKey("/nonexistent/key"); err == nil {
		t.Fatal("bad base64 accepted")
	}
	t.Setenv("MCPD_SECRET_KEY", base64.StdEncoding.EncodeToString([]byte("short")))
	if _, err := LoadKey("/nonexistent/key"); err == nil {
		t.Fatal("short key accepted")
	}

	t.Setenv("MCPD_SECRET_KEY", "")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "secret.key"), []byte(enc+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CREDENTIALS_DIRECTORY", dir)
	if k, err := LoadKey("/nonexistent/key"); err != nil || !bytes.Equal(k, key) {
		t.Fatalf("credential: %v", err)
	}
}
