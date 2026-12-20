package main

import (
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestPartialMovieRPC(t *testing.T) {
	const anime = `{"data":{"Page":{"media":[{"id":2100,"averageScore":82,"coverImage":{"large":"https://example.org/a.jpg"}}]}}}`
	const official = `{"id":3100,"mean":8,"main_picture":{"large":"https://example.org/m.jpg"}}`
	for _, tc := range []struct {
		name      string
		alStatus  int
		alBody    string
		malStatus int
		malBody   string
		poster    string
		retry     codes.Code
	}{
		{"AniList unavailable", 503, "", 200, official, "https://example.org/m.jpg", codes.Unavailable},
		{"AniList maintenance", 200, "<html>Maintenance</html>", 200, official, "https://example.org/m.jpg", codes.Unavailable},
		{"GraphQL outage", 200, `{"errors":[{"message":"Internal Server Error"}]}`, 200, official, "https://example.org/m.jpg", codes.Unavailable},
		{"AniList blocked", 403, "", 200, official, "https://example.org/m.jpg", codes.Unavailable},
		{"AniList timeout", 408, "", 200, official, "https://example.org/m.jpg", codes.Unavailable},
		{"MAL timeout", 200, anime, 408, "", "https://example.org/a.jpg", codes.Unavailable},
		{"MAL rate limit", 200, anime, 429, "", "https://example.org/a.jpg", codes.ResourceExhausted},
		{"MAL maintenance", 200, anime, 200, "<html>Service unavailable</html>", "https://example.org/a.jpg", codes.Unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			ids := mustStruct(t, map[string]any{"tmdb": "90100"})
			for _, strict := range []bool{false, true} {
				ms, _, _ := newTestMetadataServer(t, tc.alStatus, tc.alBody, tc.malStatus, tc.malBody)
				if err := ms.configure(ctx, []*pluginv1.ConfigEntry{{Key: "sources", Value: mustStruct(t, map[string]any{"mal_client_id": "synthetic", "prefer_retries": strict})}}); err != nil {
					t.Fatal(err)
				}
				got, err := ms.GetMetadata(ctx, &pluginv1.GetMetadataRequest{ItemType: "movie", ProviderIds: ids})
				if strict {
					if got != nil || status.Code(err) != tc.retry {
						t.Fatalf("want %v, got %v, %v", tc.retry, got, err)
					}
				} else if err != nil || got.GetItem().GetPosterPath() != tc.poster || got.GetItem().GetRatings() == nil {
					t.Fatalf("want partial metadata, got %v, %v", got, err)
				}
				art, err := ms.GetImages(ctx, &pluginv1.GetImagesRequest{ItemType: "movie", ProviderIds: ids})
				if err != nil || len(art.GetImages()) != 1 || art.GetImages()[0].GetUrl() != tc.poster {
					t.Fatalf("want movie poster, got %v, %v", art, err)
				}
			}
		})
	}
}

func TestSourceFailurePriorityRPC(t *testing.T) {
	for _, tc := range []struct {
		name            string
		al, mal         int
		partial, strict codes.Code
	}{
		{"paused and malformed", 429, 200, codes.ResourceExhausted, codes.ResourceExhausted},
		{"down and malformed", 503, 200, codes.Unavailable, codes.Unavailable},
		{"paused and rejected", 429, 401, codes.Unauthenticated, codes.ResourceExhausted},
		{"down and rejected", 503, 401, codes.Unauthenticated, codes.Unavailable},
		{"paused and down", 429, 503, codes.ResourceExhausted, codes.ResourceExhausted},
		{"down and paused", 503, 429, codes.ResourceExhausted, codes.Unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			ids := mustStruct(t, map[string]any{"tmdb": "90100"})
			for _, strict := range []bool{false, true} {
				ms, _, hits := newTestMetadataServer(t, tc.al, "", tc.mal, "broken")
				if err := ms.configure(ctx, []*pluginv1.ConfigEntry{{Key: "sources", Value: mustStruct(t, map[string]any{"mal_client_id": "synthetic", "prefer_retries": strict})}}); err != nil {
					t.Fatal(err)
				}
				want, calls := tc.partial, int32(1)
				if strict {
					want, calls = tc.strict, 0
				}
				got, err := ms.GetMetadata(ctx, &pluginv1.GetMetadataRequest{ItemType: "movie", ProviderIds: ids})
				if got != nil || status.Code(err) != want || hits.Load() != calls {
					t.Errorf("strict=%t: want %v and %d MAL calls, got %v, %v and %d", strict, want, calls, got, err, hits.Load())
				}
				art, err := ms.GetImages(ctx, &pluginv1.GetImagesRequest{ItemType: "movie", ProviderIds: ids})
				if art != nil || status.Code(err) != tc.partial {
					t.Errorf("want artwork error %v, got %v, %v", tc.partial, art, err)
				}
			}
		})
	}
}
