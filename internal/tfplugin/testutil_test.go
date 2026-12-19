package tfplugin

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

var testProvider string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "mcpd-tp")
	if err != nil {
		panic(err)
	}
	testProvider = filepath.Join(dir, "terraform-provider-mcpdtest")
	out, err := exec.Command("go", "build", "-o", testProvider, "../testprovider").CombinedOutput()
	if err != nil {
		panic(string(out))
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func mustT[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}
