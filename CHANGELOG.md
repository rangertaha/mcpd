# Changelog

All notable changes to this project are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project uses
[Semantic Versioning](https://semver.org/).

## [Unreleased]

First release.

### Added

- Plan engine: plans with typed inputs and outputs, modules, prompts and
  context references, executed as a dependency graph with parallel nodes,
  create-before-destroy, refresh, import, taint and protection from deletion.
  An apply only makes the changes its preview showed.
- Terraform providers over plugin protocol 5 and 6, installed from the
  Terraform or OpenTofu Registry, GitHub releases or a local path, with
  checksums verified and versions locked per plan.
- Built-in `ssh`, `rdp` (WinRM) and `k8s` providers: hosts and clusters as
  resources, with pooled connections, shells, commands, file copies, port
  forwards and pinned host keys and certificates.
- Built-in `file` provider: files (`file_download`) and folders of links
  (`file_folder`) downloaded from websites, with checksums, size limits and,
  for files, change detection by hash, and stored on disk or in S3, Google
  Cloud Storage or Azure Blob.
- Built-in data providers, whose steps each take the SHA-256 of their source
  and run again when it changes: `unpack` (gzip, bzip2, zip and tar), `csv`
  (typed records from CSV and TSV), `dataframe` (statistics, filters, groups
  and aggregates) and `sqlite` (tables loaded from records, and read-only
  queries).
- MCP server for agents over stdio, a Unix socket and HTTP with a bearer
  token: plans, runs, resources, state, context, plugins, secrets, shells and
  files.
- Concurrent runs with cancellation, locks and crash recovery.
- State in SQLite through GORM: resources, outputs, change history, a graph of
  dependencies, and versioned context entries agents keep per plugin or plan.
- Secrets encrypted at rest, given to providers by name and scrubbed from all
  output; agents see names only and cannot change a person's secrets.
- `read_only` mode, a plugin and secret policy for agents, and Prometheus
  metrics.
- CLI for people, with readable output: every provider resource type as a
  command, `connect` and `forward` for hosts and pods, and commands for
  plugins, secrets, context, plans, runs, state and settings.
- deb and rpm packages with a hardened systemd service and an `mcpd` service
  account; archives for Linux and macOS.
