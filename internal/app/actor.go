package app

import (
	"context"
	"errors"
	"github.com/rangertaha/mcpd/internal/policy"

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

// secretFor resolves a secret for a use: the engine's references go
// through it, the vault checks the use (policy.MaySecret).
func (a *App) secretFor(ctx context.Context, use policy.Use, ref string) (string, error) {
	return a.Vault.Resolve(ctx, use, ref)
}

// hostSecret resolves a credential mcpd uses to reach a host of plugin,
// whose target author (a label) last set, for whoever ctx says asks.
// A target with no recorded author is one a provider is setting in the
// current apply: the run's author sets it. With neither, it reads as an
// agent's (ParseLabel), so it fails closed.
func (a *App) hostSecret(ctx context.Context, plugin, author, ref string) (string, error) {
	who := actor.From(ctx)
	setBy := actor.ParseLabel(author)
	if author == "" {
		if ra, ok := actor.RunAuthor(ctx); ok {
			setBy = ra
		}
	}
	return a.Vault.Resolve(ctx, policy.Use{Requester: who, Author: who, Sink: policy.SinkHost, Plugin: plugin, SetBy: setBy}, ref)
}
