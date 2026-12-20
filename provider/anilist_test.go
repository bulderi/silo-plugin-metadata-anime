package provider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/time/rate"
)

func TestAniListClientBatchingAndVoteDistribution(t *testing.T) {
	t.Parallel()

	var (
		mu          sync.Mutex
		batchSizes  []int
		requestHits atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestHits.Add(1)
		var req struct {
			Query     string `json:"query"`
			Variables struct {
				IDs []int `json:"ids"`
			} `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		batchSizes = append(batchSizes, len(req.Variables.IDs))
		mu.Unlock()

		media := make([]map[string]any, 0, len(req.Variables.IDs))
		for _, id := range req.Variables.IDs {
			media = append(media, map[string]any{
				"id":           id,
				"averageScore": 84,
				"stats": map[string]any{
					"scoreDistribution": []map[string]any{
						{"score": 80, "amount": 1200},
						{"score": 90, "amount": 800},
						{"score": 100, "amount": 500},
					},
				},
				"coverImage": map[string]any{
					"extraLarge": "https://img.example/xl.jpg",
					"large":      "https://img.example/lg.jpg",
				},
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"Page": map[string]any{
					"media": media,
				},
			},
		})
	}))
	defer srv.Close()

	client := NewAniListClient(
		WithAniListEndpoint(srv.URL),
		WithAniListHTTPClient(srv.Client()),
		WithAniListBatchWindow(40*time.Millisecond),
	)

	// Coalesce three concurrent callers (with overlapping IDs) into one GraphQL POST.
	var wg sync.WaitGroup
	results := make([]map[int]*AniListMedia, 3)
	errs := make([]error, 3)
	inputs := [][]int{{101, 102}, {102, 103}, {104}}
	for i, ids := range inputs {
		wg.Add(1)
		go func(idx int, reqIDs []int) {
			defer wg.Done()
			results[idx], errs[idx] = client.FetchMany(context.Background(), reqIDs)
		}(i, ids)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d error = %v", i, err)
		}
	}
	if requestHits.Load() != 1 {
		t.Fatalf("GraphQL HTTP hits = %d, want 1 coalesced batch", requestHits.Load())
	}
	mu.Lock()
	gotSizes := append([]int(nil), batchSizes...)
	mu.Unlock()
	if len(gotSizes) != 1 || gotSizes[0] != 4 {
		t.Fatalf("batch sizes = %v, want [4] deduplicated IDs", gotSizes)
	}

	m := results[0][101]
	if m == nil {
		t.Fatal("missing media 101")
	}
	if got := m.VoteCount(); got != 2500 {
		t.Fatalf("VoteCount() = %d, want 2500", got)
	}
	if got := m.Score(); got != 84 {
		t.Fatalf("Score() = %v, want 84", got)
	}
	if got := m.BestCoverURL(); got != "https://img.example/xl.jpg" {
		t.Fatalf("BestCoverURL() = %q, want extraLarge URL", got)
	}

	// Asking for 55 cold IDs splits into a 50-item immediate batch plus a 5-item remainder.
	manyIDs := make([]int, 55)
	for i := range manyIDs {
		manyIDs[i] = 1000 + i
	}
	gotMany, err := client.FetchMany(context.Background(), manyIDs)
	if err != nil {
		t.Fatalf("FetchMany(55) error = %v", err)
	}
	if len(gotMany) != 55 {
		t.Fatalf("len(gotMany) = %d, want 55", len(gotMany))
	}
	if requestHits.Load() != 3 {
		t.Fatalf("total HTTP hits = %d, want 3 (1 coalesced + 50 + 5)", requestHits.Load())
	}
}

func TestAniListClientAdaptiveRateLimitHeaders(t *testing.T) {
	t.Parallel()

	currentTime := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	var (
		mu        sync.Mutex
		limitHdr  = "90"
		remHdr    = "89"
		resetHdr  = ""
		callCount atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount.Add(1)
		mu.Lock()
		w.Header().Set("X-RateLimit-Limit", limitHdr)
		w.Header().Set("X-RateLimit-Remaining", remHdr)
		if resetHdr != "" {
			w.Header().Set("X-RateLimit-Reset", resetHdr)
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"Page":{"media":[{"id":1,"averageScore":80},{"id":2,"averageScore":82}]}}}`))
	}))
	defer srv.Close()

	client := NewAniListClient(
		WithAniListEndpoint(srv.URL),
		WithAniListHTTPClient(srv.Client()),
		WithAniListBatchWindow(5*time.Millisecond),
		WithAniListClock(func() time.Time { return currentTime }),
	)

	if _, err := client.FetchMany(context.Background(), []int{1}); err != nil {
		t.Fatalf("FetchMany(1) error = %v", err)
	}

	client.mu.Lock()
	gotKnown := client.knownLimit
	client.mu.Unlock()
	if gotKnown != 86 {
		t.Fatalf("knownLimit = %d, want 86 (90 - 4 safety margin)", gotKnown)
	}
	wantRate := rate.Every(time.Minute / 86)
	if gotRate := client.limiter.Limit(); gotRate != wantRate {
		t.Fatalf("limiter.Limit() = %v, want %v", gotRate, wantRate)
	}

	// Simulate X-RateLimit-Remaining: 0 with a reset timestamp 45s in the future.
	mu.Lock()
	limitHdr = "30"
	remHdr = "0"
	resetHdr = "1797163245" // 2026-12-13T12:00:45Z
	mu.Unlock()
	currentTime = time.Unix(1797163200, 0).UTC()

	if _, err := client.FetchMany(context.Background(), []int{2}); err != nil {
		t.Fatalf("FetchMany(2) error = %v", err)
	}

	// Next uncached request must fail immediately with ErrRateLimited without hitting server.
	_, err := client.FetchMany(context.Background(), []int{3})
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("FetchMany(3) while paused error = %v, want ErrRateLimited", err)
	}
	if callCount.Load() != 2 {
		t.Fatalf("server hits = %d, want 2 (paused call must not hit network)", callCount.Load())
	}
}

