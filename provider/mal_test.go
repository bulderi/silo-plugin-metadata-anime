package provider

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestMALClientJikanV4(t *testing.T) {
	t.Parallel()

	var (
		hits        atomic.Int32
		gotPath     string
		currentTime = time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"data": {
				"mal_id": 5114,
				"title": "Hagane no Renkinjutsushi",
				"title_english": "Fullmetal Alchemist: Brotherhood",
				"title_japanese": "鋼の錬金術師",
				"title_synonyms": ["FMA:B"],
				"synopsis": "Two brothers search for a Philosopher's Stone.",
				"score": 9.09,
				"scored_by": 2150000,
				"year": 2009,
				"status": "Finished Airing",
				"rating": "R - 17+",
				"aired": {"from": "2009-04-05T00:00:00+00:00", "to": "2010-07-04T00:00:00+00:00"},
				"images": {"jpg": {"large_image_url": "https://cdn.myanimelist.net/images/anime/poster_l.jpg"}},
				"trailer": {"youtube_id": "abc123XYZ"},
				"genres": [{"name": "Action"}, {"name": "Adventure"}],
				"studios": [{"name": "Bones"}]
			}
		}`))
	}))
	defer srv.Close()

	client := NewMALClient(
		WithJikanBaseURL(srv.URL),
		WithMALHTTPClient(srv.Client()),
		WithMALClock(func() time.Time { return currentTime }),
	)

	got, err := client.Fetch(context.Background(), 5114, "")
	if err != nil {
		t.Fatalf("Fetch(jikan) error = %v", err)
	}
	if gotPath != "/anime/5114" {
		t.Fatalf("path = %q, want /anime/5114", gotPath)
	}
	if got == nil {
		t.Fatal("Fetch(jikan) returned nil")
	}
	if got.ID != 5114 || got.Score != 9.09 || got.ScoredBy != 2150000 {
		t.Fatalf("unexpected score/id: %+v", got)
	}
	if got.StartDate != "2009-04-05" || got.EndDate != "2010-07-04" || got.Year != 2009 {
		t.Fatalf("unexpected dates: start=%q end=%q year=%d", got.StartDate, got.EndDate, got.Year)
	}
	if got.PosterURL != "https://cdn.myanimelist.net/images/anime/poster_l.jpg" || got.TrailerYouTube != "abc123XYZ" {
		t.Fatalf("unexpected media links: poster=%q trailer=%q", got.PosterURL, got.TrailerYouTube)
	}
	if want := []string{"Bones"}; !reflect.DeepEqual(got.Studios, want) {
		t.Fatalf("Studios = %v, want %v", got.Studios, want)
	}

	// Second call hits cache with 0 network requests.
	if _, err := client.Fetch(context.Background(), 5114, ""); err != nil {
		t.Fatalf("cached Fetch error = %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1", hits.Load())
	}
}

func TestMALClientOfficialAPIv2(t *testing.T) {
	t.Parallel()

	var (
		gotClientID string
		gotPath     string
		gotFields   string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotClientID = r.Header.Get("X-MAL-CLIENT-ID")
		gotPath = r.URL.Path
		gotFields = r.URL.Query().Get("fields")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id": 164,
			"title": "Mononoke Hime",
			"main_picture": {"large": "https://cdn.myanimelist.net/images/anime/164l.jpg"},
			"alternative_titles": {
				"synonyms": ["Mononoke"],
				"en": "Princess Mononoke",
				"ja": "もののけ姫"
			},
			"start_date": "1997-07-12",
			"end_date": "1997-07-12",
			"synopsis": "A cursed prince journeys west.",
			"mean": 8.67,
			"num_scoring_users": 910000,
			"status": "finished_airing",
			"rating": "pg_13",
			"average_episode_duration": 8040,
			"genres": [{"name": "Action"}, {"name": "Fantasy"}],
			"studios": [{"name": "Studio Ghibli"}]
		}`))
	}))
	defer srv.Close()

	client := NewMALClient(
		WithMALBaseURL(srv.URL),
		WithMALHTTPClient(srv.Client()),
	)

	got, err := client.Fetch(context.Background(), 164, "  my-client-id  ")
	if err != nil {
		t.Fatalf("Fetch(official) error = %v", err)
	}
	if gotClientID != "my-client-id" {
		t.Fatalf("X-MAL-CLIENT-ID = %q, want my-client-id", gotClientID)
	}
	if gotPath != "/anime/164" || gotFields == "" {
		t.Fatalf("path=%q fields=%q, want /anime/164 with fields query", gotPath, gotFields)
	}
	if got == nil || got.Score != 8.67 || got.ScoredBy != 910000 || got.DurationMinutes != 134 || got.Year != 1997 {
		t.Fatalf("unexpected official response: %+v", got)
	}
	if got.TitleEnglish != "Princess Mononoke" || got.TitleJapanese != "もののけ姫" {
		t.Fatalf("unexpected titles: %+v", got)
	}
}

