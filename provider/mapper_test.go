package provider

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"
)

const testFribbJSON = `[
  {
    "type": "TV",
    "anidb_id": 1002,
    "anilist_id": 2002,
    "mal_id": 3002,
    "tvdb_id": 70001,
    "themoviedb_id": {"tv": 80001},
    "imdb_id": ["tt1000001"],
    "season": {"tvdb": 2, "tmdb": 2}
  },
  {
    "type": "SPECIAL",
    "anidb_id": 1000,
    "anilist_id": 2000,
    "mal_id": 3000,
    "tvdb_id": 70001,
    "themoviedb_id": {"tv": 80001},
    "imdb_id": ["tt1000001"],
    "season": {"tvdb": 0, "tmdb": 0}
  },
  {
    "type": "MOVIE",
    "anidb_id": 1099,
    "anilist_id": 2099,
    "mal_id": 3099,
    "tvdb_id": 70001,
    "themoviedb_id": {"tv": 80001},
    "imdb_id": ["tt1000001"],
    "season": {"tvdb": 0, "tmdb": 0}
  },
  {
    "type": "TV",
    "anidb_id": 1001,
    "anilist_id": 2001,
    "mal_id": 3001,
    "tvdb_id": 70001,
    "themoviedb_id": {"tv": 80001},
    "imdb_id": ["tt1000001"],
    "season": {"tvdb": 1, "tmdb": 1}
  },
  {
    "type": "ONA",
    "anidb_id": 1003,
    "anilist_id": 2003,
    "mal_id": 3003,
    "tvdb_id": 70001,
    "themoviedb_id": {"tv": 80001},
    "imdb_id": ["tt1000001"],
    "season": {"tvdb": 3, "tmdb": 3}
  },
  {
    "type": "OVA",
    "anidb_id": 1010,
    "anilist_id": 2010,
    "mal_id": 3010,
    "tvdb_id": 70002,
    "themoviedb_id": {"tv": 80002},
    "imdb_id": "tt1000002",
    "season": {"tvdb": 0, "tmdb": 0}
  },
  {
    "type": "TV",
    "anidb_id": 1020,
    "anilist_id": 2020,
    "mal_id": 3020,
    "themoviedb_id": {"tv": 80020}
  },
  {
    "type": "TV",
    "anidb_id": 1030,
    "anilist_id": 2030,
    "mal_id": 3030,
    "imdb_id": ["tt1000030"]
  },
  {
    "type": "MOVIE",
    "anidb_id": 1100,
    "anilist_id": 2100,
    "mal_id": 3100,
    "themoviedb_id": {"movie": [90100, 90101]},
    "imdb_id": ["tt2000100"]
  },
  {
    "type": "MOVIE",
    "anidb_id": 1102,
    "anilist_id": 2102,
    "mal_id": 3102,
    "themoviedb_id": {"tv": 89999},
    "imdb_id": ["tt2000102"],
    "season": {"tvdb": 0, "tmdb": 0}
  },
  {
    "type": "OVA",
    "anidb_id": 1103,
    "anilist_id": 2103,
    "mal_id": 3103,
    "imdb_id": ["tt2000102"]
  },
  {
    "type": "MOVIE",
    "anidb_id": 1104,
    "anilist_id": 2104,
    "mal_id": 3104,
    "themoviedb_id": 90104
  }
]`

