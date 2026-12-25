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
make check       # fmt-check, vet, staticcheck, race tests: run before every PR
make fuzz        # the fuzzers, 30s each (FUZZTIME=2m make fuzz for longer)
make snapshot    # deb, rpm and archives into dist/, nothing published
make diagrams    # re-render docs/diagrams/*.svg from docs/diagrams/src/*.dot
```

Tests never reach real clouds or the network: providers, SSH, WinRM and
Kubernetes are faked in process. Keep it that way.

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
- In the pull request, say what changed, why, and how you tested it (the
  `make check` and `make fuzz` results).

## Releases

Releases are cut from `main` by the maintainer, by pushing a `vX.Y.Z` tag
(`make next` prints the next version) and starting the release workflow on it:
`gh workflow run release.yml --ref vX.Y.Z -f tag=vX.Y.Z`. The release workflow runs CI on the tag,
refuses tags that are not on `main`, and publishes the archives, deb and rpm
packages and checksums. CI runs only for releases and by hand; run the checks locally.

## License

By contributing you agree that your work is licensed under GPL-3.0-or-later.
