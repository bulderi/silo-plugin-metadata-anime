package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type mappingIndex struct {
	byTVDB      map[string][]MappedEntry
	byTMDBTV    map[string][]MappedEntry
	byTMDBMovie map[string][]MappedEntry
	byIMDb      map[string][]MappedEntry
	entryCount  int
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
		return nil, fmt.Errorf("%w: fetch anime ID mapping: %s", ErrUnavailable, err.Error())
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
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > mappingMaxBytes {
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
		byTVDB:      make(map[string][]MappedEntry, min(len(records), 4500)),
		byTMDBTV:    make(map[string][]MappedEntry, min(len(records), 4500)),
		byTMDBMovie: make(map[string][]MappedEntry, min(len(records), 1600)),
		byIMDb:      make(map[string][]MappedEntry, min(len(records), 6500)),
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
				entry.tvdbSeason = optionalSeason{num: *rec.Season.TVDB, ok: true}
			}
			if rec.Season.TMDB != nil {
				entry.tmdbSeason = optionalSeason{num: *rec.Season.TMDB, ok: true}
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

const maxFlexibleIDDepth = 4

func parseFlexibleIDs(raw json.RawMessage) []string {
	return parseFlexibleIDsDepth(raw, 0)
}

func parseFlexibleIDsDepth(raw json.RawMessage, depth int) []string {
	if depth > maxFlexibleIDDepth {
		return nil
	}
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
			out = append(out, parseFlexibleIDsDepth(elem, depth+1)...)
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
