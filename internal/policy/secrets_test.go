package policy

import (
	"errors"
	"testing"

	"github.com/rangertaha/mcpd/internal/actor"
)

var (
	person = actor.DefaultPerson
	agent  = actor.DefaultAgent
	nobody = actor.Actor{}
)

// The secret-use rule, case by case. Abuse cases are numbered as in the
// review list; each must be refused.
func TestMaySecret(t *testing.T) {
	cases := []struct {
		name  string
		use   Use
		owner actor.Actor
		ok    bool
	}{
		// Allowed.
		{"person runs own plan: anything", Use{Requester: person, Author: person, Sink: SinkNode}, person, true},
		{"person, own plan, output", Use{Requester: person, Author: person, Sink: SinkOutput}, person, true},
		{"person, provider_test override", Use{Requester: person, Author: person, Sink: SinkStoredConfig, SetBy: person, Overridden: true}, person, true},
		{"agent's own secret anywhere", Use{Requester: agent, Author: agent, Sink: SinkNode}, agent, true},
		{"agent's own secret in output", Use{Requester: agent, Author: agent, Sink: SinkOutput}, agent, true},
		{"agent run, person-set stored config", Use{Requester: agent, Author: agent, Sink: SinkStoredConfig, SetBy: person}, person, true},
		{"agent run, person-set plugin env", Use{Requester: agent, Author: agent, Sink: SinkPluginEnv, SetBy: person}, person, true},
		{"agent shell on a person's host", Use{Requester: agent, Author: agent, Sink: SinkHost, SetBy: person}, person, true},

		// Refused.
		{"1 person secret into an agent's ssh_exec command", Use{Requester: agent, Author: agent, Sink: SinkNode, Plugin: "ssh"}, person, false},
		{"1b same scope does not help", Use{Requester: agent, Author: agent, Sink: SinkNode, Plugin: "ssh"}, person, false},
		{"2 into a plan's provider endpoint", Use{Requester: agent, Author: agent, Sink: SinkPlanProvider, Plugin: "aws"}, person, false},
		{"3 into an output", Use{Requester: agent, Author: agent, Sink: SinkOutput}, person, false},
		{"4 person runs a plan with an agent-authored module", Use{Requester: person, Author: agent, Sink: SinkNode}, person, false},
		{"6 provider_test override on stored config", Use{Requester: agent, Author: agent, Sink: SinkStoredConfig, SetBy: person, Overridden: true}, person, false},
		{"8 sensitive store attribute is still an attribute", Use{Requester: agent, Author: agent, Sink: SinkNode, Plugin: "aws"}, person, false},
		{"9 agent outer plan, person module's provider", Use{Requester: person, Author: agent, Sink: SinkPlanProvider}, person, false},
		{"10 host target last changed by an agent", Use{Requester: agent, Author: agent, Sink: SinkHost, SetBy: agent}, person, false},
		{"10b person asks, agent-steered host", Use{Requester: person, Author: person, Sink: SinkHost, SetBy: agent}, person, false},
		{"agent-set stored config", Use{Requester: agent, Author: agent, Sink: SinkStoredConfig, SetBy: agent}, person, false},
		{"agent-set config even when a person runs", Use{Requester: person, Author: person, Sink: SinkStoredConfig, SetBy: agent}, person, false},
		{"agent-set plugin env", Use{Requester: agent, Author: agent, Sink: SinkPluginEnv, SetBy: agent}, person, false},
		{"unlabelled stored config", Use{Requester: agent, Author: agent, Sink: SinkStoredConfig, SetBy: nobody}, person, false},
		{"nobody asks", Use{Requester: nobody, Author: person, Sink: SinkNode}, person, false},
		{"unknown sink", Use{Requester: agent, Author: agent, Sink: "somewhere"}, person, false},
	}
	for _, c := range cases {
		err := MaySecret(c.use, c.owner)
		if c.ok && err != nil {
			t.Errorf("%s: refused: %v", c.name, err)
		}
		if !c.ok && !errors.Is(err, ErrSecretNotAllowed) {
			t.Errorf("%s: allowed (%v)", c.name, err)
		}
	}
}
