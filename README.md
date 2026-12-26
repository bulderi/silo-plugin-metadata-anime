# Anime Metadata (AniList & MAL) for Silo

Enrichment-only metadata provider for Silo that adds AniList (and optional
MyAnimeList) ratings, spoiler-filtered ranked tags, animation studios, Romaji
and native Japanese title aliases, voice actors/key staff, trailers, and
artwork to anime series and movies — without identifying titles or touching
TVDB/TMDB season and episode structure.

Works out of the box with **zero API keys required**.

## What it adds

- **AniList ratings** (0–100 percentage with exact vote counts from
  `stats.scoreDistribution`) and optional **MyAnimeList ratings** (out of 10,
  via public Jikan v4 or an official MAL API v2 Client ID).
- **Multi-season series aggregation.** A single TVDB series often maps to
  several AniList entries (one per season). The plugin resolves every main
  season (filtering out season-0 specials and spin-off movies), computes either
  a vote-weighted average across seasons or Season 1 only, and unions studios
  and tags across seasons.
- **Ranked anime tags as Silo keywords.** AniList community tags (such as
  `Isekai`, `Cyberpunk`, `Shounen`, `Time Manipulation`) are filtered by
  minimum relevance score (default `60%`), stripped of general/media spoilers
  by default, sorted by rank, and attached as keywords to improve search and
  recommendations.
- **Animation studios.** Main and supporting animation studios (such as MAPPA,
  ufotable, Kyoto Animation, Studio Ghibli) deduplicated across seasons.
- **Title aliases, cast/staff, and trailers.** Romaji, native Japanese, and
  alternate titles for search; Japanese voice actors and key staff (director,
  creator, series composition, composer) on full refreshes; YouTube trailers.
- **Artwork and per-season posters.** AniList cover art and wide banners, plus
  per-season posters exposed through Silo's `GetImages` artwork picker.
- **Zero-cost skip for non-anime libraries.** Uses the daily
  [Fribb/anime-lists](https://github.com/Fribb/anime-lists) ID map
  (`anime-list-mini.json`, cached on disk as a compact index and refreshed every
  24 hours with ETag validation). Non-anime titles miss locally in memory with zero outbound
  API calls, making the plugin safe to enable on large mixed Movie and TV
  libraries.

## Install

1. In Silo, open **Plugins > Catalog**, click **Add repository**, and paste:

   ```text
   https://raw.githubusercontent.com/bulderi/silo-plugin-metadata-anime/main/index.json
   ```

2. Find **Anime Metadata (AniList & MAL)** by `bulderi` under **Other sources**
   and click **Install**.

Binaries are published for Linux amd64, Linux arm64, macOS arm64, FreeBSD
amd64, and FreeBSD arm64, and signed with GitHub build provenance attestations.

## Setup

1. Place **Anime Metadata** *below* your primary metadata provider (TVDB or
   TMDB) in each anime or mixed movie/series library's metadata provider chain.
   Silo defaults its priority to `9` for both movies and series so it runs
   after primary providers.
2. Under **Settings > Library & Metadata > Ratings**, enable **AniList** (and
   **MAL** if you turn on a MyAnimeList source in plugin settings).
3. Optionally adjust plugin settings under **Plugins > Anime Metadata**:
   - **Metadata sources:** AniList is enabled by default (no key). Turn on
     **MyAnimeList via Jikan v4** (no key, 1 request per anime) or enter an
     official **MyAnimeList API v2 Client ID** (used instead of Jikan when set).
   - **Enrichment options:** toggle tags (plus minimum relevance %, spoiler
     hiding, and max tag count), animation studios, artwork, Japanese voice
     actors/key staff, trailers, and multi-season AniList rating aggregation
     (`weighted` vs `first_season`).
4. Run **Bulk Metadata Enrichment** under scheduled tasks (or wait for its
   hourly pass) to enrich existing titles.

## Good to know

- **Never identifies or restructures shows.** `Search` always returns empty, the
  plugin offers no seasons, episodes, or people, and `GetMetadata` never emits
  `ProviderId` or `ProviderIds`. TVDB/TMDB remains the sole owner of identity,
  titles, seasons, and episode numbering.
- **Fill-empty semantics.** Silo keeps the primary provider's scalar fields
  (overview, dates, runtime, poster) when already populated, unions studios and
  keywords, and merges rating sources per key.
- **Avoid duplicate MAL lookups.** If you already fetch MyAnimeList ratings
  through another plugin (such as MDBList), leave both MyAnimeList options off
  and let this plugin focus on AniList.
- **Partial metadata and retries.** By default, if one source is down or
  rate-limited, you get useful data from the other. Silo marks the title as
  found, so later bulk passes skip it. Refresh the title after recovery to
  fill gaps. To keep titles eligible for automatic retries, enable **Prefer
  retries over partial metadata** under **Metadata sources**. This returns a
  retryable error instead of partial metadata and can pause the entire bulk
  pass. The setting applies to all metadata requests. The artwork picker
  still shows available images. A MyAnimeList answer that makes no sense is
  skipped when AniList has data, with or without this option, and the title is
  not retried for it.
- **A series' end comes from its last season.** MyAnimeList decides that a series
  has ended, and when, only if it maps to a single entry. The last air date stays
  empty when a season without a full end date may have ended later.
- **Rate-limit friendly.** AniList lookups coalesce into batches of up to 50
  IDs per GraphQL request, stay paced below AniList's per-minute limit (`26/min`,
  burst `2`, adapting automatically to `X-RateLimit-Limit`), await short
  `X-RateLimit-Remaining: 0` resets (`≤ 15 s`) inline so Silo's bulk enrichment
  pass keeps running without aborting for an hour, pause on HTTP/GraphQL 429
  (`Retry-After`) or longer resets, and cache results in memory for 30 minutes.
  HTTP clients reject cross-origin and scheme-downgrading redirects so requests
  and optional MAL credentials never leave their configured upstream host.

