package actor

import (
	"context"
	"testing"
)

func TestLabels(t *testing.T) {
	for _, c := range []struct {
		a    Actor
		want string
	}{
		{DefaultPerson, "person:default"},
		{DefaultAgent, "agent:default"},
		{Actor{}, "agent:default"},                        // nobody is an agent
		{Actor{Kind: "root", Name: "x"}, "agent:default"}, // unknown kinds too
		{Actor{Kind: Person}, "person:default"},           // the default profile
		{Actor{Kind: Agent, Name: "ci"}, "agent:ci"},
	} {
		if got := c.a.Label(); got != c.want {
			t.Errorf("%+v: %q, want %q", c.a, got, c.want)
		}
	}
	for label, want := range map[string]Actor{
		"person:default": DefaultPerson,
		"agent:ci":       {Kind: Agent, Name: "ci"},
		"":               DefaultAgent, // unlabelled is never a person
		"person:":        DefaultAgent,
		"person":         DefaultAgent,
		"1000":           DefaultAgent,
		"admin:root":     DefaultAgent,
	} {
		if got := ParseLabel(label); got != want {
			t.Errorf("ParseLabel(%q) = %+v, want %+v", label, got, want)
		}
	}
}

func TestRestrict(t *testing.T) {
	ci := Actor{Kind: Agent, Name: "ci"}
	if got := Restrict(DefaultPerson, ci, DefaultAgent); got != ci {
		t.Errorf("any agent wins: %+v", got)
	}
	if got := Restrict(DefaultPerson, DefaultPerson); got != DefaultPerson {
		t.Errorf("all people: %+v", got)
	}
	if got := Restrict(DefaultPerson, Actor{}); got != DefaultAgent {
		t.Errorf("nobody counts as an agent: %+v", got)
	}
	if got := Restrict(); got != DefaultAgent {
		t.Errorf("none: %+v", got)
	}
	if From(context.Background()).IsPerson() {
		t.Error("no actor on ctx must not be a person")
	}
}
