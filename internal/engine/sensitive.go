package engine

import (
	"encoding/json"
	"fmt"

	"github.com/zclconf/go-cty/cty"
)

// moduleExpr wraps an expression that crosses a module boundary in an
// expanded plan. A sensitive one (a module input or output declared
// sensitive) is marked sensitive when evaluated, so it is masked wherever
// it ends up. Inputs fed by references are checked against the input's
// type and validation when evaluated, since a reference has no value at
// expansion time. Expanded specs are never stored.
type moduleExpr struct {
	V         any
	Sensitive bool
	Checks    []inputCheck
	// Whole: V is exactly the first check's value, so its converted
	// value (the input's type) is the result.
	Whole bool
}

type inputCheck struct {
	In   *Input
	Name string
	V    any
}

// sensitive wraps v so it evaluates as sensitive.
func sensitive(v any) any {
	if v == nil {
		return nil
	}
	if m, ok := v.(moduleExpr); ok {
		m.Sensitive = true
		return m
	}
	return moduleExpr{V: v, Sensitive: true}
}

// rewrap keeps x's flags around a new inner value.
func (x moduleExpr) rewrap(v any) any {
	if v == nil {
		return nil
	}
	x.V = v
	return x
}

func (x moduleExpr) eval(resolve Resolver) (cty.Value, error) {
	var whole cty.Value
	for i, c := range x.Checks {
		ev, err := Eval(c.V, resolve)
		if err != nil {
			return cty.NilVal, err
		}
		raw, marks := ev.Unmark()
		cv, err := c.In.Convert(raw)
		if err != nil {
			return cty.NilVal, fmt.Errorf("input %s: %w", c.Name, err)
		}
		if i == 0 && x.Whole {
			whole = cv.WithMarks(marks)
		}
	}
	ev := whole
	if !x.Whole {
		var err error
		if ev, err = Eval(x.V, resolve); err != nil {
			return cty.NilVal, err
		}
	}
	if x.Sensitive {
		ev = ev.Mark(sensitiveMark)
	}
	return ev, nil
}

// MarshalJSON shows the expression, or hides it when sensitive.
func (x moduleExpr) MarshalJSON() ([]byte, error) {
	if x.Sensitive {
		return json.Marshal("(sensitive)")
	}
	return json.Marshal(x.V)
}