---

## For developers

[manifest.json](manifest.json) declares the plugin ID, the capability, and the
rating sources. The `season` priority enables per-season posters in Silo's season
image picker; the plugin never changes the season structure. Silo looks up
`bulk_lookup_limit` titles at once and gives each 30 seconds, and MyAnimeList
allows about one request a second, so a higher limit would leave titles without
a MyAnimeList rating.

### What it maps

- **Unioned / merged per key:** `ratings.sources` (`anilist` and optional
  `myanimelist`), `metadata.keywords` (ranked spoiler-free tags), `studios`
  (animation studios across seasons), `title_aliases`, `people` (Japanese voice
  actors and key staff on full refresh), `videos` (trailers on full refresh).
- **Fill-empty fallbacks only:** `original_title`, `original_language`,
  `overview`, `year`, `release_date` (movies), `first_air_date` / `last_air_date`
  / `status` (series), `runtime` (movies), `genres`, `poster_path`.
- **Never emitted:** `provider_id`, `provider_ids`, `title`, `countries` (which
  Silo unions), and `backdrop_path` (AniList banners are exposed only as
  `banner` in `GetImages`).

### Failure and gRPC status mapping

An unknown or non-anime title returns an empty response with `OK`. By default,
a partial metadata response requires a rating, poster, overview, or a nonempty
list such as aliases or studios. If only basic fields such as year, status or
language are available, the plugin returns the retryable error.

When both sources fail, a rate limit takes priority over an outage. A malformed
MAL response preserves an earlier retryable AniList error, and is skipped when
AniList has answered. Rejected MAL credentials and caller cancellation take
precedence. With **Prefer retries
over partial metadata** enabled, a temporary AniList failure ends the metadata
lookup immediately, without contacting MAL.

When a caller sets a deadline, the plugin reserves a third of the remaining
time for a mapped MAL fallback and a tenth of the time left before a MAL
lookup to return existing AniList data. Metadata requests that prioritize
retries use the full caller budget.

Upstream failures map to gRPC statuses so Silo's bulk enrichment worker can distinguish
a miss from a retryable problem:

| Failure | gRPC Status |
|---|---|
| Upstream rate limit hit (HTTP/GraphQL 429, active pause, or an AniList queue longer than 45 seconds) | `RESOURCE_EXHAUSTED` |
| Configured MAL Client ID rejected (HTTP 401 or 403) | `UNAUTHENTICATED` |
| Upstream unreachable, HTTP 5xx or 408, public API 403, recognized HTML maintenance page, blocked cross-origin redirect, or mapping fetch failure without cache | `UNAVAILABLE` |
| AniList GraphQL 5xx, 408, 403, or `Internal Server Error` without a status | `UNAVAILABLE` |
| Unusable or oversized upstream response, or no time left in the plugin's own MyAnimeList queue | `INTERNAL` |
| Caller context canceled or deadline exceeded | `CANCELED` / `DEADLINE_EXCEEDED` |

### Build and test

```sh
make test        # go test -race ./...
make lint        # golangci-lint run ./...
make build       # host platform
make build-all   # dist/ binaries for all supported platforms
```

The binary version is stamped from `manifest.json` via `-ldflags "-X main.version=..."`.
See [CONTRIBUTING.md](CONTRIBUTING.md) for the full validation checklist.

### Release

[CONTRIBUTING.md](CONTRIBUTING.md) says how to cut a release. Pushing its tag
runs the CI checks, builds and signs every platform, publishes the GitHub
release, and updates `index.json` on `main`.

To verify a release binary:

```sh
gh attestation verify plugin-linux-amd64 \
  --repo bulderi/silo-plugin-metadata-anime \
  --source-ref refs/tags/v<version>
```

## Contributing

Read [CONTRIBUTING.md](CONTRIBUTING.md) before opening a pull request.

## License

AGPL-3.0-only.
