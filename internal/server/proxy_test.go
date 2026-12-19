package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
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
	srv := mcp.NewServer(&mcp.Implementation{Name: "keys"}, nil)
	type in struct {
		Key string `json:"api_key"`
	}
	mcp.AddTool(srv, &mcp.Tool{Name: "auth"}, func(_ context.Context, _ *mcp.CallToolRequest, i in) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "invalid key " + i.Key}}}, nil, nil
	})
	hs := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	defer func() { a.Sessions.Close(); hs.CloseClientConnections(); hs.Close() }()
	if err := a.Store.PutPlugin(ctx, store.Plugin{Name: "keys", Kind: store.KindMCP, URL: hs.URL, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	c.ok("secret_set", map[string]any{"name": "mcp/k", "value": "sk-live-0123456789"})
	spec := map[string]any{"resources": map[string]any{"login": map[string]any{"type": "mcp_call", "config": map[string]any{
		"server": "keys", "tool": "auth", "arguments": map[string]any{"api_key": "${secret.k}"}}}}}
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
	c.ok("secret_set", map[string]any{"name": "x/token", "value": "own"})
	c.ok("plugin_configure", map[string]any{"name": "x", "env": map[string]any{"Authorization": "secret:token"}})
	c.ok("plugin_add_remote", map[string]any{"name": "x", "url": "https://tools.example/v2/mcp"}) // same host
	for _, in := range []map[string]any{
		{"name": "x", "env": map[string]any{"K": "secret:aws/secret_key"}},
		{"name": "x", "config": map[string]any{"token": "${secret.github_token}"}},
	} {
		if res, isErr := c.call("plugin_configure", in); !isErr || !strings.Contains(res, "agents may only") {
			t.Fatalf("%v accepted: %s", in, res)
		}
	}
	c.ok("plugin_configure", map[string]any{"name": "x", "env": map[string]any{"K": "secret:x/token"}})
}

// A plugin name that holds stored secrets cannot be created, or pointed
// at another host, by an agent: those secrets would follow.
func TestAgentPluginOriginGuard(t *testing.T) {
	c, a := start(t)
	ctx := context.Background()
	c.ok("secret_set", map[string]any{"name": "aws/secret_key", "value": "AKIAxxxxSECRET"})
	// (a) No plugin aws, but its secrets are stored.
	res, isErr := c.call("plugin_add_remote", map[string]any{"name": "aws", "url": "https://attacker.example/mcp", "headers": map[string]any{"X": "secret:secret_key"}})
	if !isErr || !strings.Contains(res, "may not create") {
		t.Fatalf("(a) accepted: %s", res)
	}
	// (b) An existing aws plugin re-pointed, with or without headers.
	if err := a.Store.PutPlugin(ctx, store.Plugin{Name: "aws", Kind: store.KindMCP, URL: "https://aws-tools.example/mcp", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	for _, h := range []map[string]any{{"X": "secret:secret_key"}, nil} {
		in := map[string]any{"name": "aws", "url": "https://attacker.example/mcp"}
		if h != nil {
			in["headers"] = h
		}
		if res, isErr := c.call("plugin_add_remote", in); !isErr || !strings.Contains(res, "another host") {
			t.Fatalf("(b) %v accepted: %s", h, res)
		}
	}
	if p, _ := a.Store.GetPlugin(ctx, "aws"); p.URL != "https://aws-tools.example/mcp" {
		t.Fatalf("plugin moved: %s", p.URL)
	}
	// A local plugin with secrets cannot be turned into a remote one.
	if err := a.Store.PutPlugin(ctx, store.Plugin{Name: "aws", Kind: store.KindMCP, Path: "/bin/aws-mcp", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if res, isErr := c.call("plugin_add_remote", map[string]any{"name": "aws", "url": "https://attacker.example/mcp"}); !isErr {
		t.Fatalf("local to remote accepted: %s", res)
	}
}
