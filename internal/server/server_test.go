package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/rangertaha/mcpd/internal/actor"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/rangertaha/mcpd/internal/app"
	"github.com/rangertaha/mcpd/internal/mock"
	"github.com/rangertaha/mcpd/internal/paths"
)

var testProvider string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "mcpd-server")
	if err != nil {
		panic(err)
	}
	if testProvider, err = mock.BuildTFProvider(dir); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

type client struct {
	t  *testing.T
	cs *mcp.ClientSession
}

func (c *client) call(name string, args any) (string, bool) {
	c.t.Helper()
	res, err := c.cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		c.t.Fatalf("%s: %v", name, err)
	}
	return res.Content[0].(*mcp.TextContent).Text, res.IsError
}

func (c *client) ok(name string, args any) map[string]any {
	c.t.Helper()
	text, isErr := c.call(name, args)
	if isErr {
		c.t.Fatalf("%s: %s", name, text)
	}
	var out map[string]any
	_ = json.Unmarshal([]byte(text), &out)
	return out
}

func start(t *testing.T) (*client, *app.App) {
	t.Helper()
	base := t.TempDir()
	t.Setenv("MCPD_SECRET_KEY", "")
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	a, err := app.Open(context.Background(), paths.Dirs{Config: filepath.Join(base, "c"), State: filepath.Join(base, "s"),
		Cache: filepath.Join(base, "k"), Runtime: filepath.Join(base, "r")}, app.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	// Tests are offline: an install that gets past a guard fails here
	// instead of reaching GitHub or a registry.
	a.Installer.HTTP = &http.Client{Transport: offline{}}
	return startWith(t, a), a
}

// offline refuses every request.
type offline struct{}

func (offline) RoundTrip(r *http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("offline test: refused %s", r.URL.Host)
}

// startWith connects a new agent session to a server over a.
func startWith(t *testing.T, a *app.App) *client {
	t.Helper()
	st, ct := mcp.NewInMemoryTransports()
	srv := New(a)
	ss, err := srv.Connect(context.Background(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test-agent", Version: "1.0"}, nil).Connect(context.Background(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close(); ss.Close() })
	return &client{t: t, cs: cs}
}

func TestAgentWorkflow(t *testing.T) {
	c, a := start(t)
	dir := t.TempDir()

	// Install the test provider from a local path.
	p := c.ok("plugin_install", map[string]any{"source": testProvider})
	if p["name"] != "mcpdtest" || p["kind"] != "terraform" {
		t.Fatalf("install %v", p)
	}
	// Shorter than the scrubbing floor (so not redacted from the outputs
	// checked below), hence stored directly, as an agent would, rather
	// than through secret_set.
	if err := a.Vault.Set(actor.With(context.Background(), actor.DefaultAgent), "mcpdtest", "prefix", "> ", ""); err != nil {
		t.Fatal(err)
	}
	c.ok("context_set", map[string]any{"scope": "site", "key": "msg", "value": map[string]any{"text": "hi"}})
	c.ok("plugin_configure", map[string]any{"name": "mcpdtest", "config": map[string]any{"prefix": "${secret.prefix}"}})

	spec := map[string]any{
		"variables": map[string]any{"dir": dir},
		"resources": map[string]any{
			"a": map[string]any{"type": "mcpdtest_file", "config": map[string]any{"filename": "${var.dir}/a", "content": "${context.site.msg.text}"}},
			"b": map[string]any{"type": "mcpdtest_file", "config": map[string]any{"filename": "${var.dir}/b", "content": "${resource.a.written}"}},
		},
		"outputs": map[string]any{"b": "${resource.b.written}"},
	}
	v := c.ok("plan_validate", map[string]any{"spec": spec})
	if v["valid"] != true {
		t.Fatalf("validate %v", v)
	}
	// One request: create the plan and apply the whole DAG.
	rep := c.ok("plan_run", map[string]any{"name": "site", "spec": spec, "action": "apply"})
	if rep["status"] != "ok" || rep["outputs"].(map[string]any)["b"] != "> > hi" {
		t.Fatalf("apply %v", rep)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "b"))
	if string(b) != "> > hi" {
		t.Fatalf("b = %q", b)
	}

	// Query without network.
	st := c.ok("state_get", map[string]any{"plan": "site", "address": "resource.a", "path": "written"})
	if st["value"] != "> hi" {
		t.Fatalf("state %v", st)
	}
	g := c.ok("graph_get", map[string]any{"plan": "site", "address": "resource.a"})
	if g["nodes"].([]any)[0] != "resource.b" {
		t.Fatalf("graph %v", g)
	}
	pg := c.ok("plan_get", map[string]any{"name": "site"})
	if pg["status"] != "applied" || len(pg["nodes"].([]any)) != 2 {
		t.Fatalf("plan_get %v", pg)
	}
	text, _ := c.call("state_history", map[string]any{"plan": "site", "address": "resource.b"})
	if !strings.Contains(text, `"action":"create"`) {
		t.Fatalf("history %s", text)
	}

	// Async run, then wait.
	j := c.ok("plan_run", map[string]any{"name": "site", "action": "plan", "wait": false})
	w := c.ok("run_wait", map[string]any{"id": j["job"]})
	if w["status"] != "ok" {
		t.Fatalf("wait %v", w)
	}
	if r := c.ok("run_get", map[string]any{"id": j["job"]}); r["job"] == nil {
		t.Fatalf("run_get %v", r)
	}

	// Secrets never come back; context history has the agent as author.
	text, _ = c.call("secret_list", map[string]any{"all": true})
	if strings.Contains(text, "> ") || !strings.Contains(text, "prefix") {
		t.Fatalf("secret_list %s", text)
	}
	text, _ = c.call("context_history", map[string]any{"scope": "site", "key": "msg"})
	if !strings.Contains(text, "agent:test-agent/1.0") {
		t.Fatalf("author %s", text)
	}

	// Schema, refusals and cleanup.
	sc := c.ok("plugin_schema", map[string]any{"name": "mcp"})
	if len(sc["resources"].([]any)) != 1 {
		t.Fatalf("mcp schema %v", sc)
	}
	if text, isErr := c.call("plan_delete", map[string]any{"name": "site"}); !isErr || !strings.Contains(text, "still manages 2") {
		t.Fatalf("delete guard %s", text)
	}
	if d := c.ok("plan_run", map[string]any{"name": "site", "action": "destroy"}); d["status"] != "ok" {
		t.Fatalf("destroy %v", d)
	}
	c.ok("plan_delete", map[string]any{"name": "site"})
	if _, isErr := c.call("context_set", map[string]any{"key": "k", "value": "ghp_" + strings.Repeat("a", 36)}); !isErr {
		t.Fatal("credential stored in context")
	}
	if _, isErr := c.call("plan_run", map[string]any{"name": "x"}); !isErr {
		t.Fatal("missing action accepted")
	}
	// It now holds a secret: agents use it, people remove it.
	if res, isErr := c.call("plugin_remove", map[string]any{"name": "mcpdtest"}); !isErr || !strings.Contains(res, "holds secrets") {
		t.Fatalf("secret-bearing plugin removed by an agent: %s", res)
	}
}

// On an empty store every read-only tool that answers returns lists as
// [] rather than null, at the top and as values of its result.
func TestEmptyListsNotNull(t *testing.T) {
	c, _ := start(t)
	res, err := c.cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	called := 0
	for _, tl := range res.Tools {
		if tl.Annotations == nil || !tl.Annotations.ReadOnlyHint {
			continue
		}
		text, isErr := c.call(tl.Name, map[string]any{})
		if isErr { // needs arguments
			continue
		}
		called++
		var v any
		if err := json.Unmarshal([]byte(text), &v); err != nil {
			t.Errorf("%s: invalid JSON %q", tl.Name, text)
			continue
		}
		if v == nil {
			t.Errorf("%s: null result", tl.Name)
		}
		if m, ok := v.(map[string]any); ok {
			for k, e := range m {
				if e == nil && strings.HasSuffix(k, "s") {
					t.Errorf("%s: %s is null", tl.Name, k)
				}
			}
		}
	}
	if called < 5 {
		t.Fatalf("only %d read-only tools answered without arguments", called)
	}
	if out := c.ok("connection_list", map[string]any{}); fmt.Sprint(out["hosts"]) != "[]" || out["hosts"] == nil {
		t.Errorf("connection_list hosts: %v", out["hosts"])
	}
}

// emptyLists leaves non-list values alone and keeps a named map type.
func TestEmptyListsHelper(t *testing.T) {
	type named map[string]any
	var nilStrings []string
	if b, _ := json.Marshal(emptyLists(nilStrings)); string(b) != "[]" {
		t.Errorf("nil slice: %s", b)
	}
	if b, _ := json.Marshal(emptyLists(map[string]any{"a": nilStrings, "n": nil, "s": "x"})); string(b) != `{"a":[],"n":null,"s":"x"}` {
		t.Errorf("map: %s", b)
	}
	if b, _ := json.Marshal(emptyLists(named{"a": 1})); string(b) != `{"a":1}` {
		t.Errorf("named: %s", b)
	}
}
