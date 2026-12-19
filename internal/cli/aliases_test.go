package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/urfave/cli/v3"
)

// checkTree fails on any two siblings sharing a name or alias.
func checkTree(t *testing.T, c *cli.Command, path string) {
	t.Helper()
	seen := map[string]string{}
	for _, sub := range c.Commands {
		for _, n := range append([]string{sub.Name}, sub.Aliases...) {
			if n == "h" || n == "help" {
				t.Errorf("%s %s: %q is help's", path, sub.Name, n)
			}
			if other, ok := seen[n]; ok {
				t.Errorf("%s: %q is both %s and %s", path, n, other, sub.Name)
			}
			seen[n] = sub.Name
		}
		checkTree(t, sub, path+" "+sub.Name)
	}
}

func find(c *cli.Command, path ...string) *cli.Command {
	for _, p := range path {
		var next *cli.Command
		for _, s := range c.Commands {
			if s.Name == p {
				next = s
			}
		}
		if next == nil {
			return nil
		}
		c = next
	}
	return c
}

func hasAlias(c *cli.Command, a string) bool {
	for _, x := range c.Aliases {
		if x == a {
			return true
		}
	}
	return false
}

func TestAliases(t *testing.T) {
	root := newRoot(&globals{}, context.Background())
	checkTree(t, root, "mcpd")
	for name, a := range topAliases {
		if c := find(root, name); c == nil || !hasAlias(c, a) {
			t.Errorf("mcpd %s should have alias %s", name, a)
		}
	}
	for _, name := range []string{"state", "serve", "config", "context", "plan", "plugin", "mcp"} {
		for _, a := range find(root, name).Aliases {
			if len(a) == 1 {
				t.Errorf("mcpd %s has one-letter alias %s", name, a)
			}
		}
	}
	for _, parent := range []string{"forward", "connect"} {
		for name, a := range subAliases {
			if c := find(root, parent, name); c != nil && !hasAlias(c, a) {
				t.Errorf("mcpd %s %s should have alias %s", parent, name, a)
			}
		}
	}
	if c := find(root, "plan", "unlock"); c == nil || hasAlias(c, "u") {
		t.Error("plan unlock and upgrade share u; neither gets it")
	}
	if c := find(root, "plan", "validate"); c == nil || !hasAlias(c, "v") {
		t.Error("plan validate should get v")
	}
}

// TestProviderAliases checks the generated provider tree.
func TestProviderAliases(t *testing.T) {
	e := newEnv(t)
	e.ok("", "plugin", "install", buildTestProvider(t), "--name", "mcpdtest")
	out := e.ok("", "p", "mcpdtest", "file", "--help")
	for _, want := range []string{"list, l", "create, c", "update, u", "delete, d", "import, i"} {
		if !strings.Contains(out, want) {
			t.Errorf("help lacks %q:\n%s", want, out)
		}
	}
	if !strings.Contains(e.ok("", "p", "mcpdtest", "--help"), "test, t") {
		t.Error("provider test should have t")
	}
	if out := e.ok("", "p", "ssh", "host", "--help"); !strings.Contains(out, "connect") || strings.Contains(out, "connect, c") {
		t.Errorf("host connect must not take c:\n%s", out)
	}
	// Letters work.
	e.ok("", "p", "mcpdtest", "echo", "r", "--input", "x")
	e.ok("", "f", "l")
	e.ok("", "c", "l")
}
