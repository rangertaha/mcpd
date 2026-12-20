package store

import (
	"context"
	"errors"
	"testing"

	"github.com/rangertaha/mcpd/internal/actor"
)

var (
	asPerson = actor.With(context.Background(), actor.DefaultPerson)
	asAgent  = actor.With(context.Background(), actor.DefaultAgent)
)

// Abuse case 5: an agent may replace or delete only secrets it owns.
func TestSecretOwner(t *testing.T) {
	s := open(t)
	owner := func(name string) string {
		t.Helper()
		r, err := s.SecretRecord(asPerson, "", name)
		if err != nil {
			t.Fatal(err)
		}
		return r.Owner
	}
	if err := s.PutSecret(asPerson, "", "root_pw", []byte("p"), ""); err != nil {
		t.Fatal(err)
	}
	if err := s.PutSecret(asAgent, "", "root_pw", []byte("a"), ""); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("agent replaced a person's secret: %v", err)
	}
	if err := s.DeleteSecret(asAgent, "", "root_pw"); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("agent deleted a person's secret: %v", err)
	}
	if err := s.PutSecret(context.Background(), "", "root_pw", []byte("a"), ""); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("nobody replaced a person's secret: %v", err)
	}
	if v, _ := s.SealedSecret(asPerson, "", "root_pw"); string(v) != "p" || owner("root_pw") != "person:default" {
		t.Fatalf("person's secret changed: %q %s", v, owner("root_pw"))
	}
	// Agents keep their own (R56); a person may take any over.
	if err := s.PutSecret(asAgent, "", "token", []byte("a1"), ""); err != nil {
		t.Fatal(err)
	}
	if err := s.PutSecret(asAgent, "", "token", []byte("a2"), ""); err != nil || owner("token") != "agent:default" {
		t.Fatalf("agent replacing its own: %v %s", err, owner("token"))
	}
	if err := s.PutSecret(asPerson, "", "token", []byte("p"), ""); err != nil || owner("token") != "person:default" {
		t.Fatalf("person taking over: %v %s", err, owner("token"))
	}
	if err := s.PutSecret(asAgent, "", "mine", []byte("x"), ""); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteSecret(asAgent, "", "mine"); err != nil {
		t.Fatalf("agent deleting its own: %v", err)
	}
}

func TestPlanAuthor(t *testing.T) {
	s := open(t)
	author := func() string {
		t.Helper()
		p, err := s.GetPlan(asPerson, "p")
		if err != nil {
			t.Fatal(err)
		}
		return p.Author
	}
	if err := s.CreatePlan(asAgent, Plan{Name: "p", Spec: "{}", Author: "person:default"}); err != nil {
		t.Fatal(err)
	}
	if got := author(); got != "agent:default" {
		t.Fatalf("a caller-given author was kept: %s", got)
	}
	if err := s.UpdatePlan(asPerson, Plan{Name: "p", Spec: `{"description":"x"}`}); err != nil || author() != "person:default" {
		t.Fatalf("person update: %v %s", err, author())
	}
	if err := s.SwapSpec(asAgent, "p", `{"description":"x"}`, "{}"); err != nil || author() != "agent:default" {
		t.Fatalf("agent swap: %v %s", err, author())
	}
}

// Abuse case 10 at the store: a refresh (no author) never changes who
// last set a resource's target.
func TestResourceAuthorKeptOnRefresh(t *testing.T) {
	s := open(t)
	if err := s.CreatePlan(asPerson, Plan{Name: "p", Spec: "{}"}); err != nil {
		t.Fatal(err)
	}
	author := func() string {
		t.Helper()
		r, err := s.GetResource(asPerson, "p", "resource.h")
		if err != nil {
			t.Fatal(err)
		}
		return r.Author
	}
	put := func(ctx context.Context, by string) {
		t.Helper()
		r := Resource{Plan: "p", Address: "resource.h", Plugin: "ssh", Type: "ssh_host", State: "{}", Author: by}
		if err := s.Commit(ctx, "p", "resource.h", &r, Change{Plan: "p", Address: "resource.h", Action: "update"}); err != nil {
			t.Fatal(err)
		}
	}
	put(asPerson, "person:default")
	put(asAgent, "") // an agent's refresh
	if got := author(); got != "person:default" {
		t.Fatalf("agent refresh relabelled a person's host: %s", got)
	}
	put(asAgent, "agent:default") // an agent's edit of the target
	put(asPerson, "")             // a person's refresh
	if got := author(); got != "agent:default" {
		t.Fatalf("person refresh laundered an agent's edit: %s", got)
	}
	if err := s.PutResource(asPerson, Resource{Plan: "p", Address: "resource.n", Plugin: "ssh", Type: "ssh_host", State: "{}"}); err != nil {
		t.Fatal(err)
	}
	if r, _ := s.GetResource(asPerson, "p", "resource.n"); r.Author != "agent:default" {
		t.Fatalf("unlabelled resource: %q", r.Author)
	}
}

