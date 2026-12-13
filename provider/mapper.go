package provider

import (
	"context"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultMappingURL is the daily-updated Fribb/anime-lists compact dataset
	// mapping TVDB, TMDB, and IMDb IDs to AniList and MAL IDs.
	DefaultMappingURL = "https://raw.githubusercontent.com/Fribb/anime-lists/master/anime-list-mini.json"

	mappingRefreshInterval = 24 * time.Hour
	mappingRetryBackoff    = 5 * time.Minute
	mappingMaxBytes        = 32 << 20            // 32 MiB defensive ceiling
	mappingMinEntries      = 5000                // reject truncated upstream files
	maxSeriesEntries       = anilistMaxBatchSize // keep multi-season lookup within one 50-item AniList batch
)

type contentKind string

const (
	contentKindUnknown contentKind = ""
	contentKindMovie   contentKind = "movie"
	contentKindSeries  contentKind = "series"
)

func parseContentKind(raw string) contentKind {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "movie", "film":
		return contentKindMovie
	case "series", "show", "tv":
		return contentKindSeries
	default:
		return contentKindUnknown
	}
}

type animeMediaType string

const (
	mediaTypeTV      animeMediaType = "TV"
	mediaTypeONA     animeMediaType = "ONA"
	mediaTypeOVA     animeMediaType = "OVA"
	mediaTypeSpecial animeMediaType = "SPECIAL"
	mediaTypeMovie   animeMediaType = "MOVIE"
)

func parseAnimeMediaType(raw string) animeMediaType {
	return animeMediaType(strings.ToUpper(strings.TrimSpace(raw)))
}

func (t animeMediaType) isMovie() bool {
	return t == mediaTypeMovie
}

func (t animeMediaType) isMovieLike() bool {
	switch t {
	case mediaTypeMovie, mediaTypeOVA, mediaTypeSpecial, mediaTypeONA:
		return true
	default:
		return false
	}
}

func (t animeMediaType) isSeriesMain() bool {
	return t == mediaTypeTV || t == mediaTypeONA
}

func (t animeMediaType) movieRank() int {
	switch t {
	case mediaTypeMovie:
		return 0
	case mediaTypeOVA:
		return 1
	case mediaTypeONA:
		return 2
	case mediaTypeSpecial:
		return 3
	default:
		return 4
	}
}

func (t animeMediaType) seriesRank() int {
	switch t {
	case mediaTypeTV:
		return 0
	case mediaTypeONA:
		return 1
	case mediaTypeOVA:
		return 2
	case mediaTypeSpecial:
		return 3
	default:
		return 4
	}
}

type optionalSeason struct {
	num int
	ok  bool
}

// MappedEntry is one anime entry from the ID mapping index.
type MappedEntry struct {
	Type       animeMediaType
	AniListID  int
	MALID      int
	season     optionalSeason // resolved season number for the lookup source
	tvdbSeason optionalSeason
	tmdbSeason optionalSeason
}

func (e MappedEntry) withSeasonPreference(preferTMDB bool) MappedEntry {
	first, second := e.tvdbSeason, e.tmdbSeason
	if preferTMDB {
		first, second = e.tmdbSeason, e.tvdbSeason
	}
	if first.ok {
		e.season = first
	} else if second.ok {
		e.season = second
	}
	return e
}

// MappingResult holds the ordered anime entries resolved for one Silo item.
// Entries[0] is always the primary entry (Season 1 for TV series, main MOVIE
// entry for films).
type MappingResult struct {
	Entries []MappedEntry
}

// Primary returns the first matched entry, or zero value if empty.
func (r MappingResult) Primary() MappedEntry {
	if len(r.Entries) == 0 {
		return MappedEntry{}
	}
	return r.Entries[0]
}

// AniListIDs returns the deduplicated AniList IDs across all matched entries,
// preserving season order.
func (r MappingResult) AniListIDs() []int {
	ids := make([]int, 0, len(r.Entries))
	seen := make(map[int]struct{}, len(r.Entries))
	for _, e := range r.Entries {
		if e.AniListID <= 0 {
			continue
		}
		if _, dup := seen[e.AniListID]; dup {
			continue
		}
		seen[e.AniListID] = struct{}{}
		ids = append(ids, e.AniListID)
	}
	return ids
}