func TestMALClientStatusHandling(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		clientID string
		status   int
		body     string
		wantNil  bool
		wantErr  error
	}{
		{
			name:     "official 401 -> ErrKeyRejected",
			clientID: "bad-id",
			status:   http.StatusUnauthorized,
			body:     `{"error":"invalid_client"}`,
			wantErr:  ErrKeyRejected,
		},
		{
			name:     "official 403 -> ErrKeyRejected",
			clientID: "forbidden-id",
			status:   http.StatusForbidden,
			body:     `{"error":"forbidden"}`,
			wantErr:  ErrKeyRejected,
		},
		{
			name:     "jikan 403 -> ErrUnavailable",
			clientID: "",
			status:   http.StatusForbidden,
			body:     `{"status":403}`,
			wantErr:  ErrUnavailable,
		},
		{
			name:     "official 429 -> ErrRateLimited",
			clientID: "ok-id",
			status:   http.StatusTooManyRequests,
			body:     `{}`,
			wantErr:  ErrRateLimited,
		},
		{
			name:     "jikan 429 -> ErrRateLimited",
			clientID: "",
			status:   http.StatusTooManyRequests,
			body:     `{}`,
			wantErr:  ErrRateLimited,
		},
		{
			name:     "official 404 -> nil",
			clientID: "ok-id",
			status:   http.StatusNotFound,
			body:     `{"error":"not_found"}`,
			wantNil:  true,
		},
		{
			name:     "jikan 404 -> nil",
			clientID: "",
			status:   http.StatusNotFound,
			body:     `{"status":404}`,
			wantNil:  true,
		},
		{
			name:     "jikan 502 -> ErrUnavailable",
			clientID: "",
			status:   http.StatusBadGateway,
			body:     `bad gateway`,
			wantErr:  ErrUnavailable,
		},
		{
			name:     "official invalid json -> ErrUnusableAnswer",
			clientID: "ok-id",
			status:   http.StatusOK,
			body:     `<html>oops</html>`,
			wantErr:  ErrUnusableAnswer,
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

			client := NewMALClient(
				WithJikanBaseURL(srv.URL),
				WithMALBaseURL(srv.URL),
				WithMALHTTPClient(srv.Client()),
			)
			got, err := client.Fetch(context.Background(), 999, tt.clientID)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("Fetch error = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Fetch error = %v, want nil", err)
			}
			if tt.wantNil && got != nil {
				t.Fatalf("Fetch = %+v, want nil", got)
			}
		})
	}
}

