package app

import (
	"errors"
	"fmt"
	"os"
)

// ActorKind says who asks for an operation.
type ActorKind string

const (
	// Person is someone at the CLI.
	Person ActorKind = "person"
	// Agent is an AI agent connected over MCP.
	Agent ActorKind = "agent"
)

// Actor is who asks for an operation: every app operation takes one and
// applies its policy (read-only mode, secret scope, confirmation) itself.
// Name is a person's uid or an agent's name ("default" until agents
// have their own tokens).
type Actor struct {
	Kind ActorKind `json:"kind"`
	Name string    `json:"name"`
}

// String is kind:name, as audit records show it.
func (a Actor) String() string { return string(a.Kind) + ":" + a.Name }

// IsAgent reports whether an agent asks.
func (a Actor) IsAgent() bool { return a.Kind == Agent }

// LocalPerson is the person running this process.
func LocalPerson() Actor { return Actor{Kind: Person, Name: fmt.Sprint(os.Getuid())} }

// DefaultAgent is the agent behind an MCP connection, until agents have
// their own tokens.
var DefaultAgent = Actor{Kind: Agent, Name: "default"}

// ErrReadOnly refuses an agent's change while mcpd is in read-only mode.
var ErrReadOnly = errors.New("mcpd is in read-only mode (setting read_only): agents may not change things")

// mayChange refuses changes by agents in read-only mode.
func (a *App) mayChange(actor Actor) error {
	if actor.IsAgent() && a.Config.ReadOnly {
		return ErrReadOnly
	}
	return nil
}
