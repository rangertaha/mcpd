package engine

import (
	"context"
	"errors"
	"fmt"

	"github.com/zclconf/go-cty/cty"
)

type readOnlyKey struct{}

// ReadOnly marks ctx as coming from a read-only caller (an agent session
// in read-only mode). The engine then only plans, and asks the DataGuard
// before reading a data source, because some data sources run commands
// or call tools.
func ReadOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, readOnlyKey{}, true)
}

// IsReadOnly reports whether ctx is read-only.
func IsReadOnly(ctx context.Context) bool {
	v, _ := ctx.Value(readOnlyKey{}).(bool)
	return v
}

// ErrReadOnly is returned for work a read-only caller may not do.
var ErrReadOnly = errors.New("refused in read-only mode")

// DataGuardFunc decides whether a read-only caller may read a data
// source of type typ (from provider key) with config cfg.
type DataGuardFunc func(ctx context.Context, provider, typ string, cfg cty.Value) error

// commandData are data sources that run commands on every read.
var commandData = map[string]bool{"ssh_exec": true, "rdp_exec": true, "external": true}

// CheckData is the default guard: data sources that run commands are
// refused; others are allowed.
func CheckData(_ context.Context, _, typ string, _ cty.Value) error {
	if commandData[typ] {
		return fmt.Errorf("%w: data source %s runs a command on every read", ErrReadOnly, typ)
	}
	return nil
}
