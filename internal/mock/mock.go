// Package mock holds mcpd's offline test doubles: a Terraform provider
// (tfprovider), a signing provider registry (registry) and, as tests
// need them, hostile providers and MCP servers. Everything is
// deterministic and loopback-only; nothing here reaches a real service.
package mock

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// TFProviderPkg is the import path of the mock Terraform provider.
const TFProviderPkg = "github.com/rangertaha/mcpd/internal/mock/tfprovider"

// TFProviderName is the file name the mock provider is built as.
const TFProviderName = "terraform-provider-mcpdtest"

// BuildTFProvider builds the mock Terraform provider into dir and
// returns its path.
func BuildTFProvider(dir string) (string, error) {
	bin := filepath.Join(dir, TFProviderName)
	if out, err := exec.Command("go", "build", "-o", bin, TFProviderPkg).CombinedOutput(); err != nil {
		return "", &BuildError{Out: string(out), Err: err}
	}
	return bin, nil
}

// TFProvider builds the mock Terraform provider into a test temp dir.
func TFProvider(t testing.TB) string {
	t.Helper()
	bin, err := BuildTFProvider(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return bin
}

// BuildError is a failed build, with the compiler's output.
type BuildError struct {
	Out string
	Err error
}

func (e *BuildError) Error() string { return e.Err.Error() + "\n" + e.Out }
func (e *BuildError) Unwrap() error { return e.Err }
