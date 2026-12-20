package provider

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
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
		c, _, _ := newMockProviderHarness(t, sampleMultiSeasonAniList(), func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		})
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
		c, _, hits := newMockProviderHarness(t, map[int]map[string]any{2001: {"id": 2001}}, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
		})
		c.SetConfig(cfg)
		if got, err := c.GetMetadata(ctx, req); got != nil || !errors.Is(err, ErrRateLimited) {
			t.Fatalf("want rate limit, got %+v, %v", got, err)
		}
		if imgs, err := c.GetImages(ctx, art); len(imgs) != 0 || !errors.Is(err, ErrRateLimited) || hits.Load() != 1 {
			t.Fatalf("want active pause, got %+v, %v, Jikan hits %d", imgs, err, hits.Load())
		}
	})

	t.Run("Jikan rate limit during AniList outage", func(t *testing.T) {
		c, _, _ := newMockProviderHarness(t, nil, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
		})
		c.SetConfig(cfg)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer srv.Close()
		c.anilist = NewAniListClient(WithAniListEndpoint(srv.URL))
		if got, err := c.GetMetadata(ctx, req); got != nil || !errors.Is(err, ErrRateLimited) {
			t.Fatalf("want rate limit, got %+v, %v", got, err)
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