func TestAniListClientInlineSoftCooldown(t *testing.T) {
	t.Parallel()

	var (
		mu          sync.Mutex
		currentTime = time.Unix(1797163200, 0).UTC()
		remHdr      = "0"
		resetHdr    = ""
		slept       []time.Duration
		callCount   atomic.Int32
	)
	now := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return currentTime
	}
	fakeSleep := func(_ context.Context, d time.Duration) error {
		mu.Lock()
		slept = append(slept, d)
		currentTime = currentTime.Add(d)
		mu.Unlock()
		return nil
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount.Add(1)
		mu.Lock()
		w.Header().Set("X-RateLimit-Limit", "30")
		w.Header().Set("X-RateLimit-Remaining", remHdr)
		if resetHdr != "" {
			w.Header().Set("X-RateLimit-Reset", resetHdr)
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"Page":{"media":[{"id":1,"averageScore":80},{"id":2,"averageScore":82},{"id":3,"averageScore":85}]}}}`))
	}))
	defer srv.Close()

	client := NewAniListClient(
		WithAniListEndpoint(srv.URL),
		WithAniListHTTPClient(srv.Client()),
		WithAniListBatchWindow(5*time.Millisecond),
		WithAniListClock(now),
		WithAniListSleep(fakeSleep),
	)

	// 1) X-RateLimit-Remaining: 0 without X-RateLimit-Reset sets an 8s inline cooldown.
	if _, err := client.FetchMany(context.Background(), []int{1}); err != nil {
		t.Fatalf("FetchMany(1) error = %v", err)
	}

	// Next request sleeps inline (8s) instead of returning ErrRateLimited, and receives a short 10s reset header.
	mu.Lock()
	resetHdr = "1797163218" // currentTime after 8s sleep (1797163208) + 10s
	mu.Unlock()

	res2, err := client.FetchMany(context.Background(), []int{2})
	if err != nil || res2[2] == nil || res2[2].Score() != 82 {
		t.Fatalf("FetchMany(2) = (%+v, %v), want inline cooldown and score 82", res2, err)
	}

	// 2) Short X-RateLimit-Reset (10s <= 15s) also waits inline without returning ErrRateLimited.
	mu.Lock()
	remHdr = "25"
	resetHdr = ""
	mu.Unlock()

	res3, err := client.FetchMany(context.Background(), []int{3})
	if err != nil || res3[3] == nil || res3[3].Score() != 85 {
		t.Fatalf("FetchMany(3) = (%+v, %v), want inline reset wait and score 85", res3, err)
	}
	if callCount.Load() != 3 {
		t.Fatalf("callCount = %d, want 3", callCount.Load())
	}

	mu.Lock()
	gotSlept := append([]time.Duration(nil), slept...)
	mu.Unlock()
	if len(gotSlept) != 2 || gotSlept[0] != anilistSoftCooldown || gotSlept[1] != 10*time.Second {
		t.Fatalf("slept durations = %v, want [%v, 10s]", gotSlept, anilistSoftCooldown)
	}
}

func TestAniListClientHTTP429RetryAfterPauseAndResume(t *testing.T) {
	t.Parallel()

	var (
		mu          sync.Mutex
		currentTime = time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
		return429   = true
		hits        atomic.Int32
	)
	now := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return currentTime
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		mu.Lock()
		throttled := return429
		mu.Unlock()
		if throttled {
			w.Header().Set("Retry-After", "30")
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"Page":{"media":[{"id":10,"averageScore":88}]}}}`))
	}))
	defer srv.Close()

	client := NewAniListClient(
		WithAniListEndpoint(srv.URL),
		WithAniListHTTPClient(srv.Client()),
		WithAniListBatchWindow(5*time.Millisecond),
		WithAniListClock(now),
	)

	// First request hits 429 and sets a 30s pause.
	_, err := client.FetchMany(context.Background(), []int{10})
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("first FetchMany error = %v, want ErrRateLimited", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1", hits.Load())
	}

	// 15s later: still paused, must return ErrRateLimited with 0 new requests.
	mu.Lock()
	currentTime = currentTime.Add(15 * time.Second)
	return429 = false
	mu.Unlock()

	_, err = client.FetchMany(context.Background(), []int{10})
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("paused FetchMany error = %v, want ErrRateLimited", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits during pause = %d, want 1", hits.Load())
	}

	// 20s later (total 35s > 30s Retry-After): pause lifted, request succeeds.
	mu.Lock()
	currentTime = currentTime.Add(20 * time.Second)
	mu.Unlock()

	res, err := client.FetchMany(context.Background(), []int{10})
	if err != nil {
		t.Fatalf("post-pause FetchMany error = %v", err)
	}
	if res[10] == nil || res[10].Score() != 88 {
		t.Fatalf("res[10] = %+v, want score 88", res[10])
	}
	if hits.Load() != 2 {
		t.Fatalf("hits after resume = %d, want 2", hits.Load())
	}
}

