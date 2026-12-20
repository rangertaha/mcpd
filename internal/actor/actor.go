// Package actor says who asks mcpd to do something, a person at the CLI
// or an agent over MCP, and labels what each of them wrote. Policy (which
// secrets a run may read, what read-only mode allows) depends on both. It
// sits below store, app and engine so all of them can use it.
package actor

import (
	"context"
	"strings"
)

// Kind is a person or an agent.
type Kind string

const (
	// Person is someone at the CLI.
	Person Kind = "person"
	// Agent is an AI agent connected over MCP.
	Agent Kind = "agent"
)

// Actor is who asks. Name is a profile id: "default" for the implicit
// default profile, until profiles and tokens give people and agents their
// own. It is never a system user id. The zero Actor is nobody in
// particular and gets an agent's rights, never a person's.
type Actor struct {
	Kind Kind   `json:"kind"`
	Name string `json:"name"`
}

// String is kind:name, as audit records show it.
func (a Actor) String() string { return string(a.Kind) + ":" + a.Name }

// Label is the label stored for what a writes: kind:name, with the zero
// Actor (and any unknown kind) recorded as the default agent.
func (a Actor) Label() string {
	if a.Kind != Person && a.Kind != Agent {
		return DefaultAgent.String()
	}
	if a.Name == "" {
		a.Name = "default"
	}
	return a.String()
}

// IsAgent reports whether an agent asks.
func (a Actor) IsAgent() bool { return a.Kind == Agent }

// IsPerson reports whether a person asks: only then do person-only
// rights apply.
func (a Actor) IsPerson() bool { return a.Kind == Person }

// DefaultPerson is the person using the implicit default profile: whoever
// runs the in-process CLI. A daemon takes the actor from the connection.
var DefaultPerson = Actor{Kind: Person, Name: "default"}

// DefaultAgent is the agent behind an MCP connection, until agents have
// their own tokens.
var DefaultAgent = Actor{Kind: Agent, Name: "default"}

// ParseLabel reads a stored label. Anything that is not a person's label
// is an agent's: an unlabelled write is never trusted as a person's.
func ParseLabel(label string) Actor {
	kind, name, ok := strings.Cut(label, ":")
	if !ok || name == "" || Kind(kind) != Person {
		if ok && Kind(kind) == Agent && name != "" {
			return Actor{Kind: Agent, Name: name}
		}
		return DefaultAgent
	}
	return Actor{Kind: Person, Name: name}
}

// Restrict returns the most restrictive of actors: the first agent among
// them, otherwise the first person. With none it is the default agent.
func Restrict(actors ...Actor) Actor {
	for _, a := range actors {
		if !a.IsPerson() {
			return ParseLabel(a.Label())
		}
	}
	if len(actors) > 0 {
		return actors[0]
	}
	return DefaultAgent
}

type key struct{}

// With returns ctx carrying who.
func With(ctx context.Context, who Actor) context.Context { return context.WithValue(ctx, key{}, who) }

type authorKey struct{}

// WithRunAuthor returns ctx carrying a run's author (the most
// restrictive of everyone who wrote what the run executes). The engine
// sets it for its provider calls, so a target a provider sets during that
// apply is labelled with who set it.
func WithRunAuthor(ctx context.Context, author Actor) context.Context {
	return context.WithValue(ctx, authorKey{}, author)
}

// RunAuthor returns the run author ctx carries, and whether it carries
// one.
func RunAuthor(ctx context.Context) (Actor, bool) {
	a, ok := ctx.Value(authorKey{}).(Actor)
	return a, ok
}

// From returns the actor ctx carries; the zero Actor (agent rights) if
// none.
func From(ctx context.Context) Actor {
	who, _ := ctx.Value(key{}).(Actor)
	return who
}
