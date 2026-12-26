# Changelog

Notable changes to Anime Metadata (AniList & MAL) for Silo. Versions follow
`version` in `manifest.json`, and each release is tagged `v<version>`.

## 1.1.3 — 2026-12-26

- Lookups no longer wait while the anime ID map is updated. The older map answers
  at once and the new one is downloaded in the background.
- With a MyAnimeList source enabled, bulk enrichment could stop making progress
  or save titles without a MyAnimeList rating. Silo now looks up 20 titles at a
  time instead of 50, which is what MyAnimeList's pace allows.
- An unusable answer from MyAnimeList no longer discards what AniList supplied.
- Series status and the last air date no longer come from an earlier season than
  the last one. They stay empty when the end is not known.
- A later season's poster can no longer become the poster of the series.
- Dailymotion trailers are gone, because Silo never shows them. They also hid the
  YouTube trailer from MyAnimeList.
- Silo no longer records a person as not found because of this plugin.
- The MAL Client ID is removed from error messages however a server encodes it.

## 1.1.2 — 2026-12-23

- Limited how much memory and processing time a faulty or manipulated answer
  from AniList, MyAnimeList or the anime ID map can use.
- Keep the previous anime ID map when a new download has no usable IDs, instead
  of treating every anime as unknown.
- Dropped trailer keys that are not video IDs, dates that do not exist, and NUL
  characters. The last two could keep Silo from saving a title.
- Shortened upstream text in errors and logs.
- Made the cache directory private on installations that started with 0.1.0.
  Without a home directory, the plugin no longer uses a temporary cache
  directory that another user controls.

## 1.1.1 — 2026-12-23

- Library refreshes now combine waiting titles into shared AniList requests
  instead of queueing one request per title. In a simulation of 400 titles with
  8 parallel lookups, requests fell from 390 to 58 and the time from 15 to just
  over 2 minutes.
- Fixed titles failing as rate-limited when many lookups ran in parallel.
- Made the first lookup after a plugin start more than 100 times faster by
  caching the anime ID map as a compact index. The first start after this
  update downloads the map once.
- Shortened the wait for a single title that is not cached by about 175 ms.
- When the ID map cannot be downloaded, lookups already waiting for it share
  that failure instead of each repeating the download.

## 1.1.0 — 2026-12-20

- Keep useful metadata and artwork from AniList or MyAnimeList when the other
  source is temporarily unavailable or rate-limited. If neither source can
  help, return a retryable error.
- Added **Prefer retries over partial metadata** in Metadata sources. By
  default, Silo marks a partial result as found and skips it in later bulk
  passes. Enable this option to retry later instead. A retryable error can
  pause the bulk pass. The artwork picker still shows available images.
- Fixed a bug that let a later season supply series metadata, artwork, the
  first-season rating, or the MyAnimeList ID when AniList omitted the primary
  season. Available seasons still contribute to weighted ratings, studios,
  tags, trailers, series status, and the last air date.
- Use the primary season's MyAnimeList premiere date when its AniList date is
  incomplete. Leave the date empty if neither source provides it.
- Label later-season trailers separately and keep the primary MyAnimeList
  trailer when AniList has no usable trailer for the primary season. Shared
  YouTube videos appear only once.

## 1.0.1 — 2026-12-13

Bug-fix and CI hardening patch release.

- Consolidated HTTPS URL validation into `provider.ValidHTTPSURL` and reused it
  across `main` and `provider` image resolution.
- Validated MyAnimeList Client ID header characters before pause-gate and
  rate-limiter checks so invalid IDs return `ErrKeyRejected` immediately without
  consuming rate-limit quota.
- Switched secret redaction in MAL errors to a single-pass replacer covering
  raw, query-escaped, and path-escaped variants longest-first so secrets cannot
  leak encoded fragments or re-match inside `[REDACTED]`.
- Restored `0o644` permissions on generated public `index.json` files in
  `cmd/genindex`.
- Fixed a `pipefail`/SIGPIPE bug in the release workflow `guard` job, enforced
  strict stable SemVer 2.0.0 tag checks, aligned CI/release Go toolchains with
  `go.mod` (`GOTOOLCHAIN=local`), guarded `Makefile` builds against missing or
  `null` manifest versions, and switched workflow runners to `ubuntu-latest`.

## 1.0.0 — 2026-12-13

First stable release.

- Built with Go 1.27.5 and updated dependencies (`google.golang.org/grpc`
  v1.86.0, `golang.org/x/net` v0.65.0, `golang.org/x/sys` v0.51.0,
  `golang.org/x/text` v0.45.0), resolving Go standard library and `x/net`
  security advisories.
- Confined release index generation file access with `os.OpenRoot`, added
  bounds-checked `int32` conversions, tightened error wrapping, and hardened
  URL, header, rate-limit, and MAL Client ID redaction handling with parser
  fuzz tests and negative security tests.
- Hardened CI and release workflows with `govulncheck`, `golangci-lint` v2
  configuration, `actionlint`, `zizmor`, Dependabot, reproducible
  double-build checksum verification, and isolated Sigstore-verified release
  publishing (`guard` → `build` → `attest` → `release`).

## 0.1.0 — 2026-12-13

First release.

- Enrichment-only Silo metadata provider (`bulderi.anime-metadata`, capability
  `anime`) that runs below TVDB or TMDB without identifying titles or altering
  season and episode structure.
- Local ID resolution via the daily `Fribb/anime-lists` `anime-list-mini.json`
  dataset (ETag-validated with a 24-hour refresh and on-disk cache), supporting
  TVDB, TMDB (series and `themoviedb_id.movie` arrays), and IMDb lookups so
  non-anime titles in mixed libraries skip with zero outbound API calls.
- Batched AniList GraphQL client (up to 50 IDs per request, no API key needed)
  with adaptive `X-RateLimit-Limit` pacing, `Retry-After` / HTTP 429 pauses,
  and a 30-minute in-memory TTL cache.
- Multi-season TVDB series aggregation: vote-weighted or first-season AniList
  scores (using exact `stats.scoreDistribution` vote counts), deduplicated
  animation studios across seasons, spoiler-filtered ranked tags as Silo
  keywords, Romaji/native title aliases, Japanese voice actors and key staff,
  trailers, and AniList cover art/banners including per-season posters via
  `GetImages`.
- Optional MyAnimeList enrichment via public Jikan v4 (no key) or the official
  MAL API v2 when an administrator provides a MAL Client ID.
- Signed cross-platform releases (`linux/amd64`, `linux/arm64`, `darwin/arm64`,
  `freebsd/amd64`, `freebsd/arm64`) with Sigstore build provenance and an
  auto-generated `index.json` plugin catalog index.
