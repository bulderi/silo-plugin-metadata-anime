package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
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

// MappedEntry is one anime entry from the ID mapping index.
type MappedEntry struct {
	Type          animeMediaType
	AniListID     int
	MALID         int
	Season        int // resolved season number for the lookup source (>0 when known, 0 for specials)
	HasSeason     bool
	tvdbSeason    int
	hasTVDBSeason bool
	tmdbSeason    int
	hasTMDBSeason bool
}

func (e MappedEntry) withSeasonPreference(preferTMDB bool) MappedEntry {
	if preferTMDB {
		switch {
		case e.hasTMDBSeason:
			e.Season, e.HasSeason = e.tmdbSeason, true
		case e.hasTVDBSeason:
			e.Season, e.HasSeason = e.tvdbSeason, true
		}
		return e
	}
	switch {
	case e.hasTVDBSeason:
		e.Season, e.HasSeason = e.tvdbSeason, true
	case e.hasTMDBSeason:
		e.Season, e.HasSeason = e.tmdbSeason, true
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
// (only for entries where Season > 0).
func (r MappingResult) SeasonMap() map[int]int {
	seasons := make(map[int]int, len(r.Entries))
	for _, e := range r.Entries {
		if e.AniListID > 0 && e.HasSeason && e.Season > 0 {
			if _, exists := seasons[e.AniListID]; !exists {
				seasons[e.AniListID] = e.Season
			}
		}
	}
	return seasons
}

// MALIDForSeason returns the first positive MAL ID mapped to the requested
// season number, or 0 if none matches.
func (r MappingResult) MALIDForSeason(season int) int {
	for _, e := range r.Entries {
		if e.MALID > 0 && e.HasSeason && e.Season == season {
			return e.MALID
		}
	}
	return 0
}

type mappingIndex struct {
	byTVDB      map[string][]MappedEntry
	byTMDBTV    map[string][]MappedEntry
	byTMDBMovie map[string][]MappedEntry
	byIMDb      map[string][]MappedEntry
	entryCount  int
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

func defaultMappingCachePath() string {
	dir, err := os.UserCacheDir()
	if err != nil || strings.TrimSpace(dir) == "" {
		dir = filepath.Join(os.TempDir(), fmt.Sprintf("silo-plugin-metadata-anime-%d", os.Getuid()))
	} else {
		dir = filepath.Join(dir, "silo-plugin-metadata-anime")
	}
	return filepath.Join(dir, "anime-list-mini.json")
}

// Lookup resolves external IDs for a "movie" or "series" into ordered anime
// entries. Returns an empty MappingResult and nil error when the title is not
// an anime, without contacting AniList or MAL.
func (m *IDMapper) Lookup(ctx context.Context, contentType string, externalIDs map[string]string) (MappingResult, error) {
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

	switch parseContentKind(contentType) {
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
		isSpecialSeason := e.HasSeason && e.Season == 0
		if !e.Type.isMovie() && !isSpecialSeason && (e.Type.isSeriesMain() || (e.HasSeason && e.Season > 0)) {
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
	if e.HasSeason && e.Season > 0 {
		return e.Season
	}
	return math.MaxInt
}

func dedupeEntries(in []MappedEntry) []MappedEntry {
	out := make([]MappedEntry, 0, len(in))
	type key struct {
		anilist int
		mal     int
		season  int
	}
	seen := make(map[key]struct{}, len(in))
	for _, e := range in {
		if e.AniListID <= 0 && e.MALID <= 0 {
			continue
		}
		k := key{anilist: e.AniListID, mal: e.MALID, season: e.Season}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, e)
	}
	return out
}

func (m *IDMapper) cachedSnapshot(now time.Time) (idx *mappingIndex, etag string, usable bool) {
	m.mu.RLock()
	idx = m.idx
	etag = m.etag
	loadedAt := m.loadedAt
	lastAttempt := m.lastAttempt
	m.mu.RUnlock()

	if idx != nil && (now.Sub(loadedAt) < mappingRefreshInterval || now.Sub(lastAttempt) < mappingRetryBackoff) {
		return idx, etag, true
	}
	return idx, etag, false
}

func (m *IDMapper) ensureIndex(ctx context.Context) (*mappingIndex, error) {
	if idx, _, ok := m.cachedSnapshot(m.now()); ok {
		return idx, nil
	}

	m.refreshMu.Lock()
	defer m.refreshMu.Unlock()

	now := m.now()
	idx, etag, ok := m.cachedSnapshot(now)
	if ok {
		return idx, nil
	}

	// On cold start, load disk cache (plus persisted ETag) first if fresh enough,
	// or keep it ready as fallback if remote fetch fails or returns 304.
	if idx == nil && m.cachePath != "" {
		if cachedIdx, cachedETag, modTime, loaded := m.loadDiskCache(); loaded {
			idx = cachedIdx
			etag = cachedETag
			m.mu.Lock()
			m.idx = cachedIdx
			m.etag = cachedETag
			m.loadedAt = modTime
			m.mu.Unlock()
			if now.Sub(modTime) < mappingRefreshInterval {
				return cachedIdx, nil
			}
		}
	}

	m.mu.Lock()
	m.lastAttempt = now
	m.mu.Unlock()

	freshIdx, newETag, notModified, err := m.fetchRemote(ctx, etag)
	if err != nil {
		if idx != nil {
			log.Printf("anime-metadata: mapping refresh failed (%v); keeping cached index (%d entries)", err, idx.entryCount)
			return idx, nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("%w: fetch anime ID mapping: %v", ErrUnavailable, err)
	}
	if notModified && idx != nil {
		m.touchDiskCache(now)
		m.mu.Lock()
		m.loadedAt = now
		m.mu.Unlock()
		return idx, nil
	}
	if freshIdx != nil {
		m.mu.Lock()
		m.idx = freshIdx
		m.etag = newETag
		m.loadedAt = now
		m.mu.Unlock()
		return freshIdx, nil
	}
	return idx, nil
}

func (m *IDMapper) etagPath() string {
	if m.cachePath == "" {
		return ""
	}
	return m.cachePath + ".etag"
}

func (m *IDMapper) loadDiskCache() (*mappingIndex, string, time.Time, bool) {
	info, err := os.Stat(m.cachePath)
	if err != nil || info.Size() == 0 || info.Size() > mappingMaxBytes {
		return nil, "", time.Time{}, false
	}
	data, err := os.ReadFile(m.cachePath)
	if err != nil {
		return nil, "", time.Time{}, false
	}
	idx, err := parseFribbMapping(data, m.minEntries)
	if err != nil {
		return nil, "", time.Time{}, false
	}
	var etag string
	if rawETag, err := os.ReadFile(m.etagPath()); err == nil {
		etag = strings.TrimSpace(string(rawETag))
	}
	return idx, etag, info.ModTime(), true
}

func (m *IDMapper) saveDiskCache(data []byte, etag string) {
	if m.cachePath == "" {
		return
	}
	dir := filepath.Dir(m.cachePath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	if err := writeFileAtomic(m.cachePath, data); err != nil {
		return
	}
	if ep := m.etagPath(); ep != "" {
		if etag != "" {
			_ = writeFileAtomic(ep, []byte(etag))
		} else {
			_ = os.Remove(ep)
		}
	}
}

func (m *IDMapper) touchDiskCache(ts time.Time) {
	if m.cachePath == "" {
		return
	}
	_ = os.Chtimes(m.cachePath, ts, ts)
}

func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".anime-cache-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

func (m *IDMapper) fetchRemote(ctx context.Context, etag string) (*mappingIndex, string, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.sourceURL, nil)
	if err != nil {
		return nil, "", false, err
	}
	req.Header.Set("User-Agent", m.userAgent)
	req.Header.Set("Accept", "application/json")
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}

	resp, err := m.httpClient.Do(req)
	if err != nil {
		return nil, "", false, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotModified {
		return nil, etag, true, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "", false, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	limited := io.LimitReader(resp.Body, mappingMaxBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, "", false, err
	}
	if len(data) > mappingMaxBytes {
		return nil, "", false, errors.New("mapping file exceeds size limit")
	}

	idx, err := parseFribbMapping(data, m.minEntries)
	if err != nil {
		return nil, "", false, err
	}
	newETag := strings.TrimSpace(resp.Header.Get("ETag"))
	m.saveDiskCache(data, newETag)
	return idx, newETag, false, nil
}

// fribbRecord mirrors the flexible JSON schema of Fribb/anime-lists
// anime-list-mini.json, where themoviedb_id and imdb_id vary in shape across
// TV and movie entries (e.g. {"tv": 19849}, {"movie": [128]}, or scalar values).
type fribbRecord struct {
	Type         string          `json:"type"`
	AniListID    int             `json:"anilist_id"`
	MALID        int             `json:"mal_id"`
	TVDBID       json.RawMessage `json:"tvdb_id"`
	TheMovieDBID json.RawMessage `json:"themoviedb_id"`
	IMDbID       json.RawMessage `json:"imdb_id"`
	Season       *struct {
		TVDB *int `json:"tvdb"`
		TMDB *int `json:"tmdb"`
	} `json:"season"`
}

func parseFribbMapping(data []byte, minEntries int) (*mappingIndex, error) {
	var records []fribbRecord
	if err := json.Unmarshal(data, &records); err != nil {
		return nil, fmt.Errorf("decode mapping JSON: %w", err)
	}
	if minEntries > 0 && len(records) < minEntries {
		return nil, fmt.Errorf("mapping file has only %d entries (need at least %d)", len(records), minEntries)
	}

	idx := &mappingIndex{
		byTVDB:      make(map[string][]MappedEntry, 4500),
		byTMDBTV:    make(map[string][]MappedEntry, 4500),
		byTMDBMovie: make(map[string][]MappedEntry, 1600),
		byIMDb:      make(map[string][]MappedEntry, 6500),
		entryCount:  len(records),
	}

	for _, rec := range records {
		if rec.AniListID <= 0 && rec.MALID <= 0 {
			continue
		}
		entry := MappedEntry{
			Type:      parseAnimeMediaType(rec.Type),
			AniListID: rec.AniListID,
			MALID:     rec.MALID,
		}
		if rec.Season != nil {
			if rec.Season.TVDB != nil {
				entry.tvdbSeason = *rec.Season.TVDB
				entry.hasTVDBSeason = true
			}
			if rec.Season.TMDB != nil {
				entry.tmdbSeason = *rec.Season.TMDB
				entry.hasTMDBSeason = true
			}
		}

		for _, id := range parseFlexibleIDs(rec.TVDBID) {
			if norm := normalizeNumericID(id); norm != "" {
				idx.byTVDB[norm] = append(idx.byTVDB[norm], entry)
			}
		}

		tvIDs, movieIDs := parseTMDBField(rec.TheMovieDBID, entry.Type)
		for _, id := range tvIDs {
			idx.byTMDBTV[id] = append(idx.byTMDBTV[id], entry)
		}
		for _, id := range movieIDs {
			idx.byTMDBMovie[id] = append(idx.byTMDBMovie[id], entry)
		}

		for _, id := range parseFlexibleIDs(rec.IMDbID) {
			if norm := normalizeIMDbID(id); norm != "" {
				idx.byIMDb[norm] = append(idx.byIMDb[norm], entry)
			}
		}
	}

	return idx, nil
}

func parseTMDBField(raw json.RawMessage, entryType animeMediaType) (tvIDs []string, movieIDs []string) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}
	if strings.HasPrefix(trimmed, "{") {
		var obj struct {
			TV    json.RawMessage `json:"tv"`
			Movie json.RawMessage `json:"movie"`
		}
		if err := json.Unmarshal(raw, &obj); err != nil {
			return nil, nil
		}
		for _, id := range parseFlexibleIDs(obj.TV) {
			if norm := normalizeNumericID(id); norm != "" {
				tvIDs = append(tvIDs, norm)
			}
		}
		for _, id := range parseFlexibleIDs(obj.Movie) {
			if norm := normalizeNumericID(id); norm != "" {
				movieIDs = append(movieIDs, norm)
			}
		}
		return tvIDs, movieIDs
	}

	for _, id := range parseFlexibleIDs(raw) {
		norm := normalizeNumericID(id)
		if norm == "" {
			continue
		}
		if entryType.isMovie() {
			movieIDs = append(movieIDs, norm)
		} else {
			tvIDs = append(tvIDs, norm)
		}
	}
	return tvIDs, movieIDs
}

func parseFlexibleIDs(raw json.RawMessage) []string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	switch trimmed[0] {
	case '[':
		var list []json.RawMessage
		if err := json.Unmarshal(raw, &list); err != nil {
			return nil
		}
		out := make([]string, 0, len(list))
		for _, elem := range list {
			out = append(out, parseFlexibleIDs(elem)...)
		}
		return out
	case '"':
		var s string
		if err := json.Unmarshal(raw, &s); err != nil || strings.TrimSpace(s) == "" {
			return nil
		}
		return []string{strings.TrimSpace(s)}
	default:
		var n int64
		if err := json.Unmarshal(raw, &n); err == nil && n > 0 {
			return []string{strconv.FormatInt(n, 10)}
		}
		return nil
	}
}

func normalizeNumericID(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 {
		return ""
	}
	return strconv.FormatInt(n, 10)
}

func normalizeIMDbID(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if !strings.HasPrefix(s, "tt") || len(s) < 4 {
		return ""
	}
	for _, r := range s[2:] {
		if r < '0' || r > '9' {
			return ""
		}
	}
	return s
}
