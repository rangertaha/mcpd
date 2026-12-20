package app

import (
	"context"
	"errors"

	"github.com/rangertaha/mcpd/internal/actor"
)

// Actor is who asks for an operation: every app operation takes one and
// applies its policy (read-only mode, secret scope) itself.
type Actor = actor.Actor

// ActorKind is a person or an agent.
type ActorKind = actor.Kind

const (
	// Person is someone at the CLI.
	Person = actor.Person
	// Agent is an AI agent connected over MCP.
	Agent = actor.Agent
)

// DefaultPerson is the person using the implicit default profile (the
// in-process CLI).
var DefaultPerson = actor.DefaultPerson

// DefaultAgent is the agent behind an MCP connection, until agents have
// their own tokens.
var DefaultAgent = actor.DefaultAgent

// ErrReadOnly refuses an agent's change while mcpd is in read-only mode.
var ErrReadOnly = errors.New("mcpd is in read-only mode (setting read_only): agents may not change things")

// mayChange refuses changes by agents in read-only mode.
func (a *App) mayChange(who Actor) error {
	if !who.IsPerson() && a.Config.ReadOnly {
		return ErrReadOnly
	}
	return nil
}

// secretFor resolves a secret for plugin with the rights of whoever ctx
// says asks (agent rights if nobody): plan configs, provider settings and
// connection credentials all resolve through it.
func (a *App) secretFor(ctx context.Context, plugin, ref string) (string, error) {
	return a.Vault.LookupFor(ctx, actor.From(ctx), plugin, ref)
}
