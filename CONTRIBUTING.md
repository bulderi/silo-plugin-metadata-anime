# Contributing to Anime Metadata

The [Silo contribution guide](https://github.com/Silo-Server/.github/blob/main/CONTRIBUTING.md)
covers project-wide coordination, focused changes, evidence, AI disclosure, and
pull request expectations. Those requirements apply here; this guide adds the
plugin-specific workflow.

## Before you start

This repository owns the `bulderi.anime-metadata` plugin, including its
Fribb/anime-lists ID mapper, AniList GraphQL batch client, optional MyAnimeList
(Jikan v4 / MAL API v2) client, enrichment merging logic, and repository index
generator (`cmd/genindex` and `internal/catalogindex`). Plugin contracts belong
in [`silo-plugin-sdk`](https://github.com/Silo-Server/silo-plugin-sdk), and
host metadata merging and rating display belong in
[`silo-server`](https://github.com/Silo-Server/silo-server).

Open an [issue](https://github.com/bulderi/silo-plugin-metadata-anime/issues)
before changing declared rating sources, capability metadata (`lookup_provider_ids`,
`lookup_images`, `bulk_lookup_limit`), or the enrichment-only contract (this
plugin must never return `ProviderId`/`ProviderIds` or search matches).

## Development setup

Use the Go version declared in `go.mod`, and install `jq` for the `Makefile`
build targets. A local `go.work` may point at a sibling SDK checkout while
developing both repositories, but committed code and CI must resolve the tagged
SDK dependency with `GOWORK=off`. Never commit real MAL Client IDs, private
deployment URLs, captured responses from a private library, or a local
filesystem `replace` directive.

## Validate your change

```sh
GOWORK=off go test -race ./...
GOWORK=off go vet ./...
GOWORK=off go build ./...
GOWORK=off go run . manifest >/dev/null
gofmt -l .
golangci-lint run ./...
```

The manifest command must exit cleanly, and `gofmt -l .` and `golangci-lint`
must report nothing. Any rating source added in `provider/metadata.go` must
match `rating_sources` in `manifest.json` (guarded by `TestManifestContract`).

## Cutting a release

Rerun the validation checks above. Before tagging a release, raise `version` in
`manifest.json` following semantic versioning (patch for fixes, minor for
features, major for changes requiring administrator action), and add a matching
`## <version> — YYYY-MM-DD` section to `CHANGELOG.md`: the release workflow
extracts release notes from that section and refuses a tag without one. Then
push the tag `v<version>`. Never
edit `index.json` by hand — the release workflow generates it from the signed
release binaries, and `TestCommittedIndex` verifies it.

## Open the pull request

Use a Conventional Commit title, explain any change to which fields or ratings
Silo receives, and include the actual validation output.