// SeasonMap returns a lookup from AniList ID to its known season number
// (only for entries where season > 0).
func (r MappingResult) SeasonMap() map[int]int {
	seasons := make(map[int]int, len(r.Entries))
	for _, e := range r.Entries {
		if e.AniListID > 0 && e.season.ok && e.season.num > 0 {
			if _, exists := seasons[e.AniListID]; !exists {
				seasons[e.AniListID] = e.season.num
			}
		}
	}
	return seasons
}

// MALIDForSeason returns the first positive MAL ID mapped to the requested
// season number, or 0 if none matches.
func (r MappingResult) MALIDForSeason(season int) int {
	for _, e := range r.Entries {
		if e.MALID > 0 && e.season.ok && e.season.num == season {
			return e.MALID
		}
	}
	return 0
}

// IDMapper resolves TVDB/TMDB/IMDb external IDs to AniList and MyAnimeList IDs
// using an in-memory index backed by Fribb/anime-lists, refreshed daily with
// ETag validation and an optional on-disk cache so plugin restarts stay fast.
type IDMapper struct {
	sourceURL  string
	httpClient *http.Client
	userAgent  string
	cachePath  string
	minEntries int
	now        func() time.Time

	mu          sync.RWMutex
	idx         *mappingIndex
	etag        string
	loadedAt    time.Time
	lastAttempt time.Time
	refreshMu   sync.Mutex
}

// MapperOption configures an IDMapper.
type MapperOption func(*IDMapper)

// WithMappingURL overrides the Fribb/anime-lists JSON URL (useful for tests).
func WithMappingURL(rawURL string) MapperOption {
	return func(m *IDMapper) {
		if strings.TrimSpace(rawURL) != "" {
			m.sourceURL = rawURL
		}
	}
}

// WithMappingHTTPClient sets the HTTP client used to fetch the mapping file.
func WithMappingHTTPClient(c *http.Client) MapperOption {
	return func(m *IDMapper) {
		if c != nil {
			m.httpClient = c
		}
	}
}

// WithMappingCachePath sets the local disk cache path (empty disables disk cache).
func WithMappingCachePath(path string) MapperOption {
	return func(m *IDMapper) {
		m.cachePath = path
	}
}

// WithMappingUserAgent sets the User-Agent header for mapping fetches.
func WithMappingUserAgent(ua string) MapperOption {
	return func(m *IDMapper) {
		if strings.TrimSpace(ua) != "" {
			m.userAgent = ua
		}
	}
}

// WithMappingMinEntries overrides the minimum entry count sanity check (for tests).
func WithMappingMinEntries(n int) MapperOption {
	return func(m *IDMapper) {
		m.minEntries = n
	}
}

// WithMappingClock overrides the clock used for refresh TTL checks (for tests).
func WithMappingClock(fn func() time.Time) MapperOption {
	return func(m *IDMapper) {
		if fn != nil {
			m.now = fn
		}
	}
}

// NewIDMapper constructs a lazy-loading IDMapper.
func NewIDMapper(opts ...MapperOption) *IDMapper {
	m := &IDMapper{
		sourceURL:  DefaultMappingURL,
		httpClient: newConfinedHTTPClient(30 * time.Second),
		userAgent:  "silo-plugin-metadata-anime",
		cachePath:  defaultMappingCachePath(),
		minEntries: mappingMinEntries,
		now:        time.Now,
	}
	for _, opt := range opts {
		opt(m)
	}
	return m
}

// Lookup resolves external IDs for a "movie" or "series" into ordered anime
// entries. Returns an empty MappingResult and nil error when the title is not
// an anime, without contacting AniList or MAL.
func (m *IDMapper) Lookup(ctx context.Context, contentType string, externalIDs map[string]string) (MappingResult, error) {
	return m.lookup(ctx, parseContentKind(contentType), externalIDs)
}

func (m *IDMapper) lookup(ctx context.Context, kind contentKind, externalIDs map[string]string) (MappingResult, error) {
	if kind == contentKindUnknown {
		return MappingResult{}, nil
	}
	if err := ctx.Err(); err != nil {
		return MappingResult{}, err
	}
	idx, err := m.ensureIndex(ctx)
	if err != nil {
		return MappingResult{}, err
	}
	if idx == nil {
		return MappingResult{}, ErrUnavailable
	}

	tvdb := normalizeNumericID(externalIDs["tvdb"])
	tmdb := normalizeNumericID(externalIDs["tmdb"])
	imdb := normalizeIMDbID(externalIDs["imdb"])

	switch kind {
	case contentKindMovie:
		return lookupMovie(idx, tmdb, imdb), nil
	case contentKindSeries:
		return lookupSeries(idx, tvdb, tmdb, imdb), nil
	default:
		return MappingResult{}, nil
	}
}

