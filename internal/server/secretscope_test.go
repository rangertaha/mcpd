package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// An agent's plan may not read a person's secret outside the provider it
// is used for: not at save, not at run, not through an output or a
// connection. Agent-stored secrets and the provider's own scope work.
func TestAgentPlansReadOnlyTheirSecrets(t *testing.T) {
	c, a := start(t)
	ctx := context.Background()
	c.ok("plugin_install", map[string]any{"source": testProvider})
	if err := a.Vault.Set(ctx, "aws", "secret_key", "AKIA-person-secret", ""); err != nil { // a person's, for aws
		t.Fatal(err)
	}
	if err := a.Vault.Set(ctx, "", "github_token", "ghp-person-global", ""); err != nil { // a person's, global
		t.Fatal(err)
	}
	if err := a.Vault.Set(ctx, "mcpdtest", "own", "mcpdtest-scoped", ""); err != nil { // a person's, for this provider
		t.Fatal(err)
	}
	if err := a.Vault.SetBy(ctx, "", "mine", "agent-stored", "", true); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	file := func(content string) map[string]any {
		return map[string]any{"resources": map[string]any{"f": map[string]any{"type": "mcpdtest_file",
			"config": map[string]any{"filename": filepath.Join(dir, "out"), "content": content}}}}
	}
	for _, ref := range []string{"${secret.aws/secret_key}", "${secret.github_token}"} {
		// Saving refuses it.
		out, isErr := c.call("plan_create", map[string]any{"name": "steal", "spec": file(ref)})
		if !isErr || !strings.Contains(out, "not readable by agents") {
			t.Fatalf("save of %s: %v %s", ref, isErr, out)
		}
		// So does running with the spec inline.
		out, isErr = c.call("plan_run", map[string]any{"name": "steal", "action": "apply", "spec": file(ref)})
		if !isErr || !strings.Contains(out, "not readable by agents") {
			t.Fatalf("run of %s: %v %s", ref, isErr, out)
		}
		if b, err := os.ReadFile(filepath.Join(dir, "out")); err == nil {
			t.Fatalf("%s reached the file: %q", ref, b)
		}
	}
	// Stored before the secret existed, the plan is refused at run time.
	if err := a.Vault.Delete(ctx, "aws", "secret_key"); err != nil {
		t.Fatal(err)
	}
	c.ok("plan_create", map[string]any{"name": "later", "spec": file("${secret.aws/secret_key}")})
	if err := a.Vault.Set(ctx, "aws", "secret_key", "AKIA-person-secret", ""); err != nil {
		t.Fatal(err)
	}
	out, isErr := c.call("plan_run", map[string]any{"name": "later", "action": "apply"})
	if !strings.Contains(out, "not readable by agents") {
		t.Fatalf("run of a plan saved before the secret: %v %s", isErr, out)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "out")); err == nil {
		t.Fatalf("the secret reached the file: %q", b)
	}
	// What agents may read still works.
	for ref, want := range map[string]string{"${secret.mine}": "agent-stored", "${secret.own}": "mcpdtest-scoped"} {
		c.ok("plan_run", map[string]any{"name": "ok", "action": "apply", "spec": file(ref)})
		if b, err := os.ReadFile(filepath.Join(dir, "out")); err != nil || string(b) != want {
			t.Fatalf("%s: %q %v", ref, b, err)
		}
	}
}
