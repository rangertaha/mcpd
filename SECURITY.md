# Security Policy

## Reporting a vulnerability

Please report vulnerabilities privately through GitHub's
[security advisories](https://github.com/rangertaha/mcpd/security/advisories/new),
not in a public issue. Include what you found, how to reproduce it and the
version (`mcpd version`). You should get a reply within a few days.

## Supported versions

mcpd is pre-release: fixes go into the latest release only.

## Scope

mcpd holds credentials and runs infrastructure changes for AI agents, so these
are in scope:

- an agent reading a secret's value, or a secret value reaching logs, errors,
  run history or tool results;
- an agent getting past `read_only`, the plugin and secret policy, a resource's
  `prevent_destroy`, or an apply's preview;
- an agent changing or using a secret a person stored;
- host key or certificate pinning that can be bypassed;
- files the service creates readable by other users;
- the HTTP listener accepting requests without the bearer token.

Problems in a third-party Terraform provider or MCP server belong with that
project.