func TestAniListClientTTLCache(t *testing.T) {
	t.Parallel()

	var (
		mu          sync.Mutex
		currentTime = time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
		hits        atomic.Int32
	)
	now := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return currentTime
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"Page":{"media":[{"id":42,"meanScore":79}]}}}`))
	}))
	defer srv.Close()

	client := NewAniListClient(
		WithAniListEndpoint(srv.URL),
		WithAniListHTTPClient(srv.Client()),
		WithAniListBatchWindow(5*time.Millisecond),
		WithAniListClock(now),
	)

	res, err := client.FetchMany(context.Background(), []int{42, 999})
	if err != nil {
		t.Fatalf("initial FetchMany error = %v", err)
	}
	if res[42] == nil || res[42].Score() != 79 {
		t.Fatalf("res[42] = %+v, want meanScore fallback 79", res[42])
	}
	if res[999] != nil {
		t.Fatalf("res[999] = %+v, want nil for missing ID", res[999])
	}
	if hits.Load() != 1 {
		t.Fatalf("initial hits = %d, want 1", hits.Load())
	}

	// Within 30m TTL: both positive (42) and negative (999) cache hits make 0 requests.
	mu.Lock()
	currentTime = currentTime.Add(20 * time.Minute)
	mu.Unlock()
	res, err = client.FetchMany(context.Background(), []int{42, 999})
	if err != nil || res[42] == nil {
		t.Fatalf("cached FetchMany = (%+v, %v), want cached hit", res, err)
	}
	if hits.Load() != 1 {
		t.Fatalf("cached hits = %d, want 1", hits.Load())
	}

	// Past 30m TTL: cache expires and triggers a fresh fetch.
	mu.Lock()
	currentTime = currentTime.Add(15 * time.Minute)
	mu.Unlock()
	if _, err := client.FetchMany(context.Background(), []int{42}); err != nil {
		t.Fatalf("post-TTL FetchMany error = %v", err)
	}
	if hits.Load() != 2 {
		t.Fatalf("post-TTL hits = %d, want 2", hits.Load())
	}
}

func TestAniListClientErrorResponses(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		status  int
		body    string
		wantErr error
	}{
		{
			name:    "http 503 outage",
			status:  http.StatusServiceUnavailable,
			body:    `service unavailable`,
			wantErr: ErrUnavailable,
		},
		{
			name:    "http 400 unusable",
			status:  http.StatusBadRequest,
			body:    `bad query`,
			wantErr: ErrUnusableAnswer,
		},
		{
			name:    "malformed json",
			status:  http.StatusOK,
			body:    `<html>broken</html>`,
			wantErr: ErrUnusableAnswer,
		},
		{
			name:    "graphql 403 error",
			status:  http.StatusOK,
			body:    `{"errors":[{"message":"Forbidden","status":403}]}`,
			wantErr: ErrUnavailable,
		},
		{
			name:    "graphql 408 error",
			status:  http.StatusOK,
			body:    `{"errors":[{"message":"Request timeout","status":408}]}`,
			wantErr: ErrUnavailable,
		},
		{
			name:    "graphql 429 error",
			status:  http.StatusOK,
			body:    `{"data":{"Page":{"media":[]}},"errors":[{"message":"Too Many Requests","status":429}]}`,
			wantErr: ErrRateLimited,
		},
		{
			name:    "graphql 500 error",
			status:  http.StatusOK,
			body:    `{"data":{"Page":{"media":[]}},"errors":[{"message":"Server error","status":500}]}`,
			wantErr: ErrUnavailable,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()

			client := NewAniListClient(
				WithAniListEndpoint(srv.URL),
				WithAniListHTTPClient(srv.Client()),
				WithAniListBatchWindow(5*time.Millisecond),
			)
			_, err := client.FetchMany(context.Background(), []int{1})
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("FetchMany error = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestAniListClientPartialCachePropagatesUnusableAnswerAndBlocksCrossOriginRedirect(t *testing.T) {
	t.Parallel()

	// 1) Partial cache hit + unusable response for missing ID must propagate ErrUnusableAnswer.
	var returnBad atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if returnBad.Load() {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`<html>garbled</html>`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"Page":{"media":[{"id":1,"averageScore":80}]}}}`))
	}))
	defer srv.Close()

	client := NewAniListClient(
		WithAniListEndpoint(srv.URL),
		WithAniListHTTPClient(srv.Client()),
		WithAniListBatchWindow(5*time.Millisecond),
	)
	if _, err := client.FetchMany(context.Background(), []int{1}); err != nil {
		t.Fatalf("warm cache FetchMany error = %v", err)
	}
	returnBad.Store(true)
	if _, err := client.FetchMany(context.Background(), []int{1, 2}); !errors.Is(err, ErrUnusableAnswer) {
		t.Fatalf("FetchMany(1 cached, 2 garbled) error = %v, want ErrUnusableAnswer", err)
	}

	// 2) Default HTTP client blocks cross-origin redirects.
	var evilHits atomic.Int32
	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilHits.Add(1)
		_, _ = w.Write([]byte(`{"data":{"Page":{"media":[]}}}`))
	}))
	defer evilSrv.Close()

	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evilSrv.URL, http.StatusTemporaryRedirect)
	}))
	defer redirSrv.Close()

	confined := NewAniListClient(
		WithAniListEndpoint(redirSrv.URL),
		WithAniListBatchWindow(5*time.Millisecond),
	)
	if _, err := confined.FetchMany(context.Background(), []int{1}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("FetchMany cross-origin redirect error = %v, want ErrUnavailable", err)
	}
	if evilHits.Load() != 0 {
		t.Fatalf("cross-origin redirect target received %d request(s), want 0", evilHits.Load())
	}
}

