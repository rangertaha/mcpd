package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

// Commands on things that do not exist say so, naming them: no empty
// tables, no lost ids. Context keys must be usable names.
func TestMissingThingsReported(t *testing.T) {
	base := t.TempDir()
	for k, v := range map[string]string{"MCPD_CONFIG_DIR": base + "/c", "MCPD_STATE_DIR": base + "/s", "MCPD_CACHE_DIR": base + "/k",
		"MCPD_RUNTIME_DIR": base + "/r", "MCPD_SECRET_KEY": "", "CREDENTIALS_DIRECTORY": ""} {
		t.Setenv(k, v)
	}
	mcpd := func(args ...string) (int, string) {
		var out, errb bytes.Buffer
		code := runCLIContext(context.Background(), append([]string{"mcpd"}, args...), strings.NewReader(""), &out, &errb)
		return code, out.String() + errb.String()
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"run", "show", "999"}, `run "999": not found`},
		{[]string{"state", "show", "nope"}, `plan "nope": not found`},
		{[]string{"state", "history", "nope"}, `plan "nope": not found`},
		{[]string{"plugin", "remove", "mcp"}, "built-in provider"},
		{[]string{"context", "set", "_", "", "x"}, "context key is empty"},
		{[]string{"context", "set", "_", "two words", "x"}, "no spaces"},
		{[]string{"secret", "set", "pin", "--value", "123"}, "can't be scrubbed"},
	} {
		code, out := mcpd(c.args...)
		if code == 0 || !strings.Contains(out, c.want) {
			t.Errorf("mcpd %s: exit %d, want %q in:\n%s", strings.Join(c.args, " "), code, c.want, out)
		}
	}
	if code, out := mcpd("context", "set", "_", "oncall", "ops"); code != 0 {
		t.Fatalf("plain key refused: %s", out)
	}
}
