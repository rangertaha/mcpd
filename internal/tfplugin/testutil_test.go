package tfplugin

import (
	"os"
	"testing"

	"github.com/rangertaha/mcpd/internal/mock"
)

var testProvider string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "mcpd-tp")
	if err != nil {
		panic(err)
	}
	testProvider, err = mock.BuildTFProvider(dir)
	if err != nil {
		panic(err)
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
