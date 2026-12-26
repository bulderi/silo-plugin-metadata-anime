package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func respond(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
}

// fakeAniList answers every requested ID after a fixed delay and counts the
// requests. It opens no sockets, so synctest can run it on a fake clock.
func fakeAniList(requests *atomic.Int32, delay time.Duration) http.RoundTripper {
	return roundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests.Add(1)
		var req struct {
			Variables struct {
				IDs []int `json:"ids"`
			} `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			return nil, err
		}
		time.Sleep(delay)
		media := make([]string, len(req.Variables.IDs))
		for i, id := range req.Variables.IDs {
			media[i] = fmt.Sprintf(`{"id":%d,"averageScore":80}`, id)
		}
		return respond(http.StatusOK, `{"data":{"Page":{"media":[`+strings.Join(media, ",")+`]}}}`), nil
	})
}

// TestAniListTraffic runs against the real pacing (26 requests a minute) on a
// fake clock. The limits leave some slack over the measured values.
func TestAniListTraffic(t *testing.T) {
	const upstream = 500 * time.Millisecond
	for _, tc := range []struct {
		name            string
		workers, titles int
		think           time.Duration // longest pause before each lookup
		maxRequests     int32
		maxTime         time.Duration
	}{
		{"one title", 1, 1, 0, 1, upstream + anilistBatchQuiet},
		{"bulk page", 50, 50, 5 * time.Millisecond, 1, upstream + anilistBatchWindow},
		{"slow bulk page", 50, 50, 150 * time.Millisecond, 2, upstream + 2*anilistBatchWindow},
		{"library refresh 8 workers", 8, 400, 2 * time.Second, 70, 3 * time.Minute},
		{"library refresh 32 workers", 32, 400, 2 * time.Second, 25, time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var requests, next, failed atomic.Int32
				c := newAniListClient("test", fakeAniList(&requests, upstream))
				start := time.Now()
				var wg sync.WaitGroup
				for w := range tc.workers {
					rng := rand.New(rand.NewPCG(1, uint64(w)))
					wg.Go(func() {
						for {
							id := int(next.Add(1))
							if id > tc.titles {
								return
							}
							if tc.think > 0 {
								time.Sleep(time.Duration(rng.Int64N(int64(tc.think))))
							}
							if got, err := c.FetchMany(context.Background(), []int{id}); err != nil || got[id] == nil {
								failed.Add(1)
							}
						}
					})
				}
				wg.Wait()
				took := time.Since(start).Round(time.Millisecond)
				t.Logf("%d titles: %d requests, %d failed, %s", tc.titles, requests.Load(), failed.Load(), took)
				if failed.Load() > 0 || requests.Load() > tc.maxRequests || took > tc.maxTime {
					t.Errorf("want no failures, at most %d requests and at most %s", tc.maxRequests, tc.maxTime)
				}
			})
		})
	}
}

func TestAniListSharesRequestInFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var requests atomic.Int32
		c := newAniListClient("test", fakeAniList(&requests, time.Second))

		first, cancel := context.WithCancel(t.Context())
		firstErr := make(chan error, 1)
		go func() {
			_, err := c.FetchMany(first, []int{1})
			firstErr <- err
		}()
		time.Sleep(500 * time.Millisecond) // The request for 1 is now under way.
		cancel()
		if err := <-firstErr; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled caller got %v", err)
		}
		got, err := c.FetchMany(t.Context(), []int{1})
		if err != nil || got[1] == nil {
			t.Fatalf("second caller = %v, %v", got, err)
		}
		if n := requests.Load(); n != 1 {
			t.Fatalf("requests = %d, want 1", n)
		}
	})
}

func TestMappingOutageIsSharedByWaitingLookups(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var requests atomic.Int32
		status := http.StatusServiceUnavailable
		m := newIDMapper("test", roundTripFunc(func(r *http.Request) (*http.Response, error) {
			requests.Add(1)
			select {
			case <-time.After(30 * time.Second):
				return respond(status, testFribbJSON), nil
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}))
		m.cachePath, m.minEntries = "", 1
		ids := map[string]string{"tvdb": "70001"}

		start := time.Now()
		var wg sync.WaitGroup
		for range 32 {
			wg.Go(func() {
				if _, err := m.Lookup(t.Context(), contentKindSeries, ids); !errors.Is(err, ErrUnavailable) {
					t.Errorf("lookup during outage = %v, want ErrUnavailable", err)
				}
			})
		}
		wg.Wait()
		if n, took := requests.Load(), time.Since(start); n != 1 || took != 30*time.Second {
			t.Errorf("%d requests in %s, want 1 in 30s", n, took)
		}

		// A canceled caller's failure is its own, and a later lookup retries.
		status = http.StatusOK
		canceled, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		wg.Go(func() {
			if _, err := m.Lookup(canceled, contentKindSeries, ids); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("canceled lookup = %v", err)
			}
		})
		synctest.Wait()
		wg.Go(func() {
			if got, err := m.Lookup(t.Context(), contentKindSeries, ids); err != nil || len(got.Entries) != 3 {
				t.Errorf("lookup after recovery = %+v, %v", got, err)
			}
		})
		wg.Wait()
	})
}

// bulkClient maps TVDB IDs 1-60 to AniList and MAL IDs of the same number.
func bulkClient(delay time.Duration) *Client {
	var requests atomic.Int32
	anilist := fakeAniList(&requests, delay)
	client := NewClient("test", roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Host {
		case "graphql.anilist.co":
			return anilist.RoundTrip(r)
		case "api.jikan.moe":
			time.Sleep(delay)
			return respond(http.StatusOK, `{"data":{"mal_id":1,"score":8}}`), nil
		}
		var entries []map[string]any
		for id := range 60 {
			entries = append(entries, map[string]any{"type": "TV", "tvdb_id": id + 1, "anilist_id": id + 1, "mal_id": id + 1})
		}
		body, err := json.Marshal(entries)
		return respond(http.StatusOK, string(body)), err
	}))
	client.mapper.cachePath, client.mapper.minEntries = "", 1
	return client
}

// Silo starts bulk_lookup_limit lookups at once and gives each 30 seconds. MAL
// allows about one request a second.
func TestBulkPageGetsEveryMALRating(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const page = 20 // bulk_lookup_limit in manifest.json
		client := bulkClient(time.Second)
		cfg := DefaultConfig()
		cfg.EnableJikan = true
		client.SetConfig(cfg)
		var wg sync.WaitGroup
		for id := range page {
			wg.Go(func() {
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				got, err := client.GetMetadata(ctx, Request{ContentType: "series", ExternalIDs: map[string]string{"tvdb": fmt.Sprint(id + 1)}})
				if err != nil || len(got.RatingSources) != 2 {
					t.Errorf("title %d = %+v, %v; want both ratings", id+1, got, err)
				}
			})
		}
		wg.Wait()
	})
}

// A full queue here is not a limit upstream reported, so it must not end Silo's
// bulk pass. AniList data, when there is some, still arrives.
func TestFullMALQueueIsNoRateLimit(t *testing.T) {
	for _, withAniList := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			client := bulkClient(time.Second)
			cfg := DefaultConfig()
			cfg.EnableAniList, cfg.EnableJikan = withAniList, true
			client.SetConfig(cfg)
			var rated, unrated atomic.Int32
			var wg sync.WaitGroup
			for id := range 60 {
				wg.Go(func() {
					ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
					defer cancel()
					got, err := client.GetMetadata(ctx, Request{ContentType: "series", ExternalIDs: map[string]string{"tvdb": fmt.Sprint(id + 1)}})
					switch {
					case err == nil && got.RatingSources[RatingSourceMyAnimeList].Score > 0:
						rated.Add(1)
					case withAniList && err == nil && got.RatingSources[RatingSourceAniList].Score > 0,
						!withAniList && errors.Is(err, ErrQueueFull):
						unrated.Add(1)
					default:
						t.Errorf("AniList %v, title %d: %+v, %v", withAniList, id+1, got, err)
					}
				})
			}
			wg.Wait()
			if rated.Load() < 20 || unrated.Load() == 0 {
				t.Errorf("AniList %v: %d with a MAL rating, %d without", withAniList, rated.Load(), unrated.Load())
			}
		})
	}
}

// Lookups already waiting for their turn must not run into an active 429 pause.
func TestQueuedMALLookupsRespectAPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var hits atomic.Int32
		client := newMALClient("test", roundTripFunc(func(*http.Request) (*http.Response, error) {
			hits.Add(1)
			time.Sleep(100 * time.Millisecond)
			return respond(http.StatusTooManyRequests, ""), nil
		}))
		var wg sync.WaitGroup
		for id := range 6 {
			wg.Go(func() {
				if _, err := client.Fetch(t.Context(), id+1, ""); !errors.Is(err, ErrRateLimited) {
					t.Errorf("Fetch(%d) = %v, want ErrRateLimited", id+1, err)
				}
			})
		}
		wg.Wait()
		if hits.Load() != 2 { // The limiter's burst.
			t.Errorf("%d requests, want only the 2 sent before the 429", hits.Load())
		}
	})
}

// However slow the download is, an older map answers at once and the new one is
// used when it arrives.
func TestStaleMapAnswersWhileItRefreshes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var requests atomic.Int32
		body := testFribbJSON
		m := newIDMapper("test", roundTripFunc(func(r *http.Request) (*http.Response, error) {
			requests.Add(1)
			select {
			case <-time.After(25 * time.Second):
				return respond(http.StatusOK, body), nil
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}))
		m.cachePath, m.minEntries = "", 1
		lookup := func(want time.Duration, wantID int) {
			t.Helper()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel() // Must not end a refresh this lookup started.
			start := time.Now()
			got, err := m.Lookup(ctx, contentKindSeries, map[string]string{"tvdb": "70001"})
			if err != nil || got.Primary().AniListID != wantID || time.Since(start) != want {
				t.Errorf("lookup = %+v, %v after %s; want ID %d after %s", got, err, time.Since(start), wantID, want)
			}
		}
		lookup(25*time.Second, 2001)
		body = `[{"type":"TV","tvdb_id":70001,"anilist_id":5}]`
		time.Sleep(mappingRefreshInterval)
		lookup(0, 2001)
		lookup(0, 2001)
		time.Sleep(30 * time.Second)
		lookup(0, 5)
		if n := requests.Load(); n != 2 {
			t.Errorf("requests = %d, want 2", n)
		}
	})
}
