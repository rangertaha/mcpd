# Contributing

Thanks for helping. Open an issue first for anything larger than a small fix,
so we can agree on the approach before you spend time on it.

## Setup

You need Go (the version in `go.mod`), `make` and
[staticcheck](https://staticcheck.dev) (`go install honnef.co/go/tools/cmd/staticcheck@latest`).
Packaging also needs [GoReleaser](https://goreleaser.com)
(`go install github.com/goreleaser/goreleaser/v2@latest`). Run `make help` for
every target.

```sh
make build       # bin/mcpd
make check       # fmt-check, vet, lint (staticcheck + internal/lint), race tests
make fuzz        # the fuzzers, 30s each (FUZZTIME=2m make fuzz for longer)
make snapshot    # deb, rpm and archives into dist/, nothing published
make diagrams    # re-render docs/diagrams/*.svg from docs/diagrams/src/*.dot
```

Tests never reach real clouds or the network: providers, SSH, WinRM and
Kubernetes are faked in process. Keep it that way.

### Hooks

Run `make hooks` once per clone. It points git at `scripts/hooks`, whose
pre-push hook refuses:

- a direct push to `main` or `develop`, or deleting either (they move only
  through merged pull requests);
- a commit with a `Co-authored-by` trailer or "generated with" in its message;
- a commit whose message contains a word you have listed with
  `git config --add hooks.denyword WORD` (words your commits must never
  contain; kept in your local git config, not in the repository);
- a `wip`, `fixup!` or `squash!` subject;
- code that fails `make check`, or `make fuzz` unless you push with `FAST=1`.
  The race tests always run. The checks run on exactly the commits being
  pushed, in a temporary worktree.

The message checks cover every commit not yet on a remote, force pushes
included. A tag push skips only `make check` and `make fuzz`: the tagged
commit and an annotated tag's message are checked too.

### Lint rules

`make lint` also runs `internal/lint`, checks for mistakes that came back
more than once:

- in `internal/cli`, results reach stdout only through the `--json`-aware
  printers (functions marked `//mcpd:stdout`, such as `g.done`);
- in `internal/server`, every agent tool is registered through `tool`, which
  enforces read-only mode;
- `InsecureSkipVerify` only where a pin check replaces verification, marked
  `mcpd:pinned`;
- the CLI and the MCP server call `internal/app`, not the store, engine and
  other core packages directly. Calls that remain are listed in
  `internal/lint/boundary_allowlist.txt`. That list is edited by hand and only
  ever shrinks: lower or delete an entry when you move a call into `app`, and
  never add one;
- each data format has one package that parses it: plan specs are read only
  by `internal/engine`. Other packages, the store included, take what the
  engine derives (such as `Store.ModulesOf`) and never decode plan-shaped
  JSON themselves. Parsing is strict and fails closed: a plan file with data
  after its object, or a key given twice, is refused.

### Database migrations

The store migrates its schema when it opens. Data derived from other rows
(such as `plan_modules`, the plans each plan uses) is filled in once, and a
counter marks it done so it never runs twice. This assumes one mcpd version
writes to a database: an older binary writing plans after an upgrade would
leave such tables stale, and the mark stops them being refilled.
Downgrades are not supported.

When a stricter parser refuses data an older version stored, the migration
keeps its meaning or fails closed, never "empty result". Stored plan specs
are the example: an older mcpd ran the first JSON value and let
`encoding/json` resolve duplicate keys. On opening, each such spec is
rewritten to exactly what it ran (checked against the old decoder's
reading), as a new plan version with a `migrate` line in its history
holding the original text. A spec that can't be kept that way is marked
unreadable and listed at start-up and by `mcpd plan check`; while one
exists, plan updates and deletes are refused unless a person forces them,
because the plans it uses as modules are unknown.

## Branches and pull requests

- `main` holds released code; `develop` collects finished work.
- Branch from `develop` as `feature/short-name` (or `fix/short-name`) and open
  the pull request against `develop`.
- `develop` reaches `main` through its own pull request.
- Pull requests are merged with merge commits. `develop` and `main` are never
  rebased or force-pushed.
- Commit messages follow [Conventional Commits](https://www.conventionalcommits.org):
  `fix: ...`, `feat: ...`, `docs: ...`, `build: ...`. Say what changed and why
  in the body. Every bug fix comes with a test that fails without it.
- Pull requests follow the template in `.github/pull_request_template.md`:
  what changed, why, the test that fails on the old code, the gate results, the
  surfaces touched (CLI, agent tools, docs), existing data and crash or
  concurrency between steps, and the root cause when it fixes an earlier fix.

## Releases

Releases are cut from `main` by the maintainer, by pushing a `vX.Y.Z` tag
(`make next` prints the next version) and starting the release workflow on it:
`gh workflow run release.yml --ref vX.Y.Z -f tag=vX.Y.Z`. The release workflow runs CI on the tag,
refuses tags that are not on `main`, and publishes the archives, deb and rpm
packages and checksums. CI runs only for releases and by hand; run the checks locally.

## License

By contributing you agree that your work is licensed under GPL-3.0-or-later.
