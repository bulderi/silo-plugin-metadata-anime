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
- **Untrusted answers.** The plugin limits the size of every download and
  answer, the number of titles and IDs it accepts, and how much upstream text
  reaches errors and logs. Artwork links must use HTTPS, and trailer keys must
  look like video IDs. An ID map without enough usable IDs is rejected and the
  previous one stays in use.
- **Local state.** The plugin caches a compact index of the public
  `anime-list-mini.json` mapping and its ETag in a private (`0700`) directory
  to avoid downloading it again on restarts. The directory is in the user's
  cache directory, or in the temporary directory when there is no home
  directory. In the temporary directory, the plugin does not use a cache
  directory that belongs to another user or that others can write to. All
  other state (response caches, rate-limit pauses, and configuration) stays in
  memory only.
