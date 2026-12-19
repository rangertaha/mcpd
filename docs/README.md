# mcpd docs

Diagrams of how mcpd works. Each is an SVG drawn from a Graphviz source
in [diagrams/src](diagrams/src); `make diagrams` draws them again.

## Without and with mcpd

![Without and with mcpd](diagrams/01-landscape.svg)

An agent with many MCP servers and APIs, and the same agent with mcpd.

## Architecture

![mcpd architecture](diagrams/02-architecture.svg)

One process: an MCP server for agents, a CLI for people, and the parts
behind both.

## A tool call

![A tool call through mcpd](diagrams/03-request-flow.svg)

What happens between an agent's tool call and its result.

## How a plan runs

![How a plan runs](diagrams/04-dag-execution.svg)

A run locks the plan and walks its resources as a DAG, committing each
change with its state.

## Progressive discovery

![Progressive discovery](diagrams/05-catalog.svg)

Agents narrow down from providers to one type before they act, instead of
reading every tool up front.

## Connections and port forwarding

![Connections and port forwarding](diagrams/06-connect.svg)

Shells, files and forwards to the hosts and pods a plan manages. AWS SSM is
planned.

## How secrets flow

![How secrets flow](diagrams/07-secrets.svg)

Sealed at rest; unsealed only into provider config, MCP server env and
headers, and connection credentials; never returned to agents.

## Guardrails

![Guardrails](diagrams/08-guardrails.svg)

The checks a change passes before it runs.
