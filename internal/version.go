// Package internal holds build information shared by mcpd's packages.
package internal

// Set at build time with -ldflags "-X github.com/rangertaha/mcpd/internal.VERSION=...".
var (
	VERSION  = "0.1.0-dev"
	COMMIT   = "none"
	COMPILED = "unknown"
)
