# mcpd

[![Release](https://img.shields.io/github/v/release/rangertaha/mcpd?sort=semver)](https://github.com/rangertaha/mcpd/releases)
[![Release workflow](https://img.shields.io/github/actions/workflow/status/rangertaha/mcpd/release.yml?label=release)](https://github.com/rangertaha/mcpd/actions/workflows/release.yml)
[![Go](https://img.shields.io/github/go-mod/go-version/rangertaha/mcpd)](go.mod)
[![License: GPL v3+](https://img.shields.io/github/license/rangertaha/mcpd)](LICENSE)

**Terraform provider orchestration for AI agents and their human operators.**

mcpd runs Terraform providers for DevOps-focused AI agents and the engineers
who work with them. Agents reach it over the Model Context Protocol (MCP). It
gives them infrastructure-as-memory: state they can query instead of
rediscovering. It's built to cut the tokens an agent spends managing resources.

> Pre-release. Packages are published with each tagged release, starting with
> v0.0.1.

## How it works

![mcpd architecture](docs/diagrams/02-architecture.svg)

An agent sends mcpd one request, for example "apply this plan", and mcpd does
the work: it builds the dependency graph, runs every Terraform provider
call in order (in parallel where it can), and records the result. Afterwards
the agent reads what exists from mcpd's state instead of calling
the cloud again.

- **Terraform providers, unchanged.** Any provider from the Terraform or
  OpenTofu Registry, plugin protocol 5 or 6. Providers are installed on demand.
- **Hosts and clusters.** Built-in `ssh`, `rdp` (WinRM) and `k8s` providers
  keep connections open and give agents shells, commands and file copies on
  the machines a plan manages.
- **Downloads.** The built-in `file` provider downloads files and folders from
  websites and stores them on disk, or in S3, Google Cloud Storage or Azure
  Blob, where other resources can use them.
- **Data pipelines.** Built-in `unpack`, `csv`, `dataframe` and `sqlite`
  providers uncompress files, extract records, compute statistics and
  summaries, and load tables to query. A changed source runs the steps after
  it again.
- **Plans as building blocks.** Plans have typed inputs and outputs and can be
  composed like modules. Runs are concurrent, cancellable and recorded with
  every change.
- **State and context.** Everything lives in one database (SQLite by default):
  resources, outputs, run history, and versioned context agents keep for
  plugins and plans.
- **Secrets.** Encrypted at rest, given to providers by name, and never shown
  to agents.

See [docs](docs/README.md) for diagrams of each part.

## Install

Download the package for your system from the
[releases](https://github.com/rangertaha/mcpd/releases) page, then:

```sh
# Debian, Ubuntu
sudo apt install ./mcpd_0.0.1_linux_amd64.deb

# Fedora, RHEL, Rocky, Alma
sudo dnf install ./mcpd-0.0.1.x86_64.rpm
```

The packages install `/usr/bin/mcpd`, a systemd service and an `mcpd` service
account. The service is not started for you:

```sh
sudo systemctl enable --now mcpd
```

| What | Where |
|------|-------|
| Settings | `/etc/mcpd/config.hcl` (change with `mcpd config set`) |
| State: database, plugins, secret key | `/var/lib/mcpd` |
| Downloads | `/var/cache/mcpd` |
| Socket | `/run/mcpd/mcpd.sock` |

There is no separate database to set up. Manage the service's state as its
account, so the files stay readable to it:

```sh
sudo -u mcpd mcpd plugin list
```

Archives for Linux and macOS (amd64, arm64) are on the releases page too. To
build from source you need Go (see `go.mod`) and access to this repository:

```sh
git clone https://github.com/rangertaha/mcpd && cd mcpd
make build        # bin/mcpd
make install      # into $GOBIN
```

Run as your own user, mcpd keeps its files in your XDG directories
(`~/.config/mcpd`, `~/.local/state/mcpd`, `~/.cache/mcpd`). Run `mcpd init` once
to create them and pick the main settings.

## Connecting an agent

There are two ways to use mcpd, depending on who owns the state.

**Personal: the agent starts mcpd.** Add a stdio MCP server to the agent's
settings with the command `mcpd` and the argument `mcp`. mcpd runs while the
agent does, with your user's state. No service is needed.

**Shared: the agent connects to the service.** Turn on the HTTP listener and
restart the service:

```sh
sudo -u mcpd mcpd config set listen 127.0.0.1:8765
sudo systemctl restart mcpd
```

Agents then connect to `http://127.0.0.1:8765/mcp` with the header
`Authorization: Bearer TOKEN`, where TOKEN is the contents of
`/var/lib/mcpd/http.token` (`sudo cat /var/lib/mcpd/http.token`). The Unix
socket `/run/mcpd/mcpd.sock` serves the same endpoint without a token. It is
open to members of group `mcpd` (`sudo usermod -aG mcpd USER`) for clients
that can speak HTTP over a Unix socket.

## Using it

Everything an agent can do is also a command, with readable output.

```sh
mcpd config list                          # every setting, its value and default
mcpd config set log_level debug

# Secrets: prefer stdin or a file (--value lands in shell history)
echo -n "$TOKEN" | mcpd secret set github/token --description "GitHub token"
mcpd secret set ssh/deploy_key --file ~/.ssh/id_ed25519
mcpd secret list                          # names only

# Plugins: Terraform providers
mcpd plugin install tf:hashicorp/random               # Terraform Registry
mcpd plugin install hashicorp/terraform-provider-local@v2.5.2   # GitHub
mcpd plugin list

# Resources of any provider, one flag per attribute
mcpd p random help
mcpd p ssh host create --ref web --host 203.0.113.10 --user deploy --private-key-secret deploy_key
mcpd p ssh host list

# Files and folders from websites, stored in mcpd's state directory
mcpd p file download create --ref data --url https://example.com/data.csv
mcpd p file download create --ref feed --url https://example.com/feed.csv --detect-changes
mcpd p file download update --ref feed    # compares hashes; fetches it if it changed
mcpd p file folder create --ref logs --url https://example.com/logs/ --include '*.gz'

# Store them in a bucket instead (--profile NAME before configure keeps both)
mcpd secret set file/aws_key --file key.txt
mcpd p file --storage s3 --bucket my-bucket --region us-east-1 \
  --access-key-id AKIA... --secret-access-key secret://aws_key configure

# Look into a CSV or TSV file, and query a SQLite database
mcpd p csv preview read --source /data/orders.csv
mcpd p sqlite query read --database /data/sales.db --sql 'SELECT count(*) AS n FROM orders'

# Shells on the hosts and clusters plans manage
mcpd connect web
mcpd connect web -c 'systemctl status nginx'

# Plans, runs and state
mcpd plan list
mcpd plan preview NAME
mcpd plan apply NAME
mcpd run list
mcpd state show PLAN

# Context agents read and write
mcpd context set _ oncall ops
mcpd context list
```

Changes that update or delete something ask for confirmation; pass `--yes` to
skip the question. Run `mcpd help` or `mcpd COMMAND --help` for the rest.

## Safety

- `mcpd config set read_only true` limits agents to reading: no applies,
  installs, shell commands or file writes. People at the CLI are not limited.
- Secrets an agent stores are scoped to it and cannot replace a person's.
  Agents can list secret names but never read values, and values are scrubbed
  from errors, history and run reports. Values shorter than 4 characters are
  refused, since they could not be told apart from ordinary text.
- Resources can be protected from deletion (`--prevent-destroy`), and an apply
  only makes the changes its preview showed.
- Host keys and WinRM certificates are pinned on first contact.

## Contributing

See [CONTRIBUTING](CONTRIBUTING.md). Security issues: [SECURITY](SECURITY.md).
Changes are listed in the [CHANGELOG](CHANGELOG.md).

## License

Copyright (C) 2026 Rangertaha

This program is free software: you can redistribute it and/or modify it under
the terms of the GNU General Public License as published by the Free Software
Foundation, either version 3 of the License, or (at your option) any later
version.

This program is distributed in the hope that it will be useful, but WITHOUT ANY
WARRANTY; without even the implied warranty of MERCHANTABILITY or FITNESS FOR A
PARTICULAR PURPOSE. See the GNU General Public License for more details.

You should have received a copy of the GNU General Public License along with
this program. If not, see <https://www.gnu.org/licenses/>.