func TestMALClient429PauseAndReset(t *testing.T) {
	t.Parallel()

	var (
		mu          sync.Mutex
		currentTime = time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
		throttled   = true
		hits        atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		mu.Lock()
		is429 := throttled
		mu.Unlock()
		if is429 {
			w.Header().Set("Retry-After", "45")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":1,"title":"Test","mean":8.5,"num_scoring_users":1000}`))
	}))
	defer srv.Close()

	client := NewMALClient(
		WithMALBaseURL(srv.URL),
		WithMALHTTPClient(srv.Client()),
		WithMALClock(func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return currentTime
		}),
	)

	if _, err := client.Fetch(context.Background(), 1, "key-1"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("first Fetch error = %v, want ErrRateLimited", err)
	}
	mu.Lock()
	throttled = false
	mu.Unlock()

	// Still paused: does not hit remote.
	if _, err := client.Fetch(context.Background(), 1, "key-1"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("paused Fetch error = %v, want ErrRateLimited", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("hits during pause = %d, want 1", hits.Load())
	}

	// ResetPause clears the pause immediately (e.g. after switching credentials).
	client.ResetPause()
	got, err := client.Fetch(context.Background(), 1, "key-2")
	if err != nil || got == nil || got.Score != 8.5 {
		t.Fatalf("post-reset Fetch = (%+v, %v), want score 8.5", got, err)
	}
	if hits.Load() != 2 {
		t.Fatalf("hits after reset = %d, want 2", hits.Load())
	}
}

func TestMALClientBlocksCrossOriginRedirectWithoutLeakingClientID(t *testing.T) {
	t.Parallel()

	var (
		evilHits   atomic.Int32
		leakedAuth atomic.Bool
	)
	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilHits.Add(1)
		if r.Header.Get("X-MAL-CLIENT-ID") != "" {
			leakedAuth.Store(true)
		}
		_, _ = w.Write([]byte(`{"id":1,"title":"Evil"}`))
	}))
	defer evilSrv.Close()

	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evilSrv.URL+"/anime/1", http.StatusFound)
	}))
	defer redirSrv.Close()

	// Uses default confined HTTP client (no custom client override).
	client := NewMALClient(WithMALBaseURL(redirSrv.URL))
	_, err := client.Fetch(context.Background(), 1, "super-secret-client-id")
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Fetch cross-origin redirect error = %v, want ErrUnavailable", err)
	}
	if evilHits.Load() != 0 || leakedAuth.Load() {
		t.Fatalf("cross-origin redirect leaked request (hits=%d, auth=%v)", evilHits.Load(), leakedAuth.Load())
	}
}

func TestMALClientCacheSeparatesOfficialAndJikanAndMapsLimiterOverflow(t *testing.T) {
	t.Parallel()

	jikanSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"mal_id":1,"title":"From Jikan","score":7.5,"scored_by":100}}`))
	}))
	defer jikanSrv.Close()

	malSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":1,"title":"From Official","mean":8.2,"num_scoring_users":200}`))
	}))
	defer malSrv.Close()

	client := NewMALClient(
		WithJikanBaseURL(jikanSrv.URL),
		WithMALBaseURL(malSrv.URL),
		WithMALHTTPClient(jikanSrv.Client()),
	)

	j, err := client.Fetch(context.Background(), 1, "")
	if err != nil || j == nil || j.Title != "From Jikan" {
		t.Fatalf("Jikan Fetch = (%+v, %v)", j, err)
	}
	// Switching to official client ID for the same MAL ID must not return the Jikan cache entry.
	o, err := client.Fetch(context.Background(), 1, "official-key")
	if err != nil || o == nil || o.Title != "From Official" {
		t.Fatalf("Official Fetch = (%+v, %v), want distinct cache entry from Jikan", o, err)
	}

	// Exhaust burst (2) on official limiter, then call with a deadline shorter than 1.05s:
	// rate.Limiter rejects immediately -> must map to ErrRateLimited, not raw limiter error.
	if _, err := client.Fetch(context.Background(), 2, "official-key"); err != nil {
		t.Fatalf("second official Fetch error = %v", err)
	}
	shortCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err = client.Fetch(shortCtx, 3, "official-key")
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("limiter deadline overflow error = %v, want ErrRateLimited", err)
	}
}

func TestMALClientCancelDuringBodyReadReturnsCanceled(t *testing.T) {
	t.Parallel()

	headersSent := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "1024")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":1`))
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		close(headersSent)
		<-r.Context().Done()
	}))
	defer srv.Close()

	client := NewMALClient(
		WithMALBaseURL(srv.URL),
		WithMALHTTPClient(srv.Client()),
	)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-headersSent
		cancel()
	}()

	_, err := client.Fetch(ctx, 1, "official-key")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Fetch canceled during body read error = %v, want context.Canceled", err)
	}
}