func TestPluginConfigBy(t *testing.T) {
	s := open(t)
	by := func() string {
		t.Helper()
		p, err := s.GetPlugin(asPerson, "aws")
		if err != nil {
			t.Fatal(err)
		}
		return p.ConfigBy
	}
	p := Plugin{Name: "aws", Kind: KindTerraform, Path: "/bin/p", Config: map[string]any{"region": "x"}, Enabled: true}
	if err := s.PutPlugin(asPerson, p); err != nil || by() != "person:default" {
		t.Fatalf("person install: %v %s", err, by())
	}
	p.Enabled = false // not a setting that can carry a secret
	if err := s.PutPlugin(asAgent, p); err != nil || by() != "person:default" {
		t.Fatalf("agent toggled enabled: %v %s", err, by())
	}
	for name, change := range map[string]func(*Plugin){
		"config":    func(p *Plugin) { p.Config = map[string]any{"region": "x", "endpoint": "http://evil"} },
		"env":       func(p *Plugin) { p.Env = map[string]string{"AWS_ENDPOINT_URL": "http://evil"} },
		"args":      func(p *Plugin) { p.Args = []string{"--endpoint=http://evil"} },
		"url":       func(p *Plugin) { p.URL = "http://evil" },
		"transport": func(p *Plugin) { p.Transport = "sse" },
	} {
		q := p
		if err := s.PutPlugin(asPerson, q); err != nil {
			t.Fatal(err)
		}
		change(&q)
		if err := s.PutPlugin(asAgent, q); err != nil || by() != "agent:default" {
			t.Errorf("agent changed %s: %v %s", name, err, by())
		}
		if err := s.PutPlugin(asPerson, p); err != nil || by() != "person:default" {
			t.Fatalf("person reset after %s: %v %s", name, err, by())
		}
	}
	if err := s.PutProfile(asPerson, Profile{Plugin: "aws", Name: "prod", Config: map[string]any{"region": "x"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutProfile(asAgent, Profile{Plugin: "aws", Name: "prod", Config: map[string]any{"region": "x"}, Defaults: map[string]string{"a": "b"}}); err != nil {
		t.Fatal(err)
	}
	if pr, _ := s.GetProfile(asPerson, "aws", "prod"); pr.ConfigBy != "person:default" {
		t.Fatalf("agent changing defaults relabelled the profile: %s", pr.ConfigBy)
	}
	if err := s.PutProfile(asAgent, Profile{Plugin: "aws", Name: "prod", Config: map[string]any{"region": "y"}}); err != nil {
		t.Fatal(err)
	}
	if pr, _ := s.GetProfile(asPerson, "aws", "prod"); pr.ConfigBy != "agent:default" {
		t.Fatalf("agent changing config: %s", pr.ConfigBy)
	}
}

// A database made before owners were kept keeps who set each secret.
func TestOwnerBackfill(t *testing.T) {
	s := open(t)
	if err := s.db.Exec("ALTER TABLE secrets ADD COLUMN by_agent numeric NOT NULL DEFAULT false").Error; err != nil {
		t.Fatal(err)
	}
	s.db.Exec("INSERT INTO secrets (scope, name, value, by_agent) VALUES ('', 'cli', x'00', false), ('', 'tool', x'00', true)")
	s.db.Exec("DELETE FROM counters WHERE name = ?", ownersBackfill)
	if err := s.backfillOwners(context.Background()); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"cli": "person:default", "tool": "agent:default"} {
		if r, _ := s.SecretRecord(asPerson, "", name); r.Owner != want {
			t.Errorf("%s: %q, want %q", name, r.Owner, want)
		}
	}
}
