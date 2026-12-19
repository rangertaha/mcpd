//go:build windows

package cli

import "errors"

var errServing = errors.New("another mcpd serve is running")

// lockServe is a no-op on Windows; serve still refuses a socket that
// answers.
func lockServe(string) (func(), error) { return func() {}, nil }
