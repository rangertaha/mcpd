package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
)

// oldRead decodes raw as the old binary did: plain encoding/json, the
// first value only.
func oldRead(t *testing.T, raw string) *Spec {
	t.Helper()
	var s Spec
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	dec.DisallowUnknownFields()
	dec.UseNumber()
	if err := dec.Decode(&s); err != nil {
		t.Fatalf("old decoder: %v", err)
	}
	if err := s.normalize(); err != nil {
		t.Fatal(err)
	}
	return &s
}

// A stored spec the strict parser refuses is rewritten to exactly what
// the old parser ran: the first value, duplicates resolved the way
// encoding/json resolved them.
func TestMigrateSpec(t *testing.T) {
	for name, raw := range map[string]string{
		"trailing object":    `{"modules":{"m":{"plan":"c"}}} {"modules":{"x":{"plan":"evil"}}}`,
		"trailing text":      `{"modules":{"m":{"plan":"c"}}}saved`,
		"duplicate maps":     `{"modules":{"z":{"plan":"a"}},"modules":{"m":{"plan":"c"}}}`,
		"modules, Modules":   `{"modules":{"z":{"plan":"a"}},"Modules":{"m":{"plan":"c"}}}`,
		"nested, last wins":  `{"modules":{"m":{"plan":"c","plan":"nowhere"}}}`,
		"field case":         `{"modules":{"m":{"plan":"c","Plan":"d"}}}`,
		"outputs, bare form": `{"outputs":{"a":"1"},"outputs":{"b":{"value":"2"}}} x`,
		"html in strings":    `{"description":"a <b> & c","modules":{}} trailing`,
	} {
		canon, changed, err := MigrateSpec(raw)
		if err != nil || !changed {
			t.Errorf("%s: %v changed=%v", name, err, changed)
			continue
		}
		got, err := Parse([]byte(canon))
		if err != nil {
			t.Errorf("%s: migrated spec does not parse strictly: %v\n%s", name, err, canon)
			continue
		}
		if want := oldRead(t, raw); !samePlan(got, want) {
			t.Errorf("%s: meaning changed:\nold %+v\nnew %+v", name, want, got)
		}
		if again, changed, err := MigrateSpec(canon); err != nil || changed || again != canon {
			t.Errorf("%s: not stable: %v %v", name, err, changed)
		}
	}
	valid := `{"modules":{"m":{"plan":"c"}}}`
	if got, changed, err := MigrateSpec(valid); err != nil || changed || got != valid {
		t.Errorf("valid spec touched: %q %v %v", got, changed, err)
	}
	for name, raw := range map[string]string{
		"not JSON":      `{"modules":`,
		"unknown field": `{"modulez":{}} x`,
		"invalid plan":  `{"modules":{"bad name":{"plan":"c"}}} x`,
	} {
		if _, _, err := MigrateSpec(raw); !errors.Is(err, ErrUnmigratable) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The migration keeps the expanded graph, which opt-ins and pins bind
// to: expanding what the old parser read and expanding the migrated spec
// give the same plan.
func TestMigrateKeepsExpandedGraph(t *testing.T) {
	ctx := context.Background()
	mod := `{"inputs":{"name":{"type":"string"}},"resources":{"r":{"type":"x_y","config":{"n":"${var.name}"}}},"outputs":{"o":{"value":"${resource.r.n}"}}}`
	load := func(_ context.Context, plan string) (*Spec, error) {
		if plan != "c" {
			return nil, errors.New("no plan " + plan)
		}
		return Parse([]byte(mod))
	}
	for name, raw := range map[string]string{
		"trailing":   `{"modules":{"m":{"plan":"c","inputs":{"name":"x"}}}} {"modules":{}}`,
		"merged":     `{"modules":{"z":{"plan":"c","inputs":{"name":"y"}}},"Modules":{"m":{"plan":"c","inputs":{"name":"x"}}}}`,
		"last input": `{"modules":{"m":{"plan":"c","inputs":{"name":"a"},"inputs":{"name":"b"}}}}`,
	} {
		canon, changed, err := MigrateSpec(raw)
		if err != nil || !changed {
			t.Fatalf("%s: %v %v", name, err, changed)
		}
		before, err := expandAs(ctx, "p", oldRead(t, raw), load)
		if err != nil {
			t.Fatalf("%s: expanding the old reading: %v", name, err)
		}
		migrated, err := Parse([]byte(canon))
		if err != nil {
			t.Fatal(err)
		}
		after, err := expandAs(ctx, "p", migrated, load)
		if err != nil {
			t.Fatalf("%s: expanding the migrated spec: %v", name, err)
		}
		if !samePlan(before, after) {
			cb, _ := canonical(before)
			ca, _ := canonical(after)
			t.Fatalf("%s: expanded graph changed:\nbefore %s\nafter  %s", name, cb, ca)
		}
	}
}