func newTestMapper(t *testing.T, body string, opts ...MapperOption) (*IDMapper, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"v1"`)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)

	baseOpts := []MapperOption{
		WithMappingURL(srv.URL),
		WithMappingHTTPClient(srv.Client()),
		WithMappingCachePath(""),
		WithMappingMinEntries(1),
	}
	baseOpts = append(baseOpts, opts...)
	return NewIDMapper(baseOpts...), &hits
}

func TestIDMapperSeriesLookupAndMultiSeasonSorting(t *testing.T) {
	t.Parallel()
	mapper, hits := newTestMapper(t, testFribbJSON)
	ctx := context.Background()

	// TVDB series with S1, S2, S3 (out of order in JSON) plus S0 special and spin-off MOVIE.
	got, err := mapper.Lookup(ctx, "series", map[string]string{"tvdb": "70001"})
	if err != nil {
		t.Fatalf("Lookup(series tvdb) error = %v", err)
	}
	if want := []int{2001, 2002, 2003}; !reflect.DeepEqual(got.AniListIDs(), want) {
		t.Fatalf("AniListIDs = %v, want %v (must sort by season and filter S0/MOVIE)", got.AniListIDs(), want)
	}
	if got.Primary().AniListID != 2001 || got.Primary().MALID != 3001 {
		t.Fatalf("Primary = %+v, want AniListID 2001 / MALID 3001", got.Primary())
	}
	wantSeasons := map[int]int{2001: 1, 2002: 2, 2003: 3}
	if !reflect.DeepEqual(got.SeasonMap(), wantSeasons) {
		t.Fatalf("SeasonMap = %v, want %v", got.SeasonMap(), wantSeasons)
	}

	// OVA-only series falls back to fallback slice instead of returning empty.
	ovaOnly, err := mapper.Lookup(ctx, "series", map[string]string{"tvdb": "70002"})
	if err != nil {
		t.Fatalf("Lookup(ova-only series) error = %v", err)
	}
	if want := []int{2010}; !reflect.DeepEqual(ovaOnly.AniListIDs(), want) {
		t.Fatalf("ova-only AniListIDs = %v, want %v", ovaOnly.AniListIDs(), want)
	}

	// TMDB TV lookup fallback when TVDB is absent.
	byTMDB, err := mapper.Lookup(ctx, "series", map[string]string{"tmdb": "80020"})
	if err != nil {
		t.Fatalf("Lookup(series tmdb) error = %v", err)
	}
	if want := []int{2020}; !reflect.DeepEqual(byTMDB.AniListIDs(), want) {
		t.Fatalf("byTMDB AniListIDs = %v, want %v", byTMDB.AniListIDs(), want)
	}

	// IMDb series fallback when TVDB and TMDB are absent.
	byIMDb, err := mapper.Lookup(ctx, "series", map[string]string{"imdb": "TT1000030"})
	if err != nil {
		t.Fatalf("Lookup(series imdb) error = %v", err)
	}
	if want := []int{2030}; !reflect.DeepEqual(byIMDb.AniListIDs(), want) {
		t.Fatalf("byIMDb AniListIDs = %v, want %v", byIMDb.AniListIDs(), want)
	}

	// All four lookups must share the single in-memory index fetch.
	if gotHits := hits.Load(); gotHits != 1 {
		t.Fatalf("mapping HTTP hits = %d, want 1", gotHits)
	}
}

func TestIDMapperMovieLookupAndIMDbFallback(t *testing.T) {
	t.Parallel()
	mapper, _ := newTestMapper(t, testFribbJSON)
	ctx := context.Background()

	// Movie via themoviedb_id.movie array (matches second element too).
	got, err := mapper.Lookup(ctx, "movie", map[string]string{"tmdb": "90101"})
	if err != nil {
		t.Fatalf("Lookup(movie tmdb array) error = %v", err)
	}
	if want := []int{2100}; !reflect.DeepEqual(got.AniListIDs(), want) {
		t.Fatalf("movie AniListIDs = %v, want %v", got.AniListIDs(), want)
	}

	// Movie via scalar themoviedb_id.
	scalar, err := mapper.Lookup(ctx, "movie", map[string]string{"tmdb": "90104"})
	if err != nil {
		t.Fatalf("Lookup(movie tmdb scalar) error = %v", err)
	}
	if want := []int{2104}; !reflect.DeepEqual(scalar.AniListIDs(), want) {
		t.Fatalf("scalar movie AniListIDs = %v, want %v", scalar.AniListIDs(), want)
	}

	// Movie missing themoviedb_id.movie (only has tv ID in Fribb) falls back to IMDb and prefers MOVIE over OVA.
	fallback, err := mapper.Lookup(ctx, "movie", map[string]string{"tmdb": "999999", "imdb": "tt2000102"})
	if err != nil {
		t.Fatalf("Lookup(movie imdb fallback) error = %v", err)
	}
	if want := []int{2102}; !reflect.DeepEqual(fallback.AniListIDs(), want) {
		t.Fatalf("imdb fallback AniListIDs = %v, want %v (want MOVIE preferred over OVA)", fallback.AniListIDs(), want)
	}
}

func TestIDMapperNonAnimeFastMissWithoutExtraNetworkCalls(t *testing.T) {
	t.Parallel()
	mapper, hits := newTestMapper(t, testFribbJSON)
	ctx := context.Background()

	for _, req := range []struct {
		contentType contentKind
		ids         map[string]string
	}{
		{"movie", map[string]string{"tmdb": "578", "imdb": "tt0073195"}},
		{"series", map[string]string{"tvdb": "81189", "tmdb": "1396", "imdb": "tt0903747"}},
		{"movie", map[string]string{"tvdb": "70001"}}, // TVDB ID does not match movies
		{"series", map[string]string{}},
		{"book", map[string]string{"tvdb": "70001"}},
	} {
		got, err := mapper.Lookup(ctx, req.contentType, req.ids)
		if err != nil {
			t.Fatalf("Lookup(%s, %v) error = %v", req.contentType, req.ids, err)
		}
		if len(got.Entries) != 0 {
			t.Fatalf("Lookup(%s, %v) = %+v, want empty", req.contentType, req.ids, got.Entries)
		}
	}

	if gotHits := hits.Load(); gotHits != 1 {
		t.Fatalf("mapping HTTP hits = %d, want 1 (single initial fetch)", gotHits)
	}
}

func TestIDMapperETag304Refresh(t *testing.T) {
	t.Parallel()
	var (
		hits        atomic.Int32
		sawIfNone   atomic.Bool
		currentTime = time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	)
	now := func() time.Time { return currentTime }

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("If-None-Match") == `"etag-abc"` {
			sawIfNone.Store(true)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"etag-abc"`)
		_, _ = w.Write([]byte(testFribbJSON))
	}))
	defer srv.Close()

	mapper := NewIDMapper(
		WithMappingURL(srv.URL),
		WithMappingHTTPClient(srv.Client()),
		WithMappingCachePath(""),
		WithMappingMinEntries(1),
		WithMappingClock(now),
	)

	ctx := context.Background()
	res, err := mapper.Lookup(ctx, "series", map[string]string{"tvdb": "70001"})
	if err != nil || len(res.Entries) != 3 {
		t.Fatalf("initial Lookup = (%+v, %v), want 3 entries", res, err)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1", hits.Load())
	}

	// Within 24h TTL: no refresh.
	currentTime = currentTime.Add(12 * time.Hour)
	if _, err := mapper.Lookup(ctx, "series", map[string]string{"tvdb": "70001"}); err != nil {
		t.Fatalf("mid-TTL Lookup error = %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits after 12h = %d, want 1", hits.Load())
	}

	// Past 24h TTL: sends If-None-Match and handles 304 Not Modified.
	currentTime = currentTime.Add(13 * time.Hour)
	res, err = mapper.Lookup(ctx, "series", map[string]string{"tvdb": "70001"})
	if err != nil || len(res.Entries) != 3 {
		t.Fatalf("post-304 Lookup = (%+v, %v), want 3 cached entries", res, err)
	}
	if !sawIfNone.Load() {
		t.Fatal("expected If-None-Match header on refresh")
	}
	if hits.Load() != 2 {
		t.Fatalf("hits after 25h = %d, want 2", hits.Load())
	}

	// Subsequent call shortly after 304 must not re-hit remote.
	currentTime = currentTime.Add(1 * time.Hour)
	if _, err := mapper.Lookup(ctx, "series", map[string]string{"tvdb": "70001"}); err != nil {
		t.Fatalf("post-304 cached Lookup error = %v", err)
	}
	if hits.Load() != 2 {
		t.Fatalf("hits after 304 cooldown = %d, want 2", hits.Load())
	}
}

