// Package secrets encrypts secret values at rest.
//
// Values are sealed with XChaCha20-Poly1305. The scope and name are bound
// in as additional data, so a ciphertext copied to another secret's row
// fails to open. The 32-byte key comes from, in order: MCPD_SECRET_KEY
// (base64), a systemd credential named "secret.key", or a key file that
// mcpd creates with mode 0600 on first use.
package secrets

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"golang.org/x/crypto/chacha20poly1305"
)

// KeySize is the length of the master key in bytes.
const KeySize = chacha20poly1305.KeySize

// Sealer encrypts and decrypts secret values.
type Sealer struct{ key []byte }

// New returns a Sealer for a 32-byte key.
func New(key []byte) (*Sealer, error) {
	if len(key) != KeySize {
		return nil, fmt.Errorf("secret key is %d bytes, want %d", len(key), KeySize)
	}
	return &Sealer{key: append([]byte(nil), key...)}, nil
}

// LoadKey finds the master key, creating keyFile if no key exists yet.
func LoadKey(keyFile string) ([]byte, error) {
	if v := os.Getenv("MCPD_SECRET_KEY"); v != "" {
		return decodeKey(v, "MCPD_SECRET_KEY")
	}
	if dir := os.Getenv("CREDENTIALS_DIRECTORY"); dir != "" {
		p := filepath.Join(dir, "secret.key")
		if b, err := os.ReadFile(p); err == nil {
			return decodeKey(string(b), p)
		}
	}
	b, err := os.ReadFile(keyFile)
	if err == nil && len(b) == 0 {
		// Left empty by a crash between create and write in an older
		// version: no key was ever in it, so nothing was sealed with it.
		if rerr := os.Remove(keyFile); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			return nil, rerr
		}
		err = os.ErrNotExist
	}
	if err == nil {
		return decodeKey(string(b), keyFile)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	key := make([]byte, KeySize)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(keyFile), 0o700); err != nil {
		return nil, err
	}
	// Written whole to a temporary file, then linked into place: the key
	// file appears complete or not at all, and the link fails if another
	// process made one first.
	tmp, err := os.CreateTemp(filepath.Dir(keyFile), ".secret.key-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return nil, err
	}
	if _, err := tmp.WriteString(base64.StdEncoding.EncodeToString(key) + "\n"); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	err = link(tmp.Name(), keyFile)
	if errors.Is(err, os.ErrExist) {
		return LoadKey(keyFile) // another process made it first: use theirs
	}
	if err != nil && linkUnsupported(err) {
		// No hard links here (vfat, some network and FUSE file systems):
		// create it exclusively and write it in place, as before.
		err = writeExclusive(keyFile, key)
		if errors.Is(err, os.ErrExist) {
			return LoadKey(keyFile)
		}
	}
	if err != nil {
		return nil, err
	}
	// The link (or the new file) must survive a crash before any secret
	// is sealed with this key: sync the directory that holds it.
	// Windows cannot fsync a directory (opening one for Sync is refused)
	// and NTFS makes the rename durable itself.
	if runtime.GOOS == "windows" {
		return key, nil
	}
	if d, err := os.Open(filepath.Dir(keyFile)); err == nil {
		serr := d.Sync()
		d.Close()
		if serr != nil && !errors.Is(serr, syscall.EINVAL) {
			return nil, serr
		}
	}
	return key, nil
}

// link is os.Link; tests replace it.
var link = os.Link

// linkUnsupported says whether err means the file system has no hard
// links.
func linkUnsupported(err error) bool {
	return errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.EXDEV)
}

// writeExclusive creates path, which must not exist, and writes the key.
func writeExclusive(path string, key []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(base64.StdEncoding.EncodeToString(key) + "\n"); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func decodeKey(s, from string) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
	if err != nil {
		return nil, fmt.Errorf("%s: secret key is not base64: %w", from, err)
	}
	if len(key) != KeySize {
		return nil, fmt.Errorf("%s: secret key is %d bytes, want %d", from, len(key), KeySize)
	}
	return key, nil
}

func aad(scope, name string) []byte { return []byte("mcpd-secret\x00" + scope + "\x00" + name) }

// Seal encrypts value for the secret scope/name.
func (s *Sealer) Seal(scope, name string, value []byte) ([]byte, error) {
	aead, err := chacha20poly1305.NewX(s.key)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, aead.NonceSize(), aead.NonceSize()+len(value)+aead.Overhead())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return aead.Seal(nonce, nonce, value, aad(scope, name)), nil
}

// Open decrypts a value sealed for scope/name.
func (s *Sealer) Open(scope, name string, sealed []byte) ([]byte, error) {
	aead, err := chacha20poly1305.NewX(s.key)
	if err != nil {
		return nil, err
	}
	if len(sealed) < aead.NonceSize()+aead.Overhead() {
		return nil, errors.New("sealed secret is too short")
	}
	nonce, box := sealed[:aead.NonceSize()], sealed[aead.NonceSize():]
	out, err := aead.Open(nil, nonce, box, aad(scope, name))
	if err != nil {
		return nil, fmt.Errorf("secret %q cannot be decrypted (wrong key?)", qualified(scope, name))
	}
	return out, nil
}

func qualified(scope, name string) string {
	if scope == "" {
		return name
	}
	return scope + "/" + name
}
