package runtime

import (
	"context"
	"errors"
	"testing"

	"github.com/rangertaha/mcpd/internal/actor"
)

// People read every secret; agents and unnamed callers read agent-stored
// secrets and the asking provider's own scope, nothing else.
func TestLookupFor(t *testing.T) {
	ctx := context.Background()
	v, _ := vault(t)
	for _, s := range []struct {
		scope, name string
		byAgent     bool
	}{{"aws", "key", false}, {"", "global", false}, {"ssh", "pw", false}, {"", "mine", true}, {"aws", "agentkey", true}} {
		if err := v.SetBy(ctx, s.scope, s.name, "value-"+s.name, "", s.byAgent); err != nil {
			t.Fatal(err)
		}
	}
	person, agent, nobody := actor.LocalPerson(), actor.DefaultAgent, actor.Actor{}
	for _, c := range []struct {
		who         actor.Actor
		plugin, ref string
		allowed     bool
	}{
		{person, "ssh", "aws/key", true},
		{person, "", "global", true},
		{agent, "aws", "key", true},      // the provider's own scope
		{agent, "aws", "aws/key", true},  // the same, named explicitly
		{agent, "ssh", "aws/key", false}, // another provider's
		{agent, "ssh", "global", false},  // a person's global secret
		{agent, "", "aws/key", false},    // outputs resolve in no scope
		{agent, "ssh", "pw", true},
		{agent, "ssh", "mine", true}, // agent-stored
		{agent, "ssh", "aws/agentkey", true},
		{nobody, "ssh", "aws/key", false}, // no actor: agent rights
		{nobody, "aws", "key", true},
	} {
		val, err := v.LookupFor(ctx, c.who, c.plugin, c.ref)
		if c.allowed && err != nil {
			t.Errorf("%s %s %s: %v", c.who, c.plugin, c.ref, err)
		}
		if !c.allowed && (!errors.Is(err, ErrSecretNotAllowed) || val != "") {
			t.Errorf("%s %s %s: %q %v, want refused", c.who, c.plugin, c.ref, val, err)
		}
	}
}
