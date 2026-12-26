package lint

import (
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
)

func TestCLIOut(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), CLIOut, "example.com/internal/cli")
}

func TestToolWrap(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), ToolWrap, "example.com/internal/server")
}

func TestSpecOwner(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), SpecOwner, "example.com/internal/store", "example.com/internal/engine", "example.com/internal/other")
}

func TestInsecureTLS(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), InsecureTLS, "example.com/internal/tlsuse")
}

func TestBoundary(t *testing.T) {
	old := BoundaryAllowlist
	defer func() { BoundaryAllowlist = old }()
	BoundaryAllowlist = "# test\ninternal/cli/a.go (*store.Store).GetPlan 1\ninternal/cli/a.go (*store.Store).Gone 2\ninternal/cli/a.go (*store.Store).Save 1\n"
	analysistest.Run(t, analysistest.TestData(), Boundary, "example.com/b/internal/cli")
}

// The real allowlist parses, every entry names a front-end Go file, and
// malformed lines are refused.
func TestAllowlistWellFormed(t *testing.T) {
	m, err := parseAllowlist(allowlistText)
	if err != nil {
		t.Fatal(err)
	}
	for k := range m {
		if !strings.HasSuffix(k.file, ".go") || !(strings.HasPrefix(k.file, "internal/cli/") || strings.HasPrefix(k.file, "internal/server/")) {
			t.Errorf("entry for %s: not a front-end file", k.file)
		}
	}
	for _, bad := range []string{"internal/cli/a.go x", "internal/cli/a.go x 0", "internal/cli/a.go x y", "a b c d"} {
		if _, err := parseAllowlist(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
