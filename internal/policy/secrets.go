// Package policy decides what mcpd lets a request do with what it can
// reach. It holds rules only, as pure functions of labels, so each rule
// is checked in one place and tested on its own; the store records the
// labels and the vault calls the rules.
package policy

import (
	"errors"
	"fmt"

	"github.com/rangertaha/mcpd/internal/actor"
)

// Sink is where a secret's value would go.
type Sink string

const (
	// SinkStoredConfig is a provider configuration stored with the
	// plugin or one of its profiles.
	SinkStoredConfig Sink = "stored provider config"
	// SinkPluginEnv is a stored plugin setting passed to its process:
	// env, args or request headers.
	SinkPluginEnv Sink = "plugin settings"
	// SinkPlanProvider is a provider configuration given by a plan or
	// by provider_test, instead of the stored one.
	SinkPlanProvider Sink = "plan provider config"
	// SinkNode is a resource or data source attribute, including MCP
	// tool arguments and commands.
	SinkNode Sink = "resource attribute"
	// SinkOutput is a plan output or another value returned to the
	// caller.
	SinkOutput Sink = "output"
	// SinkHost is the credentials mcpd uses to reach a host.
	SinkHost Sink = "host credentials"
)

// Use describes one use of a secret.
type Use struct {
	// Requester asks for the operation.
	Requester actor.Actor
	// Author is the most restrictive author of what is being run: every
	// plan version in the expansion and the run's variables.
	Author actor.Actor
	Sink   Sink
	// Plugin is the plugin the value is resolved for, if any.
	Plugin string
	// SetBy is who last set the stored setting (SinkStoredConfig,
	// SinkPluginEnv) or the host's target (SinkHost).
	SetBy actor.Actor
	// Overridden says the run changes the stored setting: a plan
	// provider block or provider_test override on top of it.
	Overridden bool
}

// ErrSecretNotAllowed refuses a secret to a use that may not have it.
var ErrSecretNotAllowed = errors.New("secret not allowed here")

// MaySecret decides whether a secret owned by owner may go to use.
//
// A secret an agent owns may go anywhere. A person's secret may go
// anywhere only when people asked and people wrote everything involved.
// Otherwise it goes only where a person chose its destination: a stored
// setting a person set and the run does not change, or the credentials of
// a host whose target a person set. No sensitive or write-only attribute
// counts as safe: a storage resource's sensitive attribute is readable
// back.
func MaySecret(use Use, owner actor.Actor) error {
	if !owner.IsPerson() {
		return nil
	}
	author := use.Author
	switch use.Sink {
	case SinkStoredConfig, SinkPluginEnv, SinkHost:
		// Who chose where it goes is part of who wrote it.
		author = actor.Restrict(use.Author, use.SetBy)
	}
	if use.Requester.IsPerson() && author.IsPerson() {
		return nil
	}
	switch use.Sink {
	case SinkStoredConfig, SinkPluginEnv:
		if use.SetBy.IsPerson() && !use.Overridden {
			return nil
		}
		if use.Overridden {
			return fmt.Errorf("%w: a person's secret goes only to the stored %s a person set, and this run changes it", ErrSecretNotAllowed, use.Sink)
		}
		return fmt.Errorf("%w: a person's secret goes only to %s a person set; an agent set these", ErrSecretNotAllowed, use.Sink)
	case SinkHost:
		if use.SetBy.IsPerson() {
			return nil
		}
		return fmt.Errorf("%w: a person's secret is used only for hosts whose target a person set; an agent last changed this host", ErrSecretNotAllowed)
	}
	if !use.Requester.IsPerson() {
		return fmt.Errorf("%w: an agent may not put a person's secret into a %s; store it as the provider's config, or use a secret an agent set", ErrSecretNotAllowed, use.Sink)
	}
	return fmt.Errorf("%w: an agent wrote part of what is being run, so a person's secret may not go into a %s", ErrSecretNotAllowed, use.Sink)
}
