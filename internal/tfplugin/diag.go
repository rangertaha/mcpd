package tfplugin

import (
	"errors"
	"fmt"
	"strings"
)

// Diagnostic is a provider warning or error.
type Diagnostic struct {
	Error   bool     `json:"error"`
	Summary string   `json:"summary"`
	Detail  string   `json:"detail,omitempty"`
	Path    []string `json:"path,omitempty"`
}

func (d Diagnostic) String() string {
	var b strings.Builder
	if d.Error {
		b.WriteString("Error: ")
	} else {
		b.WriteString("Warning: ")
	}
	b.WriteString(d.Summary)
	if len(d.Path) > 0 {
		fmt.Fprintf(&b, " (at %s)", strings.Join(d.Path, "."))
	}
	if d.Detail != "" {
		b.WriteString(": ")
		b.WriteString(d.Detail)
	}
	return b.String()
}

// Diagnostics is a list of provider diagnostics.
type Diagnostics []Diagnostic

// Err returns an error holding every error diagnostic, or nil.
func (ds Diagnostics) Err() error {
	var errs []error
	for _, d := range ds {
		if d.Error {
			errs = append(errs, errors.New(d.String()))
		}
	}
	return errors.Join(errs...)
}

// String renders every diagnostic, one per line.
func (ds Diagnostics) String() string {
	lines := make([]string, len(ds))
	for i, d := range ds {
		lines[i] = d.String()
	}
	return strings.Join(lines, "\n")
}
