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
func fakeAniList(requests *atomic.Int32, delay time.Duration) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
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
	})}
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
				c := NewAniListClient(WithAniListHTTPClient(fakeAniList(&requests, upstream)))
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
		c := NewAniListClient(WithAniListHTTPClient(fakeAniList(&requests, time.Second)))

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
		m := NewIDMapper(WithMappingCachePath(""), WithMappingMinEntries(1), WithMappingHTTPClient(&http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				requests.Add(1)
				select {
				case <-time.After(30 * time.Second):
					return respond(status, testFribbJSON), nil
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
			}),
		}))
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