func TestIDMapperDiskCacheLoadAndStaleFallback(t *testing.T) {
	t.Parallel()
	cachePath := filepath.Join(t.TempDir(), "anime-map.bin")
	ctx := context.Background()

	// Step 1: cold fetch populates the disk cache.
	mapper1, hits1 := newTestMapper(t, testFribbJSON, WithMappingCachePath(cachePath))
	if res, err := mapper1.Lookup(ctx, "movie", map[string]string{"tmdb": "90100"}); err != nil || res.Primary().AniListID != 2100 {
		t.Fatalf("mapper1 Lookup = (%+v, %v), want AniListID 2100", res, err)
	}
	if hits1.Load() != 1 {
		t.Fatalf("mapper1 hits = %d, want 1", hits1.Load())
	}
	if _, err := os.Stat(cachePath); err != nil {
		t.Fatalf("expected disk cache file at %s: %v", cachePath, err)
	}

	// Step 2: a second mapper with a failing remote loads cleanly from the fresh disk cache without hitting the network.
	var failHits atomic.Int32
	failingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		failHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer failingSrv.Close()

	mapper2 := NewIDMapper(
		WithMappingURL(failingSrv.URL),
		WithMappingHTTPClient(failingSrv.Client()),
		WithMappingCachePath(cachePath),
		WithMappingMinEntries(1),
	)
	res, err := mapper2.Lookup(ctx, "movie", map[string]string{"tmdb": "90100"})
	if err != nil || res.Primary().AniListID != 2100 {
		t.Fatalf("mapper2 Lookup from fresh disk cache = (%+v, %v), want AniListID 2100", res, err)
	}
	if failHits.Load() != 0 {
		t.Fatalf("fresh disk cache hit remote %d time(s), want 0", failHits.Load())
	}

	// Step 3: age the disk cache past 24h; mapper attempts refresh, fails, and keeps serving cached data.
	staleTime := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(cachePath, staleTime, staleTime); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}
	mapper3 := NewIDMapper(
		WithMappingURL(failingSrv.URL),
		WithMappingHTTPClient(failingSrv.Client()),
		WithMappingCachePath(cachePath),
		WithMappingMinEntries(1),
	)
	res, err = mapper3.Lookup(ctx, "movie", map[string]string{"tmdb": "90100"})
	if err != nil || res.Primary().AniListID != 2100 {
		t.Fatalf("mapper3 Lookup with stale fallback = (%+v, %v), want AniListID 2100", res, err)
	}
	if failHits.Load() != 1 {
		t.Fatalf("stale disk cache refresh hits = %d, want 1", failHits.Load())
	}
}

