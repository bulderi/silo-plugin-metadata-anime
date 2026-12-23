package provider

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// allocated returns how many bytes fn allocates. Callers must not be parallel.
func allocated(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

func TestAniListIgnoresMediaBeyondOneBatch(t *testing.T) {
	const extra = 300_000
	body := []byte(`{"data":{"Page":{"media":[{"id":1}` + strings.Repeat(`,{}`, extra) + `]}}}`)
	used := allocated(func() {
		media, _, err := decodeAniListBatchResponse(body)
		if err != nil || media[1] == nil {
			t.Fatalf("decode = %v, %v; want the first entry", media, err)
		}
	})
	if limit := uint64(8 << 20); used > limit {
		t.Fatalf("decoding %d bytes allocated %d bytes, want at most %d", len(body), used, limit)
	}
}

func TestMappingRejectsExcessiveIDs(t *testing.T) {
	for name, tc := range map[string]struct {
		body  string
		limit uint64
	}{
		"one entry": {
			`[{"anilist_id":1,"tvdb_id":[1` + strings.Repeat(`,1`, 1_000_000) + `]}]`, 16 << 20,
		},
		"many entries": {
			`[{}` + strings.Repeat(`,{"anilist_id":1,"tvdb_id":[1`+strings.Repeat(`,1`, 1_999)+`]}`, 600) + `]`, 512 << 20,
		},
	} {
		used := allocated(func() {
			if _, err := parseFribbMapping(strings.NewReader(tc.body), 1); err == nil {
				t.Errorf("%s: accepted a mapping with more than a million IDs", name)
			}
		})
		if used > tc.limit {
			t.Errorf("%s: allocated %d bytes for a %d byte mapping, want at most %d", name, used, len(tc.body), tc.limit)
		}
	}
}

func TestLookupBoundsEntriesPerID(t *testing.T) {
	const entries = 20_000
	var body strings.Builder
	body.WriteString(`[{"type":"TV","anilist_id":1,"tvdb_id":70001}`)
	for id := 2; id <= entries; id++ {
		fmt.Fprintf(&body, `,{"type":"TV","anilist_id":%d,"tvdb_id":70001}`, id)
	}
	body.WriteString(`]`)
	idx, err := parseFribbMapping(strings.NewReader(body.String()), 1)
	if err != nil {
		t.Fatal(err)
	}
	// Sorting out duplicates compares every pair, so the entries must be few.
	if got := len(idx.find(numericKey(keyTVDB, "70001"))); got > 1000 {
		t.Fatalf("one ID resolved to %d entries, want at most 1000", got)
	}
	if got := lookupSeries(idx, map[string]string{"tvdb": "70001"}); got.Primary().AniListID != 1 || len(got.Entries) != maxSeriesEntries {
		t.Fatalf("lookup = %d entries, primary %+v", len(got.Entries), got.Primary())
	}
}

func TestMappingWithoutUsableIDsKeepsPreviousCache(t *testing.T) {
	t.Parallel()
	entries := func(idField string) string {
		var body strings.Builder
		for id := 1; id <= 100; id++ {
			fmt.Fprintf(&body, `,{"type":"TV",%q:%d,"tvdb_id":%d}`, idField, id, id)
		}
		return "[" + body.String()[1:] + "]"
	}
	now := time.Now()
	cachePath := filepath.Join(t.TempDir(), "anime-map.bin")
	start := func(body string) *IDMapper {
		mapper, _ := newTestMapper(t, body, WithMappingCachePath(cachePath), WithMappingMinEntries(100),
			WithMappingClock(func() time.Time { return now }))
		return mapper
	}
	ids := map[string]string{"tvdb": "7"}
	if res, err := start(entries("anilist_id")).Lookup(t.Context(), "series", ids); err != nil || res.Primary().AniListID != 7 {
		t.Fatalf("first lookup = %+v, %v", res, err)
	}

	now = now.Add(2 * mappingRefreshInterval)
	for _, attempt := range []string{"refresh", "restart"} {
		res, err := start(entries("renamed_id")).Lookup(t.Context(), "series", ids)
		if err != nil || res.Primary().AniListID != 7 {
			t.Fatalf("%s with a mapping that lacks usable IDs = %+v, %v; want the previous index", attempt, res, err)
		}
	}

	// An index without usable IDs that is already cached must be replaced.
	if err := os.WriteFile(cachePath, (&mappingIndex{etag: `"v1"`, entryCount: 40_000}).encode(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(cachePath, now, now); err != nil {
		t.Fatal(err)
	}
	if res, err := start(entries("anilist_id")).Lookup(t.Context(), "series", ids); err != nil || res.Primary().AniListID != 7 {
		t.Fatalf("lookup with an empty cached index = %+v, %v", res, err)
	}
}

// Without a home directory the cache moves to the shared temporary directory,
// where another local user can create the plugin's directory first.
func TestTempCacheIgnoresDirectoryOthersControl(t *testing.T) {
	planted := func(t *testing.T, dir string) {
		t.Helper()
		record := newMappingRecord(MappedEntry{Type: mediaTypeTV, AniListID: 666})
		key := numericKey(keyTVDB, "70001")
		for i := range 8 {
			record[i] = byte(key >> (56 - 8*i))
		}
		data := (&mappingIndex{entryCount: 1, records: record[:]}).encode()
		if err := os.WriteFile(filepath.Join(dir, "anime-map.bin"), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	withDefaultCache := func(m *IDMapper) { m.cachePath, m.cacheShared = defaultMappingCachePath() }
	for name, prepare := range map[string]func(t *testing.T, dir string){
		"symlink": func(t *testing.T, dir string) {
			target := t.TempDir()
			planted(t, target)
			if err := os.Symlink(target, dir); err != nil {
				t.Fatal(err)
			}
		},
		"writable by others": func(t *testing.T, dir string) {
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(dir, 0o777); err != nil {
				t.Fatal(err)
			}
			planted(t, dir)
		},
		"owned by another user": func(t *testing.T, dir string) {
			if os.Getuid() != 0 {
				t.Skip("changing the owner needs root")
			}
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			planted(t, dir)
			if err := os.Chown(dir, 12345, 12345); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", "")
			t.Setenv("XDG_CACHE_HOME", "")
			t.Setenv("TMPDIR", t.TempDir())
			dir := filepath.Dir(newIDMapper("test", nil).cachePath)
			prepare(t, dir)
			planted, err := os.ReadFile(filepath.Join(dir, "anime-map.bin"))
			if err != nil {
				t.Fatal(err)
			}

			mapper, _ := newTestMapper(t, testFribbJSON, withDefaultCache)
			res, err := mapper.Lookup(t.Context(), "series", map[string]string{"tvdb": "70001"})
			if err != nil || res.Primary().AniListID != 2001 {
				t.Fatalf("lookup = %+v, %v; want the downloaded mapping", res, err)
			}
			if got, err := os.ReadFile(filepath.Join(dir, "anime-map.bin")); err != nil || !bytes.Equal(got, planted) {
				t.Fatalf("the plugin wrote to a directory others control (%v)", err)
			}
		})
	}

	t.Run("private directory is reused", func(t *testing.T) {
		t.Setenv("HOME", "")
		t.Setenv("XDG_CACHE_HOME", "")
		t.Setenv("TMPDIR", t.TempDir())
		for start, wantHits := range []int32{1, 0} {
			mapper, hits := newTestMapper(t, testFribbJSON, withDefaultCache)
			if _, err := mapper.Lookup(t.Context(), "series", map[string]string{"tvdb": "70001"}); err != nil || hits.Load() != wantHits {
				t.Fatalf("start %d: %v after %d downloads, want %d", start, err, hits.Load(), wantHits)
			}
		}
	})
}

func TestCacheDirectoryBecomesPrivate(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "cache")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	mapper, _ := newTestMapper(t, testFribbJSON, WithMappingCachePath(filepath.Join(dir, "anime-map.bin")))
	if _, err := mapper.Lookup(t.Context(), "movie", map[string]string{"tmdb": "90100"}); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("cache directory mode = %v, %v; want 0700", info.Mode(), err)
	}
}

func TestTrailerKeysCannotAlterTheVideoURL(t *testing.T) {
	t.Parallel()
	for key, valid := range map[string]bool{
		"dQw4w9WgXcQ": true, "LHtdKWJdif4\t": true, "x8-_abc": true,
		"../redirect?q=https://evil.example": false, "abc&list=PL1": false, "abc?autoplay=1": false,
		"abc#t": false, "a/b": false, `"><script>`: false, "%2e%2e": false, strings.Repeat("a", 200): false,
	} {
		media := &AniListMedia{ID: 1, Trailer: &AniListTrailer{ID: key, Site: "youtube"}}
		mal := &MALMedia{ID: 2, TrailerYouTube: strings.TrimSpace(key)}
		fallback := &MALMedia{ID: 2, TrailerYouTube: "fallback"}
		if got := collectVideos(media, []*AniListMedia{media}, nil); (len(got) == 1) != valid {
			t.Errorf("AniList trailer %q gave %+v, want accepted = %v", key, got, valid)
		}
		if got := collectVideos(nil, nil, mal); (len(got) == 1) != valid {
			t.Errorf("MAL trailer %q gave %+v, want accepted = %v", key, got, valid)
		}
		if got := collectVideos(media, []*AniListMedia{media}, fallback); len(got) != 1 || (got[0].SiteKey == "fallback") == valid {
			t.Errorf("trailer %q with a MAL fallback gave %+v", key, got)
		}
	}
}

func TestUpstreamCannotFloodLogsAndErrors(t *testing.T) {
	huge := strings.Repeat("1", 1<<16)
	for name, body := range map[string]string{
		"GraphQL message": `{"errors":[{"status":500,"message":"` + huge + `"}]}`,
		"JSON number":     `{"data":{"Page":{"media":[{"id":` + huge + `}]}}}`,
	} {
		client := testAniList(WithAniListBatchWindow(time.Millisecond))
		client.httpClient.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
			return respond(http.StatusOK, body), nil
		})
		_, err := client.FetchMany(t.Context(), []int{1})
		if err == nil {
			t.Fatalf("%s: no error", name)
		}
		if got := len(ErrorText(err)); got == 0 || got > 1024 {
			t.Errorf("%s: error text is %d bytes, want at most 1024", name, got)
		}
	}

	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	now := time.Now()
	cachePath := filepath.Join(t.TempDir(), "anime-map.bin")
	clock := WithMappingClock(func() time.Time { return now })
	ids := map[string]string{"tvdb": "70001"}
	good, _ := newTestMapper(t, testFribbJSON, WithMappingCachePath(cachePath), clock)
	if _, err := good.Lookup(t.Context(), "series", ids); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * mappingRefreshInterval)
	bad, _ := newTestMapper(t, `[{"type":`+huge+`}]`, WithMappingCachePath(cachePath), clock)
	if _, err := bad.Lookup(t.Context(), "series", ids); err != nil {
		t.Fatal(err)
	}
	if logged.Len() == 0 || logged.Len() > 1024 {
		t.Fatalf("a failed refresh logged %d bytes, want at most 1024", logged.Len())
	}
}

