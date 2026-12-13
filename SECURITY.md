# Security policy

## Supported versions

Only the latest release receives fixes. Update through the plugin catalog in
Silo or upload the latest release binary.

## Reporting a vulnerability

Report security issues privately through
[GitHub's private vulnerability reporting](https://github.com/bulderi/silo-plugin-metadata-anime/security/advisories/new),
not in a public issue. Include the plugin version, Silo version, and
reproduction steps. Never include a real MAL Client ID; replace it with a
placeholder.

## What the plugin handles

- **Credentials.** An optional MyAnimeList API v2 Client ID is stored by Silo
  as a secret plugin setting and passed to the plugin on configure. The plugin
  sends it only to `api.myanimelist.net` in the `X-MAL-CLIENT-ID` header and
  never logs it.
- **Network access.** The plugin contacts only `raw.githubusercontent.com`
  (for `Fribb/anime-lists/master/anime-list-mini.json`), `graphql.anilist.co`,
  and when opted in, `api.jikan.moe` or `api.myanimelist.net`. All HTTP clients
  reject cross-origin and scheme-downgrading redirects so credentials and
  requests stay confined to their configured upstream host.
- **Local state.** The plugin caches the public `anime-list-mini.json` mapping
  file and its ETag under a private (`0700`) cache directory to avoid
  re-downloading it on restarts. All other state (response caches, rate-limit
  pauses, and configuration) stays in memory only.