func TestIDMapperPersistsETagAcrossRestartsAndTouchesOn304(t *testing.T) {
	t.Parallel()
	cachePath := filepath.Join(t.TempDir(), "anime-map.bin")
	ctx := context.Background()

	var (
		hits      atomic.Int32
		sawETag   atomic.Bool
		return304 atomic.Bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if return304.Load() && r.Header.Get("If-None-Match") == `"persisted-v1"` {
			sawETag.Store(true)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"persisted-v1"`)
		_, _ = w.Write([]byte(testFribbJSON))
	}))
	defer srv.Close()

	// Cold fetch writes the index together with its ETag.
	m1 := NewIDMapper(
		WithMappingURL(srv.URL),
		WithMappingHTTPClient(srv.Client()),
		WithMappingCachePath(cachePath),
		WithMappingMinEntries(1),
	)
	if _, err := m1.Lookup(ctx, "movie", map[string]string{"tmdb": "90100"}); err != nil {
		t.Fatalf("m1 Lookup error = %v", err)
	}

	// Simulate plugin restart after >24h: new mapper loads persisted ETag and gets 304.
	stale := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(cachePath, stale, stale); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}
	return304.Store(true)
	m2 := NewIDMapper(
		WithMappingURL(srv.URL),
		WithMappingHTTPClient(srv.Client()),
		WithMappingCachePath(cachePath),
		WithMappingMinEntries(1),
	)
	if res, err := m2.Lookup(ctx, "movie", map[string]string{"tmdb": "90100"}); err != nil || res.Primary().AniListID != 2100 {
		t.Fatalf("m2 Lookup after restart = (%+v, %v)", res, err)
	}
	if !sawETag.Load() {
		t.Fatal("expected restarted mapper to send persisted ETag in If-None-Match")
	}

	// Because 304 touched mtime, a third restart within 24h needs 0 network calls.
	m3 := NewIDMapper(
		WithMappingURL(srv.URL),
		WithMappingHTTPClient(srv.Client()),
		WithMappingCachePath(cachePath),
		WithMappingMinEntries(1),
	)
	if res, err := m3.Lookup(ctx, "movie", map[string]string{"tmdb": "90100"}); err != nil || res.Primary().AniListID != 2100 {
		t.Fatalf("m3 Lookup = (%+v, %v)", res, err)
	}
	if hits.Load() != 2 {
		t.Fatalf("hits after 304 touch + restart = %d, want 2", hits.Load())
	}
}

func TestIDMapperReplacesUnusableDiskCache(t *testing.T) {
	t.Parallel()
	valid := (&mappingIndex{etag: `"v1"`, entryCount: 1, records: make([]byte, mappingRecordSize)}).encode()
	flipped := bytes.Clone(valid)
	flipped[len(flipped)-1] ^= 1
	for name, cached := range map[string][]byte{
		"empty":        {},
		"1.1.0 format": []byte(testFribbJSON),
		"truncated":    valid[:len(valid)-1],
		"flipped bit":  flipped,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			cachePath := filepath.Join(dir, "anime-map.bin")
			legacy := filepath.Join(dir, "anime-list-mini.json")
			for _, path := range []string{cachePath, legacy, legacy + ".etag"} {
				if err := os.WriteFile(path, cached, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			for restart, wantHits := range []int32{1, 0} {
				mapper, hits := newTestMapper(t, testFribbJSON, WithMappingCachePath(cachePath))
				res, err := mapper.Lookup(t.Context(), "movie", map[string]string{"tmdb": "90100"})
				if err != nil || res.Primary().AniListID != 2100 || hits.Load() != wantHits {
					t.Fatalf("start %d: got %+v, %v after %d downloads, want %d", restart, res, err, hits.Load(), wantHits)
				}
			}
			if files, err := os.ReadDir(dir); err != nil || len(files) != 1 {
				t.Fatalf("cache directory holds %v, %v; want only the index", files, err)
			}
		})
	}
}

func TestIDMapperTMDBSeasonsAndZeroAniListIDTieBreakAndLongSeries(t *testing.T) {
	t.Parallel()

	// Verify TMDB-only season sorting & S0 filtering, AniListID==0 sorted after valid IDs,
	// and >12 seasons preserved (up to 50).
	body := `[
		{"type":"TV","anilist_id":5002,"mal_id":6002,"themoviedb_id":{"tv":88001},"season":{"tmdb":2}},
		{"type":"SPECIAL","anilist_id":5000,"mal_id":6000,"themoviedb_id":{"tv":88001},"season":{"tmdb":0}},
		{"type":"TV","anilist_id":5001,"mal_id":6001,"themoviedb_id":{"tv":88001},"season":{"tmdb":1}},
		{"type":"MOVIE","anilist_id":0,"mal_id":7001,"themoviedb_id":{"movie":[99001]}},
		{"type":"MOVIE","anilist_id":7100,"mal_id":7002,"themoviedb_id":{"movie":[99001]}},
		{"type":"TV","anilist_id":8001,"mal_id":9001,"tvdb_id":77777,"season":{"tvdb":1}},
		{"type":"TV","anilist_id":8002,"mal_id":9002,"tvdb_id":77777,"season":{"tvdb":2}},
		{"type":"TV","anilist_id":8003,"mal_id":9003,"tvdb_id":77777,"season":{"tvdb":3}},
		{"type":"TV","anilist_id":8004,"mal_id":9004,"tvdb_id":77777,"season":{"tvdb":4}},
		{"type":"TV","anilist_id":8005,"mal_id":9005,"tvdb_id":77777,"season":{"tvdb":5}},
		{"type":"TV","anilist_id":8006,"mal_id":9006,"tvdb_id":77777,"season":{"tvdb":6}},
		{"type":"TV","anilist_id":8007,"mal_id":9007,"tvdb_id":77777,"season":{"tvdb":7}},
		{"type":"TV","anilist_id":8008,"mal_id":9008,"tvdb_id":77777,"season":{"tvdb":8}},
		{"type":"TV","anilist_id":8009,"mal_id":9009,"tvdb_id":77777,"season":{"tvdb":9}},
		{"type":"TV","anilist_id":8010,"mal_id":9010,"tvdb_id":77777,"season":{"tvdb":10}},
		{"type":"TV","anilist_id":8011,"mal_id":9011,"tvdb_id":77777,"season":{"tvdb":11}},
		{"type":"TV","anilist_id":8012,"mal_id":9012,"tvdb_id":77777,"season":{"tvdb":12}},
		{"type":"TV","anilist_id":8013,"mal_id":9013,"tvdb_id":77777,"season":{"tvdb":13}},
		{"type":"TV","anilist_id":8014,"mal_id":9014,"tvdb_id":77777,"season":{"tvdb":14}}
	]`
	mapper, _ := newTestMapper(t, body)
	ctx := context.Background()

	// TMDB-only series uses season.tmdb for sorting, S0 filtering, and SeasonMap.
	tmdbSeries, err := mapper.Lookup(ctx, "series", map[string]string{"tmdb": "88001"})
	if err != nil {
		t.Fatalf("Lookup(tmdb series) error = %v", err)
	}
	if want := []int{5001, 5002}; !reflect.DeepEqual(tmdbSeries.AniListIDs(), want) {
		t.Fatalf("tmdbSeries AniListIDs = %v, want %v", tmdbSeries.AniListIDs(), want)
	}
	if want := map[int]int{5001: 1, 5002: 2}; !reflect.DeepEqual(tmdbSeries.SeasonMap(), want) {
		t.Fatalf("tmdbSeries SeasonMap = %v, want %v", tmdbSeries.SeasonMap(), want)
	}

	// Movie with both AniListID==0 (MAL-only) and valid AniListID==7100 must prefer 7100.
	movie, err := mapper.Lookup(ctx, "movie", map[string]string{"tmdb": "99001"})
	if err != nil {
		t.Fatalf("Lookup(movie tiebreak) error = %v", err)
	}
	if movie.Primary().AniListID != 7100 {
		t.Fatalf("movie primary = %+v, want AniListID 7100 ahead of AniListID 0", movie.Primary())
	}

	// Long series with 14 seasons must not be truncated at 12.
	longSeries, err := mapper.Lookup(ctx, "series", map[string]string{"tvdb": "77777"})
	if err != nil {
		t.Fatalf("Lookup(long series) error = %v", err)
	}
	if len(longSeries.Entries) != 14 {
		t.Fatalf("longSeries len = %d, want 14", len(longSeries.Entries))
	}
}

func TestIDMapperBlocksCrossOriginRedirect(t *testing.T) {
	t.Parallel()

	var evilHits atomic.Int32
	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilHits.Add(1)
		_, _ = w.Write([]byte(testFribbJSON))
	}))
	defer evilSrv.Close()

	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evilSrv.URL, http.StatusFound)
	}))
	defer redirSrv.Close()

	mapper := NewIDMapper(
		WithMappingURL(redirSrv.URL),
		WithMappingCachePath(""),
		WithMappingMinEntries(1),
	)
	_, err := mapper.Lookup(context.Background(), "movie", map[string]string{"tmdb": "90100"})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Lookup on cross-origin redirect error = %v, want ErrUnavailable", err)
	}
	if evilHits.Load() != 0 {
		t.Fatalf("cross-origin redirect target received %d request(s), want 0", evilHits.Load())
	}
}

func TestIDMapperRejectsTruncatedFileOnColdStart(t *testing.T) {
	t.Parallel()
	mapper, _ := newTestMapper(t, `[{"type":"TV","anilist_id":1,"tvdb_id":1}]`, WithMappingMinEntries(100))

	_, err := mapper.Lookup(context.Background(), "series", map[string]string{"tvdb": "1"})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Lookup on truncated file error = %v, want ErrUnavailable", err)
	}
}