// Cached answers live for 30 minutes, so one title must not hold megabytes.
func TestResponseLimitFollowsRequestedTitles(t *testing.T) {
	t.Parallel()
	text := strings.Repeat("a", 1<<20)
	anilist := testAniList(WithAniListBatchWindow(time.Millisecond))
	anilist.httpClient.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return respond(http.StatusOK, `{"data":{"Page":{"media":[{"id":1,"description":"`+text+`"}]}}}`), nil
	})
	if _, err := anilist.FetchMany(t.Context(), []int{1}); !errors.Is(err, ErrUnusableAnswer) {
		t.Errorf("AniList: 1 MiB for one title gave %v, want ErrUnusableAnswer", err)
	}
	ids := make([]int, anilistMaxBatchSize)
	for i := range ids {
		ids[i] = i + 1
	}
	if media, err := anilist.FetchMany(context.Background(), ids); err != nil || media[1] == nil {
		t.Errorf("AniList: 1 MiB for a full batch gave %v", err)
	}

	mal := testMAL()
	mal.httpClient.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return respond(http.StatusOK, `{"id":1,"synopsis":"`+text+`","data":{"mal_id":1,"synopsis":"`+text+`"}}`), nil
	})
	for _, clientID := range []string{"", "client-id"} {
		if _, err := mal.Fetch(t.Context(), 1, clientID); !errors.Is(err, ErrUnusableAnswer) {
			t.Errorf("MAL (official %v): 2 MiB for one title gave %v, want ErrUnusableAnswer", clientID != "", err)
		}
	}
}

