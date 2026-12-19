package secrets

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"sync"
	"syscall"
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

// An empty key file left by a crash is replaced; key creation leaves no
// temporary files, and concurrent creators agree on one key.
func TestLoadKeyAtomic(t *testing.T) {
	t.Setenv("MCPD_SECRET_KEY", "")
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	dir := t.TempDir()
	p := dir + "/secret.key"
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	k, err := LoadKey(p)
	if err != nil || len(k) != KeySize {
		t.Fatalf("empty key file: %v", err)
	}
	if again, err := LoadKey(p); err != nil || !bytes.Equal(again, k) {
		t.Fatalf("reload: %v", err)
	}
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o600 {
		t.Fatalf("key file is %o", fi.Mode().Perm())
	}
	p2 := dir + "/two/secret.key"
	keys := make(chan []byte, 8)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			k, err := LoadKey(p2)
			if err != nil {
				t.Error(err)
			}
			keys <- k
		}()
	}
	wg.Wait()
	close(keys)
	first := <-keys
	for k := range keys {
		if !bytes.Equal(k, first) {
			t.Fatal("concurrent creators got different keys")
		}
	}
	if left, _ := filepath.Glob(dir + "/two/.secret.key-*"); len(left) > 0 {
		t.Fatalf("temp files left: %v", left)
	}
}

// Where hard links are not supported, the key is still created.
func TestLoadKeyWithoutLinks(t *testing.T) {
	t.Setenv("MCPD_SECRET_KEY", "")
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	link = func(string, string) error { return &os.LinkError{Op: "link", Err: syscall.EPERM} }
	defer func() { link = os.Link }()
	p := t.TempDir() + "/secret.key"
	k, err := LoadKey(p)
	if err != nil || len(k) != KeySize {
		t.Fatalf("no hard links: %v", err)
	}
	if again, err := LoadKey(p); err != nil || !bytes.Equal(again, k) {
		t.Fatalf("reload: %v", err)
	}
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o600 {
		t.Fatalf("key file is %o", fi.Mode().Perm())
	}
}
