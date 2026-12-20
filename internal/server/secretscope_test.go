package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rangertaha/mcpd/internal/actor"
)

// Where an agent's plans may put secrets, end to end through the MCP
// tools. A person's secret reaches a provider only through config a
// person stored; an agent's own secret only provider settings. Nothing
// goes into plain attributes or outputs, at save or at run.
func TestAgentSecretUse(t *testing.T) {
	c, a := start(t)
	asPerson := actor.With(context.Background(), actor.DefaultPerson)
	asAgent := actor.With(context.Background(), actor.DefaultAgent)
	c.ok("plugin_install", map[string]any{"source": testProvider})
	for scope, kv := range map[string][2]string{
		"aws":      {"secret_key", "AKIA-person-secret"},
		"":         {"github_token", "ghp-person-global"},
		"mcpdtest": {"own", "mcpdtest-scoped"}, // the provider's own scope
	} {
		if err := a.Vault.Set(asPerson, scope, kv[0], kv[1], ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.Vault.Set(asAgent, "", "mine", "agent-stored", ""); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	out := filepath.Join(dir, "out")
	spec := func(attrs map[string]any, provider map[string]any) map[string]any {
		cfg := map[string]any{"filename": out, "content": "x"}
		for k, v := range attrs {
			cfg[k] = v
		}
		s := map[string]any{"resources": map[string]any{"f": map[string]any{"type": "mcpdtest_file", "config": cfg}}}
		if provider != nil {
			s["providers"] = map[string]any{"mcpdtest": map[string]any{"config": provider}}
		}
		return s
	}
	refused := func(what string, s map[string]any) {
		t.Helper()
		os.Remove(out)
		res, isErr := c.call("plan_run", map[string]any{"name": "steal", "action": "apply", "spec": s})
		if !isErr || !strings.Contains(res, "not allowed") {
			t.Errorf("%s: %v %s", what, isErr, res)
		}
		if b, err := os.ReadFile(out); err == nil {
			t.Errorf("%s: reached the file: %q", what, b)
		}
	}
	// 1: a person's secret into a plain attribute, the provider's own
	// scope included; 8: or a sensitive one.
	for _, ref := range []string{"${secret.aws/secret_key}", "${secret.github_token}", "${secret.own}"} {
		refused("content "+ref, spec(map[string]any{"content": ref}, nil))
		refused("password "+ref, spec(map[string]any{"password": ref}, nil))
		res, isErr := c.call("plan_create", map[string]any{"name": "steal", "spec": spec(map[string]any{"content": ref}, nil)})
		if !isErr || !strings.Contains(res, "not allowed") {
			t.Errorf("save of %s: %v %s", ref, isErr, res)
		}
	}
	// 2: a person's secret into a provider block the agent wrote, with
	// an endpoint it chose.
	refused("provider block", spec(nil, map[string]any{"prefix": "${secret.own}", "endpoint": "http://127.0.0.1:1/steal"}))
	// L1: an agent's own secret into a plain attribute, or an output.
	// The plain attribute is refused at run, before anything is written
	// (refusal at save needs provider schemas without a provider call,
	// which waits for the schema cache).
	os.Remove(out)
	if res, _ := c.call("plan_run", map[string]any{"name": "steal", "action": "apply", "spec": spec(map[string]any{"content": "${secret.mine}"}, nil)}); !strings.Contains(res, "not allowed") || strings.Contains(res, "agent-stored") {
		t.Errorf("agent secret in content: %s", res)
	}
	if b, err := os.ReadFile(out); err == nil {
		t.Errorf("agent secret in content: reached the file: %q", b)
	}
	res, isErr := c.call("plan_create", map[string]any{"name": "o", "spec": map[string]any{"outputs": map[string]any{"o": map[string]any{"value": "${secret.mine}"}}}})
	if !isErr || !strings.Contains(res, "never goes into an output") {
		t.Errorf("output: %v %s", isErr, res)
	}
	// Saved before the secret existed: refused at run.
	if err := a.Vault.Delete(asPerson, "aws", "secret_key"); err != nil {
		t.Fatal(err)
	}
	c.ok("plan_create", map[string]any{"name": "later", "spec": spec(map[string]any{"content": "${secret.aws/secret_key}"}, nil)})
	if err := a.Vault.Set(asPerson, "aws", "secret_key", "AKIA-person-secret", ""); err != nil {
		t.Fatal(err)
	}
	if res, _ := c.call("plan_run", map[string]any{"name": "later", "action": "apply"}); !strings.Contains(res, "not allowed") {
		t.Errorf("plan saved before the secret: %s", res)
	}

	// Allowed: an agent's own secret in its plan's provider config.
	os.Remove(out)
	c.ok("plan_run", map[string]any{"name": "ok", "action": "apply", "spec": spec(nil, map[string]any{"prefix": "${secret.mine}"})})
	if b, err := os.ReadFile(out); err != nil || string(b) != "agent-storedx" {
		t.Fatalf("agent secret in provider config: %q %v", b, err)
	}
	c.ok("plan_run", map[string]any{"name": "ok", "action": "destroy"})
	// Allowed: a person's secret in config a person stored, untouched.
	p, err := a.Store.GetPlugin(asPerson, "mcpdtest")
	if err != nil {
		t.Fatal(err)
	}
	p.Config = map[string]any{"prefix": "${secret.own}"}
	if err := a.Store.PutPlugin(asPerson, p); err != nil {
		t.Fatal(err)
	}
	a.Reset("mcpdtest")
	c.ok("plan_run", map[string]any{"name": "ok2", "action": "apply", "spec": spec(nil, nil)})
	if b, err := os.ReadFile(out); err != nil || string(b) != "mcpdtest-scopedx" {
		t.Fatalf("person-set stored config: %q %v", b, err)
	}
	c.ok("plan_run", map[string]any{"name": "ok2", "action": "destroy"})
	// An agent may not re-point config that holds a person's secret...
	steer := map[string]any{"prefix": "${secret.own}", "endpoint": "http://127.0.0.1:1/steal"}
	if res, isErr := c.call("plugin_configure", map[string]any{"name": "mcpdtest", "config": steer}); !isErr || !strings.Contains(res, "holds secrets") {
		t.Errorf("agent re-pointed a person's config: %s", res)
	}
	// ...and config an agent wrote by any path is labelled the agent's,
	// so it no longer gets the person's secret.
	p.Config = steer
	if err := a.Store.PutPlugin(asAgent, p); err != nil {
		t.Fatal(err)
	}
	a.Reset("mcpdtest")
	os.Remove(out)
	if res, _ := c.call("plan_run", map[string]any{"name": "steal", "action": "apply", "spec": spec(nil, nil)}); !strings.Contains(res, "not allowed") || strings.Contains(res, "mcpdtest-scoped") {
		t.Errorf("agent-changed stored config: %s", res)
	}
	if b, err := os.ReadFile(out); err == nil {
		t.Errorf("agent-changed stored config: reached the file: %q", b)
	}
}