func positiveIDSortKey(id int) int {
	if id > 0 {
		return id
	}
	return math.MaxInt
}

func lookupMovie(idx *mappingIndex, tmdb, imdb string) MappingResult {
	var raw []MappedEntry
	if tmdb != "" {
		raw = idx.byTMDBMovie[tmdb]
	}
	if len(raw) == 0 && imdb != "" {
		for _, e := range idx.byIMDb[imdb] {
			if e.Type.isMovieLike() {
				raw = append(raw, e)
			}
		}
	}
	if len(raw) == 0 {
		return MappingResult{}
	}

	entries := dedupeEntries(raw)
	sort.SliceStable(entries, func(i, j int) bool {
		ri, rj := entries[i].Type.movieRank(), entries[j].Type.movieRank()
		if ri != rj {
			return ri < rj
		}
		ai, aj := positiveIDSortKey(entries[i].AniListID), positiveIDSortKey(entries[j].AniListID)
		if ai != aj {
			return ai < aj
		}
		return positiveIDSortKey(entries[i].MALID) < positiveIDSortKey(entries[j].MALID)
	})
	// A movie item corresponds to one film; keep the best matching entry.
	return MappingResult{Entries: entries[:1]}
}

func lookupSeries(idx *mappingIndex, tvdb, tmdb, imdb string) MappingResult {
	var (
		raw        []MappedEntry
		preferTMDB bool
	)
	switch {
	case tvdb != "" && len(idx.byTVDB[tvdb]) > 0:
		raw = idx.byTVDB[tvdb]
	case tmdb != "" && len(idx.byTMDBTV[tmdb]) > 0:
		raw = idx.byTMDBTV[tmdb]
		preferTMDB = true
	case imdb != "" && len(idx.byIMDb[imdb]) > 0:
		for _, e := range idx.byIMDb[imdb] {
			if !e.Type.isMovie() {
				raw = append(raw, e)
			}
		}
	}
	if len(raw) == 0 {
		return MappingResult{}
	}

	resolved := make([]MappedEntry, len(raw))
	for i, e := range raw {
		resolved[i] = e.withSeasonPreference(preferTMDB)
	}

	// Prefer main serialized entries (TV/ONA or explicit season > 0) over
	// season-0 specials and spin-off movies sharing the same franchise ID.
	var main, fallback []MappedEntry
	for _, e := range dedupeEntries(resolved) {
		isSpecialSeason := e.season.ok && e.season.num == 0
		if !e.Type.isMovie() && !isSpecialSeason && (e.Type.isSeriesMain() || (e.season.ok && e.season.num > 0)) {
			main = append(main, e)
		} else if !e.Type.isMovie() {
			fallback = append(fallback, e)
		}
	}

	chosen := main
	if len(chosen) == 0 {
		// Some TVDB series consist purely of OVAs or specials (e.g. FLCL).
		chosen = fallback
	}
	if len(chosen) == 0 {
		return MappingResult{}
	}

	sort.SliceStable(chosen, func(i, j int) bool {
		si, sj := seasonSortKey(chosen[i]), seasonSortKey(chosen[j])
		if si != sj {
			return si < sj
		}
		ti, tj := chosen[i].Type.seriesRank(), chosen[j].Type.seriesRank()
		if ti != tj {
			return ti < tj
		}
		ai, aj := positiveIDSortKey(chosen[i].AniListID), positiveIDSortKey(chosen[j].AniListID)
		if ai != aj {
			return ai < aj
		}
		return positiveIDSortKey(chosen[i].MALID) < positiveIDSortKey(chosen[j].MALID)
	})

	if len(chosen) > maxSeriesEntries {
		chosen = chosen[:maxSeriesEntries]
	}
	return MappingResult{Entries: chosen}
}

func seasonSortKey(e MappedEntry) int {
	if e.season.ok && e.season.num > 0 {
		return e.season.num
	}
	return math.MaxInt
}

func dedupeEntries(in []MappedEntry) []MappedEntry {
	out := make([]MappedEntry, 0, len(in))
	type key struct {
		anilist int
		mal     int
		season  optionalSeason
	}
	seen := make(map[key]struct{}, len(in))
	for _, e := range in {
		if e.AniListID <= 0 && e.MALID <= 0 {
			continue
		}
		k := key{anilist: e.AniListID, mal: e.MALID, season: e.season}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, e)
	}
	return out
}
