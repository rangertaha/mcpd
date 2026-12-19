// Command mcpd is a Model Context Protocol orchestration layer for AI agents
// and their human operators.
//
// It is a Terraform-compatible control plane for AI agents: run any
// Terraform provider and MCP server through one MCP server and one
// consistent CLI, with state, locks, drift detection, lifecycle protection
// and encrypted secrets, plus shells and port forwarding to connections and
// compute resources.
package main

import (
	"os"

	"github.com/rangertaha/mcpd/internal/cli"
)

func main() { os.Exit(cli.Execute()) }