// PostgreSQL rejects NUL in text, so passing one on would make Silo fail to
// save the title, including what other providers contributed.
func TestAnswersCannotContainNUL(t *testing.T) {
	t.Parallel()
	const title = `"a\u0000b \\u0000"`
	media, _, err := decodeAniListBatchResponse([]byte(`{"data":{"Page":{"media":[{"id":1,"title":{"romaji":` + title + `}}]}}}`))
	if err != nil {
		t.Fatal(err)
	}
	jikan, err := decodeJikanResponse([]byte(`{"data":{"mal_id":1,"title":` + title + `}}`))
	if err != nil {
		t.Fatal(err)
	}
	official, err := decodeMALOfficialResponse([]byte(`{"id":1,"title":` + title + `}`))
	if err != nil {
		t.Fatal(err)
	}
	for source, got := range map[string]string{"AniList": media[1].Title.Romaji, "Jikan": jikan.Title, "MAL": official.Title} {
		if strings.ContainsRune(got, 0) || !strings.HasPrefix(got, "a\ufffdb ") {
			t.Errorf("%s title = %q, want the NUL replaced", source, got)
		}
	}
}

// Silo stores a movie's release date in a date column.
func TestAniListDateMustExist(t *testing.T) {
	t.Parallel()
	for date, want := range map[AniListDate]string{
		{2024, 2, 29}: "2024-02-29", {2023, 2, 29}: "", {2024, 4, 31}: "", {2024, 12, 31}: "2024-12-31",
		{2024, 13, 1}: "", {2024, 1, 0}: "", {0, 1, 1}: "", {10000, 1, 1}: "",
	} {
		if got := date.FormatISO(); got != want {
			t.Errorf("%+v = %q, want %q", date, got, want)
		}
	}
}
