package runtime

import (
	"context"
	"errors"
	"testing"

	"github.com/rangertaha/mcpd/internal/actor"
	"github.com/rangertaha/mcpd/internal/policy"
	"github.com/rangertaha/mcpd/internal/store"
)

// The vault applies policy.MaySecret with each secret's recorded owner:
// the use decides, not the secret's scope. Values leave only through
// Resolve, or Reveal to a person.
func TestResolveByOwner(t *testing.T) {
	v, _ := vault(t)
	asPerson := actor.With(context.Background(), actor.DefaultPerson)
	asAgent := actor.With(context.Background(), actor.DefaultAgent)
	if err := v.Set(asPerson, "ssh", "root_pw", "person-ssh-pw", ""); err != nil {
		t.Fatal(err)
	}
	if err := v.Set(asAgent, "", "token", "agent-token", ""); err != nil {
		t.Fatal(err)
	}
	person, agent := actor.DefaultPerson, actor.DefaultAgent
	for _, c := range []struct {
		name string
		use  policy.Use
		ref  string
		ok   bool
	}{
		{"same scope, agent's command: refused", policy.Use{Requester: agent, Author: agent, Sink: policy.SinkNode, Plugin: "ssh"}, "root_pw", false},
		{"person-set ssh config, agent run", policy.Use{Requester: agent, Author: agent, Sink: policy.SinkStoredConfig, SetBy: person, Plugin: "ssh"}, "root_pw", true},
		{"agent-set ssh config", policy.Use{Requester: agent, Author: agent, Sink: policy.SinkStoredConfig, SetBy: agent, Plugin: "ssh"}, "root_pw", false},
		{"agent token, agent provider block", policy.Use{Requester: agent, Author: agent, Sink: policy.SinkPlanProvider, Plugin: "gh"}, "token", true},
		{"agent token, output", policy.Use{Requester: agent, Author: agent, Sink: policy.SinkOutput}, "token", false},
	} {
		val, err := v.Resolve(asAgent, c.use, c.ref)
		if c.ok && err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
		if !c.ok && (!errors.Is(err, policy.ErrSecretNotAllowed) || val != "") {
			t.Errorf("%s: %q %v, want refused", c.name, val, err)
		}
	}
	// Plugin env is a stored setting: who set it decides.
	if _, err := v.Env(asAgent, store.Plugin{Name: "ssh", ConfigBy: "agent:default", Env: map[string]string{"PW": "secret:root_pw"}}); !errors.Is(err, policy.ErrSecretNotAllowed) {
		t.Errorf("agent-set env got a person's secret: %v", err)
	}
	if env, err := v.Env(asAgent, store.Plugin{Name: "ssh", ConfigBy: "person:default", Env: map[string]string{"PW": "secret:root_pw"}}); err != nil || len(env) != 1 {
		t.Errorf("person-set env: %v %v", env, err)
	}
	if _, err := v.Env(asAgent, store.Plugin{Name: "ssh", Env: map[string]string{"PW": "secret:root_pw"}}); !errors.Is(err, policy.ErrSecretNotAllowed) {
		t.Errorf("unlabelled env got a person's secret: %v", err)
	}
	// L6b: a person's run looks names up among people's secrets only. An
	// agent's secret named like one a person deleted is not found, not
	// used; a scoped agent secret does not shadow a person's global one.
	personUse := policy.Use{Requester: person, Author: person, Sink: policy.SinkStoredConfig, SetBy: person, Plugin: "db"}
	if err := v.Set(asPerson, "", "prod-db", "person-db-pw", ""); err != nil {
		t.Fatal(err)
	}
	if err := v.Delete(asPerson, "", "prod-db"); err != nil {
		t.Fatal(err)
	}
	if err := v.Set(asAgent, "", "prod-db", "agent-planted", ""); err != nil {
		t.Fatal(err)
	}
	if val, err := v.Resolve(asPerson, personUse, "prod-db"); !errors.Is(err, store.ErrNotFound) || val != "" {
		t.Errorf("person run used an agent's pre-created name: %q %v", val, err)
	}
	if err := v.Set(asPerson, "", "api", "person-api", ""); err != nil {
		t.Fatal(err)
	}
	if err := v.Set(asAgent, "db", "api", "agent-shadow", ""); err != nil {
		t.Fatal(err)
	}
	if val, err := v.Resolve(asPerson, personUse, "api"); err != nil || val != "person-api" {
		t.Errorf("agent's scoped secret shadowed a person's: %q %v", val, err)
	}
	if val, err := v.Resolve(asPerson, personUse, "token"); err == nil {
		t.Errorf("person config named an agent's secret: %q", val)
	}
	// Agent runs see agent secrets as before.
	if val, err := v.Resolve(asAgent, policy.Use{Requester: agent, Author: agent, Sink: policy.SinkPlanProvider, Plugin: "db"}, "api"); err != nil || val != "agent-shadow" {
		t.Errorf("agent run: %q %v", val, err)
	}
	// Reveal is a person's only.
	if _, err := v.Reveal(asAgent, "ssh", "root_pw"); !errors.Is(err, policy.ErrSecretNotAllowed) {
		t.Errorf("agent revealed a value: %v", err)
	}
	if got, err := v.Reveal(asPerson, "ssh", "root_pw"); err != nil || got != "person-ssh-pw" {
		t.Errorf("person reveal: %q %v", got, err)
	}
}
