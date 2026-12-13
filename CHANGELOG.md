# Changelog

Notable changes to Anime Metadata (AniList & MAL) for Silo. Versions follow
`version` in `manifest.json`, and each release is tagged `v<version>`.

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
