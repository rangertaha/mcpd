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
		{"person's own plan, sensitive attribute (L4: random_password into db password)", Use{Requester: person, Author: person, Sink: SinkNode, Sensitive: true}, person, true},
		{"person's own plan, plan provider config", Use{Requester: person, Author: person, Sink: SinkPlanProvider}, person, true},
		{"person, provider_test override", Use{Requester: person, Author: person, Sink: SinkStoredConfig, SetBy: person, Overridden: true}, person, true},
		{"agent's own secret in its plan's provider config", Use{Requester: agent, Author: agent, Sink: SinkPlanProvider}, agent, true},
		{"agent's own secret in agent-set plugin env, agent run", Use{Requester: agent, Author: agent, Sink: SinkPluginEnv, SetBy: agent}, agent, true},
		{"agent run, person-set stored config", Use{Requester: agent, Author: agent, Sink: SinkStoredConfig, SetBy: person}, person, true},
		{"agent run, person-set plugin env", Use{Requester: agent, Author: agent, Sink: SinkPluginEnv, SetBy: person}, person, true},
		{"agent shell on a person's host", Use{Requester: agent, Author: agent, Sink: SinkHost, SetBy: person}, person, true},
		{"person run, agent module, person-set stored config", Use{Requester: person, Author: agent, Sink: SinkStoredConfig, SetBy: person}, person, true},

		// Refused: where a secret may never go (L1), whoever owns it.
		{"person's own plan, output", Use{Requester: person, Author: person, Sink: SinkOutput}, person, false},
		{"person's own plan, plain attribute", Use{Requester: person, Author: person, Sink: SinkNode}, person, false},
		{"agent's own secret in an output", Use{Requester: agent, Author: agent, Sink: SinkOutput}, agent, false},
		{"agent's own secret in a plain attribute", Use{Requester: agent, Author: agent, Sink: SinkNode}, agent, false},
		{"unknown sink", Use{Requester: person, Author: person, Sink: "context"}, person, false},

		// Refused: the review's abuse cases.
		{"1 person secret into an agent's ssh_exec command", Use{Requester: agent, Author: agent, Sink: SinkNode, Plugin: "ssh"}, person, false},
		{"2 into a plan's provider endpoint", Use{Requester: agent, Author: agent, Sink: SinkPlanProvider, Plugin: "aws"}, person, false},
		{"3 into an output", Use{Requester: agent, Author: agent, Sink: SinkOutput}, person, false},
		{"4 person runs a plan with an agent-authored module", Use{Requester: person, Author: agent, Sink: SinkNode, Sensitive: true}, person, false},
		{"6 provider_test override on stored config", Use{Requester: agent, Author: agent, Sink: SinkStoredConfig, SetBy: person, Overridden: true}, person, false},
		{"8 sensitive store attribute in an agent plan", Use{Requester: agent, Author: agent, Sink: SinkNode, Sensitive: true, Plugin: "aws"}, person, false},
		{"9 agent outer plan, person module's provider", Use{Requester: person, Author: agent, Sink: SinkPlanProvider}, person, false},
		{"10 host target last changed by an agent", Use{Requester: agent, Author: agent, Sink: SinkHost, SetBy: agent}, person, false},
		{"10b person asks, agent-steered host", Use{Requester: person, Author: person, Sink: SinkHost, SetBy: agent}, person, false},

		// L4 is owner-gated: an agent's own secret may go into a sensitive
		// attribute in an agent run; a person's may not, and no secret goes
		// into a plain attribute.
		{"agent-owned into a sensitive attr, agent run", Use{Requester: agent, Author: agent, Sink: SinkNode, Sensitive: true}, agent, true},
		{"person-owned into a sensitive attr, agent run", Use{Requester: agent, Author: agent, Sink: SinkNode, Sensitive: true}, person, false},
		{"agent-owned into a plain attr, agent run", Use{Requester: agent, Author: agent, Sink: SinkNode}, agent, false},
		{"agent-owned into a sensitive attr, person run", Use{Requester: person, Author: person, Sink: SinkNode, Sensitive: true}, agent, false},
		// Refused: L6b, an agent's secret in a person's run.
		{"agent secret named by person-set config, person run", Use{Requester: person, Author: person, Sink: SinkStoredConfig, SetBy: person}, agent, false},
		{"agent secret in a person's own plan provider config", Use{Requester: person, Author: person, Sink: SinkPlanProvider}, agent, false},
		{"agent secret via agent-written provider block, person run", Use{Requester: person, Author: agent, Sink: SinkPlanProvider}, agent, false},
		{"agent secret in agent-set plugin env, person run", Use{Requester: person, Author: person, Sink: SinkPluginEnv, SetBy: agent}, agent, false},
		{"agent secret on an agent-steered host, person asks", Use{Requester: person, Author: person, Sink: SinkHost, SetBy: agent}, agent, false},
		{"agent secret via agent override of person config, person run", Use{Requester: person, Author: agent, Sink: SinkStoredConfig, SetBy: person, Overridden: true}, agent, false},

		// Refused: other labels.
		{"agent-set stored config", Use{Requester: agent, Author: agent, Sink: SinkStoredConfig, SetBy: agent}, person, false},
		{"agent-set config even when a person runs", Use{Requester: person, Author: person, Sink: SinkStoredConfig, SetBy: agent}, person, false},
		{"agent-set plugin env", Use{Requester: agent, Author: agent, Sink: SinkPluginEnv, SetBy: agent}, person, false},
		{"unlabelled stored config", Use{Requester: agent, Author: agent, Sink: SinkStoredConfig, SetBy: nobody}, person, false},
		{"nobody asks", Use{Requester: nobody, Author: person, Sink: SinkPlanProvider}, person, false},
		{"a non-person kind (future person token) asks", Use{Requester: actor.Actor{Kind: "person-token", Name: "t"}, Author: person, Sink: SinkPlanProvider}, person, false},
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
