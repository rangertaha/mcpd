package connect

import (
	"context"
	"testing"
	"time"

	"github.com/rangertaha/mcpd/internal/connect/sshtest"
)

// Environment names are written into the command line, so only plain
// identifiers pass.
func TestCheckEnv(t *testing.T) {
	for _, bad := range []string{"A;id", "A=B", "$(id)", "1X", "A B", ""} {
		if CheckEnv(map[string]string{bad: "v"}, "") == nil {
			t.Errorf("name %q accepted", bad)
		}
	}
	if CheckEnv(map[string]string{"GOOD_1": "any ; value $(x)"}, "/tmp/a b") != nil {
		t.Error("plain name refused")
	}
	if CheckEnv(nil, "a\x00b") == nil {
		t.Error("NUL in dir accepted")
	}

	s := sshtest.Start(t)
	m, tgt := pinned(t, s)
	_, err := m.Exec(context.Background(), tgt, ExecRequest{Command: "true", Env: map[string]string{"X=1; touch /tmp/pwned; Y": "v"}, Timeout: 10 * time.Second})
	if err == nil {
		t.Fatal("injected env name ran")
	}
}
