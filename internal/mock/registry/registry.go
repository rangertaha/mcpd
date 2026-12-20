// Package registry signs checksum files as a Terraform registry release
// does, for tests of registry installs.
package registry

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
)

// Signer holds a test signing key.
type Signer struct {
	e *openpgp.Entity
	// Key is the armored public key, as the registry gives it.
	Key string
}

// New makes a signing key.
func New(t testing.TB) *Signer {
	t.Helper()
	e, err := openpgp.NewEntity("test", "", "test@example.com", nil)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	w, err := armor.Encode(&buf, openpgp.PublicKeyType, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Serialize(w); err != nil {
		t.Fatal(err)
	}
	w.Close()
	return &Signer{e: e, Key: buf.String()}
}

// Sums returns a SHA256SUMS file for files (name -> hex sum) and its
// detached signature.
func (s *Signer) Sums(t testing.TB, files map[string]string) (sums, sig []byte) {
	t.Helper()
	var b bytes.Buffer
	for name, sum := range files {
		fmt.Fprintf(&b, "%s  %s\n", sum, name)
	}
	var sb bytes.Buffer
	if err := openpgp.DetachSign(&sb, s.e, bytes.NewReader(b.Bytes()), nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes(), sb.Bytes()
}

// Keys is the signing_keys value of a registry download response.
func (s *Signer) Keys() map[string]any {
	return map[string]any{"gpg_public_keys": []map[string]string{{"key_id": fmt.Sprintf("%X", s.e.PrimaryKey.KeyId), "ascii_armor": s.Key}}}
}