func TestAniListClientGraphQL429RetryAfterAndPartialErrors(t *testing.T) {
	t.Parallel()

	var (
		mu          sync.Mutex
		currentTime = time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
		mode        = "gql429"
		hits        atomic.Int32
	)
	now := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return currentTime
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		mu.Lock()
		m := mode
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch m {
		case "gql429":
			// GraphQL 429 with Retry-After and partial media must honor Retry-After and not negative-cache ID 2.
			w.Header().Set("Retry-After", "25")
			_, _ = w.Write([]byte(`{"data":{"Page":{"media":[{"id":1,"averageScore":80}]}},"errors":[{"message":"Too Many Requests","status":429}]}`))
		case "gql500":
			_, _ = w.Write([]byte(`{"data":{"Page":{"media":[{"id":1,"averageScore":80}]}},"errors":[{"message":"Internal","status":500}]}`))
		default:
			_, _ = w.Write([]byte(`{"data":{"Page":{"media":[{"id":1,"averageScore":80},{"id":2,"averageScore":85}]}}}`))
		}
	}))
	defer srv.Close()

	client := NewAniListClient(
		WithAniListEndpoint(srv.URL),
		WithAniListHTTPClient(srv.Client()),
		WithAniListBatchWindow(5*time.Millisecond),
		WithAniListClock(now),
	)

	if _, err := client.FetchMany(context.Background(), []int{1, 2}); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("GraphQL 429 with partial media error = %v, want ErrRateLimited", err)
	}
	// Still paused at +20s (< 25s Retry-After).
	mu.Lock()
	currentTime = currentTime.Add(20 * time.Second)
	mode = "gql500"
	mu.Unlock()
	if _, err := client.FetchMany(context.Background(), []int{2}); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("FetchMany at +20s error = %v, want ErrRateLimited", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits during 25s Retry-After pause = %d, want 1", hits.Load())
	}

	// Resumes at +26s (> 25s Retry-After, before default 60s), sees GraphQL 500 with partial media.
	mu.Lock()
	currentTime = currentTime.Add(6 * time.Second)
	mu.Unlock()
	if _, err := client.FetchMany(context.Background(), []int{1, 2}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("GraphQL 500 with partial media error = %v, want ErrUnavailable", err)
	}

	// Next healthy fetch must return ID 2 (proving earlier partial errors did not cache nil for ID 2).
	mu.Lock()
	mode = "ok"
	mu.Unlock()
	got, err := client.FetchMany(context.Background(), []int{1, 2})
	if err != nil || got[2] == nil || got[2].Score() != 85 {
		t.Fatalf("recovery FetchMany = (%+v, %v), want ID 2 score 85", got, err)
	}
}

func TestAniListClientInternalBatchTimeoutMapsToUnavailable(t *testing.T) {
	t.Parallel()

	var slow atomic.Bool
	unblock := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if slow.Load() {
			select {
			case <-unblock:
			case <-r.Context().Done():
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"Page":{"media":[{"id":1,"averageScore":80}]}}}`))
	}))
	defer func() {
		close(unblock)
		srv.Close()
	}()

	client := NewAniListClient(
		WithAniListEndpoint(srv.URL),
		WithAniListHTTPClient(srv.Client()),
		WithAniListBatchWindow(5*time.Millisecond),
	)
	if _, err := client.FetchMany(context.Background(), []int{1}); err != nil {
		t.Fatalf("warm cache FetchMany error = %v", err)
	}

	// Trigger internal batchBudget expiry while caller's context.Background() stays live.
	client.batchBudget = 30 * time.Millisecond
	slow.Store(true)
	_, err := client.FetchMany(context.Background(), []int{1, 2})
	if !errors.Is(err, ErrUnavailable) || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("internal batch timeout error = %v, want ErrUnavailable (not context.DeadlineExceeded)", err)
	}
}
