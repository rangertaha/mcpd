package connect

import (
	"errors"
	"os"
	"testing"
	"time"
)

// fakeFS is an SFTP server without posix-rename whose rename refuses to
// overwrite, as plain SFTP v3 servers do.
type fakeFS struct {
	files    map[string]string
	failNext map[string]bool // rename onto these fails once
}

type fileInfo struct{ os.FileInfo }

func (fileInfo) IsDir() bool        { return false }
func (fileInfo) ModTime() time.Time { return time.Time{} }

func (f *fakeFS) HasExtension(string) (string, bool) { return "", false }
func (f *fakeFS) PosixRename(string, string) error   { return errors.New("unsupported") }
func (f *fakeFS) Lstat(p string) (os.FileInfo, error) {
	if _, ok := f.files[p]; !ok {
		return nil, os.ErrNotExist
	}
	return fileInfo{}, nil
}
func (f *fakeFS) Remove(p string) error { delete(f.files, p); return nil }
func (f *fakeFS) Rename(a, b string) error {
	if _, ok := f.files[b]; ok {
		return errors.New("file exists")
	}
	if f.failNext[b] {
		delete(f.failNext, b)
		return errors.New("disk full")
	}
	f.files[b] = f.files[a]
	delete(f.files, a)
	return nil
}

func TestReplaceFileFallback(t *testing.T) {
	fs := &fakeFS{files: map[string]string{"t": "new", "p": "old"}, failNext: map[string]bool{}}
	if err := replaceFile(fs, "t", "p"); err != nil || fs.files["p"] != "new" || len(fs.files) != 1 {
		t.Fatalf("replace: %v %v", err, fs.files)
	}
	// The second rename fails: the original is put back, not lost.
	fs = &fakeFS{files: map[string]string{"t": "new", "p": "old"}, failNext: map[string]bool{"p": true}}
	if err := replaceFile(fs, "t", "p"); err == nil || fs.files["p"] != "old" {
		t.Fatalf("failed replace lost the original: %v %v", err, fs.files)
	}
}
