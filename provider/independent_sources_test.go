package provider

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestIndependentSources(t *testing.T) {
	ids := map[string]string{"tvdb": "70001"}
	req := Request{ContentType: "series", ExternalIDs: ids}
	season := 1
	art := ImageRequest{ContentType: "series", ExternalIDs: ids, SeasonNumber: &season}
	cfg := DefaultConfig()
	cfg.EnableJikan = true
	ctx := t.Context()

	t.Run("Jikan outage", func(t *testing.T) {
		c, _, _ := newMockProviderHarness(t, sampleMultiSeasonAniList(), respondStatus(http.StatusServiceUnavailable))
		c.SetConfig(cfg)
		got, err := c.GetMetadata(ctx, req)
		if err != nil || got == nil || got.RatingSources[RatingSourceAniList].Score == 0 {
			t.Fatalf("want AniList rating, got %+v, %v", got, err)
		}
		imgs, err := c.GetImages(ctx, art)
		if err != nil || len(imgs) != 1 || imgs[0].SeasonNumber == nil || *imgs[0].SeasonNumber != season {
			t.Fatalf("want AniList season poster, got %+v, %v", imgs, err)
		}
	})

	t.Run("AniList paused", func(t *testing.T) {
		c, hits, _ := newMockProviderHarness(t, nil, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"data":{"mal_id":3001,"score":8,"images":{"jpg":{"large_image_url":"https://example.org/poster.jpg"}}}}`))
		})
		c.SetConfig(cfg)
		c.anilist.gate.pauseUntil(time.Now().Add(time.Minute), "HTTP 429")
		got, err := c.GetMetadata(ctx, req)
		if err != nil || got == nil || got.RatingSources[RatingSourceMyAnimeList].Score != 80 {
			t.Fatalf("want MAL rating, got %+v, %v", got, err)
		}
		imgs, err := c.GetImages(ctx, art)
		if err != nil || len(imgs) != 1 || imgs[0].URL != "https://example.org/poster.jpg" || hits.Load() != 0 {
			t.Fatalf("want MAL poster during pause, got %+v, %v, AniList hits %d", imgs, err, hits.Load())
		}
	})

	t.Run("empty AniList record and Jikan paused", func(t *testing.T) {
		c, _, hits := newMockProviderHarness(t, map[int]map[string]any{2001: {"id": 2001}}, respondStatus(http.StatusTooManyRequests))
		c.SetConfig(cfg)
		if got, err := c.GetMetadata(ctx, req); got != nil || !errors.Is(err, ErrRateLimited) {
			t.Fatalf("want rate limit, got %+v, %v", got, err)
		}
		if imgs, err := c.GetImages(ctx, art); len(imgs) != 0 || !errors.Is(err, ErrRateLimited) || hits.Load() != 1 {
			t.Fatalf("want active pause, got %+v, %v, Jikan hits %d", imgs, err, hits.Load())
		}
	})

	t.Run("caller canceled during Jikan lookup", func(t *testing.T) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		c, _, _ := newMockProviderHarness(t, sampleMultiSeasonAniList(), func(w http.ResponseWriter, _ *http.Request) {
			cancel()
			w.WriteHeader(http.StatusServiceUnavailable)
		})
		c.SetConfig(cfg)
		if got, err := c.GetMetadata(ctx, req); got != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("want cancellation, got %+v, %v", got, err)
		}
	})
}

func TestPartialMetadataNeedsEnrichment(t *testing.T) {
	c, _, _ := newMockProviderHarness(t, map[int]map[string]any{2001: {"id": 2001, "countryOfOrigin": "JP", "seasonYear": 2020, "status": "RELEASING"}}, respondStatus(503))
	cfg := DefaultConfig()
	cfg.EnableJikan = true
	c.SetConfig(cfg)
	got, err := c.GetMetadata(t.Context(), Request{ContentType: "series", ExternalIDs: map[string]string{"tvdb": "70001"}})
	if got != nil || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("want outage for basic fields only, got %+v, %v", got, err)
	}
}

func TestUnusableMALAnswerKeepsAniListData(t *testing.T) {
	t.Parallel()
	client, _, _ := newMockProviderHarness(t, sampleMultiSeasonAniList(), respondStatus(http.StatusBadRequest))
	ids := map[string]string{"tvdb": "70001"}
	for _, strict := range []bool{false, true} {
		cfg := DefaultConfig()
		cfg.EnableJikan, cfg.PreferRetries = true, strict
		client.SetConfig(cfg)
		if got, err := client.GetMetadata(t.Context(), Request{ContentType: "series", ExternalIDs: ids}); err != nil || got == nil || got.RatingSources[RatingSourceAniList].Score == 0 {
			t.Errorf("strict %v: GetMetadata = %+v, %v; want the AniList data", strict, got, err)
		}
	}
	if got, err := client.GetImages(t.Context(), ImageRequest{ContentType: "series", ExternalIDs: ids}); err != nil || len(got) == 0 {
		t.Errorf("GetImages = %+v, %v; want the AniList artwork", got, err)
	}
	cfg := DefaultConfig()
	cfg.EnableAniList, cfg.EnableJikan = false, true
	client.SetConfig(cfg)
	if _, err := client.GetMetadata(t.Context(), Request{ContentType: "series", ExternalIDs: ids}); !errors.Is(err, ErrUnusableAnswer) {
		t.Errorf("without AniList data: %v, want ErrUnusableAnswer", err)
	}
}

func respondStatus(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
}

func TestSourceDeadlines(t *testing.T) {
	ids := map[string]string{"tvdb": "70001"}
	req := Request{ContentType: "series", ExternalIDs: ids}
	art := ImageRequest{ContentType: "series", ExternalIDs: ids}
	cfg := DefaultConfig()
	cfg.EnableJikan = true
	t.Run("slow MAL", func(t *testing.T) {
		c, _, _ := newMockProviderHarness(t, sampleMultiSeasonAniList(), func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
		c.SetConfig(cfg)
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		got, err := c.GetMetadata(ctx, req)
		if err != nil || ctx.Err() != nil || got == nil || got.RatingSources[RatingSourceAniList].Score == 0 {
			t.Fatalf("want AniList before deadline, got %+v, %v", got, err)
		}
	})
	t.Run("slow AniList", func(t *testing.T) {
		c, _, _ := newMockProviderHarness(t, nil, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"data":{"mal_id":3001,"images":{"jpg":{"large_image_url":"https://example.org/art.jpg"}}}}`))
		})
		c.SetConfig(cfg)
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
		defer srv.Close()
		defer close(release)
		c.anilist = testAniList(WithAniListEndpoint(srv.URL))
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		got, err := c.GetImages(ctx, art)
		if err != nil || ctx.Err() != nil || len(got) != 1 || got[0].URL != "https://example.org/art.jpg" {
			t.Fatalf("want MAL before deadline, got %+v, %v", got, err)
		}
	})
	for _, slow := range []string{"AniList", "MAL"} {
		t.Run("strict slow "+slow, func(t *testing.T) {
			t.Parallel()
			// AniList batches outlive individual callers. Release the blocked
			// server explicitly once the caller has returned.
			release := make(chan struct{})
			var started atomic.Int32
			block := func(http.ResponseWriter, *http.Request) {
				started.Add(1)
				<-release
			}
			c, _, malHits := newMockProviderHarness(t, sampleMultiSeasonAniList(), block)
			defer close(release)
			if slow == "AniList" {
				srv := httptest.NewServer(http.HandlerFunc(block))
				t.Cleanup(srv.Close)
				c.anilist = testAniList(WithAniListEndpoint(srv.URL))
			}
			strict := cfg
			strict.PreferRetries = true
			c.SetConfig(strict)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			got, err := c.GetMetadata(ctx, req)
			if got != nil || !errors.Is(err, context.DeadlineExceeded) || ctx.Err() == nil {
				t.Fatalf("want caller deadline, got %+v, %v (caller %v)", got, err, ctx.Err())
			}
			if started.Load() != 1 || (malHits.Load() > 0) != (slow == "MAL") {
				t.Fatalf("slow %s: blocked requests = %d, MAL calls = %d", slow, started.Load(), malHits.Load())
			}
		})
	}
	t.Run("caller deadline", func(t *testing.T) {
		c, _, _ := newMockProviderHarness(t, sampleMultiSeasonAniList(), nil)
		c.SetConfig(cfg)
		ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()
		if _, err := c.GetMetadata(ctx, req); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		if _, err := c.GetImages(ctx, art); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	})
	t.Run("cancel during artwork lookup", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		c, _, _ := newMockProviderHarness(t, sampleMultiSeasonAniList(), func(w http.ResponseWriter, _ *http.Request) { cancel(); w.WriteHeader(503) })
		c.SetConfig(cfg)
		if got, err := c.GetImages(ctx, art); got != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("want cancellation, got %+v, %v", got, err)
		}
	})
}
