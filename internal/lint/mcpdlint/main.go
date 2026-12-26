// Command mcpdlint runs mcpd's own static checks (internal/lint).
package main

import (
	"golang.org/x/tools/go/analysis/multichecker"

	"github.com/rangertaha/mcpd/internal/lint"
)

func main() { multichecker.Main(lint.Analyzers...) }
