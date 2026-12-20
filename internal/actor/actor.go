// Package actor says who asks mcpd to do something: a person at the CLI
// or an agent over MCP. Policy (which secrets a run may read, what
// read-only mode allows) depends on it. It sits below app and engine so
// both can use it.
package actor

import (
	"context"
	"fmt"
	"os"
)

// Kind is a person or an agent.
type Kind string

const (
	// Person is someone at the CLI.
	Person Kind = "person"
	// Agent is an AI agent connected over MCP.
	Agent Kind = "agent"
)

// Actor is who asks. Name is a person's uid or an agent's name
// ("default" until agents have their own tokens). The zero Actor is
// nobody in particular and gets an agent's rights, never a person's.
type Actor struct {
	Kind Kind   `json:"kind"`
	Name string `json:"name"`
}

// String is kind:name, as audit records show it.
func (a Actor) String() string { return string(a.Kind) + ":" + a.Name }

// IsAgent reports whether an agent asks.
func (a Actor) IsAgent() bool { return a.Kind == Agent }

// IsPerson reports whether a person asks: only then do person-only
// rights apply.
func (a Actor) IsPerson() bool { return a.Kind == Person }

// LocalPerson is the person running this process. Only the in-process
// CLI may use it; a daemon takes the actor from the connection.
func LocalPerson() Actor { return Actor{Kind: Person, Name: fmt.Sprint(os.Getuid())} }

// DefaultAgent is the agent behind an MCP connection, until agents have
// their own tokens.
var DefaultAgent = Actor{Kind: Agent, Name: "default"}

type key struct{}

// With returns ctx carrying who.
func With(ctx context.Context, who Actor) context.Context { return context.WithValue(ctx, key{}, who) }

// From returns the actor ctx carries; the zero Actor (agent rights) if
// none.
func From(ctx context.Context) Actor {
	who, _ := ctx.Value(key{}).(Actor)
	return who
}
