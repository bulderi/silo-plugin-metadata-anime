package provider

import (
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// A mapping key is the ID namespace in the top four bits and the numeric ID
// below. Zero is never a valid key.
const (
	keyTVDB uint64 = (iota + 1) << 60
	keyTMDBTV
	keyTMDBMovie
	keyIMDb

	maxKeyID = 1<<60 - 1
)

func numericKey(namespace uint64, raw string) uint64 {
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || n <= 0 || n > maxKeyID {
		return 0
	}
	return namespace | uint64(n)
}

func imdbKey(raw string) uint64 {
	s := strings.TrimSpace(raw)
	if len(s) < 4 || !strings.EqualFold(s[:2], "tt") || s[2] < '0' || s[2] > '9' {
		return 0
	}
	// The leading 1 keeps IDs apart that differ only in leading zeros.
	return numericKey(keyIMDb, "1"+s[2:])
}

// mappingIndex holds the ID map as fixed-size records sorted by key. Lookups
// and the disk cache use the same bytes, so a restarted plugin has nothing to
// parse.
type mappingIndex struct {
	etag       string
	entryCount int // entries in the upstream dataset
	records    []byte
}

// A record is key(8) AniList ID(4) MAL ID(4) TVDB season(2) TMDB season(2)
// type(1), big-endian. Seasons are stored plus one; zero means unknown.
const mappingRecordSize = 21

type mappingRecord [mappingRecordSize]byte

func newMappingRecord(e MappedEntry) (r mappingRecord) {
	binary.BigEndian.PutUint32(r[8:], packID(e.AniListID))
	binary.BigEndian.PutUint32(r[12:], packID(e.MALID))
	binary.BigEndian.PutUint16(r[16:], packSeason(e.tvdbSeason))
	binary.BigEndian.PutUint16(r[18:], packSeason(e.tmdbSeason))
	r[20] = byte(e.Type)
	return r
}

func packID(id int) uint32 {
	if id < 0 || uint64(id) > math.MaxUint32 {
		return 0
	}
	return uint32(id)
}

func packSeason(s optionalSeason) uint16 {
	if !s.ok || s.num < 0 || s.num >= math.MaxUint16 {
		return 0
	}
	return uint16(s.num + 1)
}

func unpackSeason(n uint16) optionalSeason {
	if n == 0 {
		return optionalSeason{}
	}
	return optionalSeason{num: int(n) - 1, ok: true}
}

// find returns the entries for key in upstream order, up to mappingMaxPerID.
func (x *mappingIndex) find(key uint64) []MappedEntry {
	if key == 0 {
		return nil
	}
	lo, hi := 0, len(x.records)/mappingRecordSize
	for lo < hi {
		mid := (lo + hi) / 2
		if binary.BigEndian.Uint64(x.records[mid*mappingRecordSize:]) < key {
			lo = mid + 1
		} else {
			hi = mid
		}
	}

	var out []MappedEntry
	for r := x.records[lo*mappingRecordSize:]; len(r) > 0 && len(out) < mappingMaxPerID && binary.BigEndian.Uint64(r) == key; r = r[mappingRecordSize:] {
		out = append(out, MappedEntry{
			Type:       animeMediaType(r[20]),
			AniListID:  int(binary.BigEndian.Uint32(r[8:])),
			MALID:      int(binary.BigEndian.Uint32(r[12:])),
			tvdbSeason: unpackSeason(binary.BigEndian.Uint16(r[16:])),
			tmdbSeason: unpackSeason(binary.BigEndian.Uint16(r[18:])),
		})
	}
	return out
}

// The cache file is magic(8) checksum(4) entry count(4) ETag length(4) ETag
// records. The checksum covers everything after itself. Change the magic
// whenever the layout or the meaning of a record changes.
const (
	mappingCacheMagic  = "animeix1"
	mappingCacheHeader = 20
)

func (x *mappingIndex) encode() []byte {
	out := make([]byte, mappingCacheHeader, mappingCacheHeader+len(x.etag)+len(x.records))
	copy(out, mappingCacheMagic)
	binary.BigEndian.PutUint32(out[12:], packID(x.entryCount))
	binary.BigEndian.PutUint32(out[16:], packID(len(x.etag)))
	out = append(out, x.etag...)
	out = append(out, x.records...)
	binary.BigEndian.PutUint32(out[8:], crc32.ChecksumIEEE(out[12:]))
	return out
}

func decodeMappingIndex(data []byte) *mappingIndex {
	if len(data) < mappingCacheHeader || string(data[:8]) != mappingCacheMagic ||
		binary.BigEndian.Uint32(data[8:]) != crc32.ChecksumIEEE(data[12:]) {
		return nil
	}
	rest := data[mappingCacheHeader:]
	etagLen := int(binary.BigEndian.Uint32(data[16:]))
	if etagLen > len(rest) || (len(rest)-etagLen)%mappingRecordSize != 0 {
		return nil
	}
	return &mappingIndex{
		etag:       string(rest[:etagLen]),
		entryCount: int(binary.BigEndian.Uint32(data[12:])),
		records:    rest[etagLen:],
	}
}

// defaultMappingCachePath returns the cache file and whether its directory is
// in a location other local users can write to.
func defaultMappingCachePath() (path string, shared bool) {
	dir, err := os.UserCacheDir()
	if err != nil || strings.TrimSpace(dir) == "" {
		shared = true
		dir = filepath.Join(os.TempDir(), fmt.Sprintf("silo-plugin-metadata-anime-%d", os.Getuid()))
	} else {
		dir = filepath.Join(dir, "silo-plugin-metadata-anime")
	}
	return filepath.Join(dir, "anime-map.bin"), shared
}

// cacheDirTrusted reports whether the cache can be used. In a shared location
// another user may have created the directory first to plant a map.
func (m *IDMapper) cacheDirTrusted() bool {
	if !m.cacheShared {
		return true
	}
	info, err := os.Lstat(filepath.Dir(m.cachePath))
	if err != nil || !info.IsDir() || info.Mode().Perm()&0o022 != 0 {
		return false
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(owner.Uid) == os.Getuid()
}

// currentIndex returns the loaded index, if any, and whether it can be used
// without asking upstream first.
func (m *IDMapper) currentIndex(now time.Time) (idx *mappingIndex, usable bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.idx, m.idx != nil &&
		(now.Sub(m.loadedAt) < mappingRefreshInterval || now.Sub(m.lastAttempt) < mappingRetryBackoff)
}

func (m *IDMapper) setIndex(idx *mappingIndex, loadedAt time.Time) {
	m.mu.Lock()
	m.idx, m.loadedAt = idx, loadedAt
	m.mu.Unlock()
}

func (m *IDMapper) ensureIndex(ctx context.Context) (*mappingIndex, error) {
	if idx, ok := m.currentIndex(m.now()); ok {
		return idx, nil
	}

	earlierFailure := m.failure.Load()
	select {
	case m.refreshing <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	inBackground := false
	release := func() { <-m.refreshing }
	defer func() {
		if !inBackground {
			release()
		}
	}()

	now := m.now()
	idx, ok := m.currentIndex(now)
	if ok {
		return idx, nil
	}

	// A download that failed while this caller waited for it answers for both.
	if failure := m.failure.Load(); idx == nil && failure != earlierFailure {
		return nil, *failure
	}

	// On cold start, use the disk cache if it is fresh. Otherwise keep it as a
	// fallback, and its ETag for a conditional request.
	if idx == nil {
		if cached, savedAt := m.loadDiskCache(); cached != nil {
			idx = cached
			m.setIndex(cached, savedAt)
			if now.Sub(savedAt) < mappingRefreshInterval {
				return cached, nil
			}
		}
	}

	m.mu.Lock()
	m.lastAttempt = now
	m.mu.Unlock()

	// An older index answers at once, however long the download takes.
	if idx != nil {
		inBackground = true
		refreshCtx := context.WithoutCancel(ctx)
		go func() {
			defer release()
			if _, err := m.refresh(refreshCtx, idx, now); err != nil {
				log.Printf("anime-metadata: mapping refresh failed (%s); keeping cached index (%d entries)", ErrorText(err), idx.entryCount)
			}
		}()
		return idx, nil
	}

	fresh, err := m.refresh(ctx, nil, now)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		err = fmt.Errorf("%w: fetch anime ID mapping: %s", ErrUnavailable, err.Error())
		m.failure.Store(&err)
		return nil, err
	}
	return fresh, nil
}

// refresh downloads the index unless old is still current, and puts it to use.
func (m *IDMapper) refresh(ctx context.Context, old *mappingIndex, now time.Time) (*mappingIndex, error) {
	fresh, err := m.fetchRemote(ctx, old)
	if err != nil {
		return nil, err
	}
	if fresh == old {
		if m.cacheDirTrusted() {
			_ = os.Chtimes(m.cachePath, now, now) // Restarts within a day skip the request too.
		}
	} else {
		m.saveDiskCache(fresh)
	}
	m.setIndex(fresh, now)
	return fresh, nil
}

// loadDiskCache returns the cached index and when it was last known to be
// current, or nil if there is no usable cache.
func (m *IDMapper) loadDiskCache() (*mappingIndex, time.Time) {
	if !m.cacheDirTrusted() {
		return nil, time.Time{}
	}
	info, err := os.Stat(m.cachePath)
	if err != nil || !info.Mode().IsRegular() || info.Size() > mappingMaxBytes {
		return nil, time.Time{}
	}
	data, err := os.ReadFile(m.cachePath)
	if err != nil {
		return nil, time.Time{}
	}
	idx := decodeMappingIndex(data)
	if idx == nil || len(idx.records)/mappingRecordSize < m.minEntries {
		return nil, time.Time{}
	}
	return idx, info.ModTime()
}

// saveDiskCache replaces the cache file atomically. A failure only costs a
// download after the next restart.
func (m *IDMapper) saveDiskCache(idx *mappingIndex) {
	if m.cachePath == "" {
		return
	}
	dir := filepath.Dir(m.cachePath)
	if err := os.MkdirAll(dir, 0o700); err != nil || !m.cacheDirTrusted() {
		return
	}
	_ = os.Chmod(dir, 0o700) //nolint:gosec // G302: a directory needs the execute bit. Version 0.1.0 created it as 0755.
	tmp, err := os.CreateTemp(dir, ".anime-cache-*.tmp")
	if err != nil {
		return
	}
	_, err = tmp.Write(idx.encode())
	if err = errors.Join(err, tmp.Close()); err == nil {
		err = os.Rename(tmp.Name(), m.cachePath)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return
	}
	// Versions up to 1.1.0 cached the downloaded JSON instead.
	for _, old := range []string{"anime-list-mini.json", "anime-list-mini.json.etag"} {
		_ = os.Remove(filepath.Join(dir, old))
	}
}

// fetchRemote downloads the dataset. It returns current itself when upstream
// reports that nothing has changed.
func (m *IDMapper) fetchRemote(ctx context.Context, current *mappingIndex) (*mappingIndex, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.sourceURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", m.userAgent)
	req.Header.Set("Accept", "application/json")
	if current != nil && current.etag != "" {
		req.Header.Set("If-None-Match", current.etag)
	}

	resp, err := m.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotModified && current != nil {
		return current, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	body := &io.LimitedReader{R: resp.Body, N: mappingMaxBytes + 1}
	idx, err := parseFribbMapping(body, m.minEntries)
	if body.N <= 0 {
		return nil, errors.New("mapping file exceeds size limit")
	}
	if err != nil {
		return nil, err
	}
	idx.etag = strings.TrimSpace(resp.Header.Get("ETag"))
	return idx, nil
}

// fribbRecord mirrors Fribb/anime-lists' anime-list-mini.json. The external
// IDs vary in shape: a number, a string or an array of either, and for TMDB
// also an object such as {"tv": 19849} or {"movie": [128]}.
type fribbRecord struct {
	Type         string   `json:"type"`
	AniListID    int      `json:"anilist_id"`
	MALID        int      `json:"mal_id"`
	TVDBID       fribbIDs `json:"tvdb_id"`
	TheMovieDBID fribbIDs `json:"themoviedb_id"`
	IMDbID       fribbIDs `json:"imdb_id"`
	Season       struct {
		TVDB *int `json:"tvdb"`
		TMDB *int `json:"tmdb"`
	} `json:"season"`
}

type fribbIDs struct{ value any }

// UnmarshalJSON checks the size first, because a long list takes far more
// memory decoded than as text.
func (ids *fribbIDs) UnmarshalJSON(raw []byte) error {
	if len(raw) > mappingMaxIDBytes {
		return errors.New("mapping entry lists too many IDs")
	}
	return json.Unmarshal(raw, &ids.value)
}

func parseFribbMapping(r io.Reader, minEntries int) (*mappingIndex, error) {
	dec := json.NewDecoder(r)
	if tok, err := dec.Token(); err != nil {
		return nil, fmt.Errorf("decode mapping JSON: %w", err)
	} else if tok != json.Delim('[') {
		return nil, errors.New("mapping file is not a JSON array")
	}

	var records []mappingRecord
	count := 0
	for ; dec.More(); count++ {
		var rec fribbRecord
		if err := dec.Decode(&rec); err != nil {
			return nil, fmt.Errorf("decode mapping JSON: %w", err)
		}
		if rec.AniListID <= 0 && rec.MALID <= 0 {
			continue
		}
		entry := MappedEntry{
			Type:       parseAnimeMediaType(rec.Type),
			AniListID:  rec.AniListID,
			MALID:      rec.MALID,
			tvdbSeason: seasonFrom(rec.Season.TVDB),
			tmdbSeason: seasonFrom(rec.Season.TMDB),
		}
		record := newMappingRecord(entry)
		add := func(key uint64) {
			if key != 0 {
				binary.BigEndian.PutUint64(record[:], key)
				records = append(records, record)
			}
		}

		eachID(rec.TVDBID.value, func(id string) { add(numericKey(keyTVDB, id)) })
		eachID(rec.IMDbID.value, func(id string) { add(imdbKey(id)) })
		addTV := func(id string) { add(numericKey(keyTMDBTV, id)) }
		addMovie := func(id string) { add(numericKey(keyTMDBMovie, id)) }
		if byKind, ok := rec.TheMovieDBID.value.(map[string]any); ok {
			eachID(byKind["tv"], addTV)
			eachID(byKind["movie"], addMovie)
		} else if entry.Type == mediaTypeMovie {
			eachID(rec.TheMovieDBID.value, addMovie)
		} else {
			eachID(rec.TheMovieDBID.value, addTV)
		}
		if len(records) > mappingMaxRecords {
			return nil, fmt.Errorf("mapping file has more than %d IDs", mappingMaxRecords)
		}
	}
	if _, err := dec.Token(); err != nil { // the closing bracket
		return nil, fmt.Errorf("decode mapping JSON: %w", err)
	}
	// Counting IDs also catches a complete file whose fields have been renamed.
	if len(records) < minEntries {
		return nil, fmt.Errorf("mapping file has only %d usable IDs (need at least %d)", len(records), minEntries)
	}

	slices.SortStableFunc(records, func(a, b mappingRecord) int {
		return cmp.Compare(binary.BigEndian.Uint64(a[:]), binary.BigEndian.Uint64(b[:]))
	})
	idx := &mappingIndex{entryCount: count, records: make([]byte, 0, len(records)*mappingRecordSize)}
	for _, r := range records {
		idx.records = append(idx.records, r[:]...)
	}
	return idx, nil
}

func seasonFrom(n *int) optionalSeason {
	if n == nil {
		return optionalSeason{}
	}
	return optionalSeason{num: *n, ok: true}
}

// eachID calls add for every ID in a decoded JSON number, string or array.
func eachID(v any, add func(id string)) {
	switch v := v.(type) {
	case float64:
		add(strconv.FormatFloat(v, 'f', -1, 64))
	case string:
		add(v)
	case []any:
		for _, elem := range v {
			eachID(elem, add)
		}
	}
}
