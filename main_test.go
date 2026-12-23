package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	publicmanifest "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/manifest"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/bulderi/silo-plugin-metadata-anime/provider"
)

const testMainFribbJSON = `[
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
    "type": "MOVIE",
    "anidb_id": 1100,
    "anilist_id": 2100,
    "mal_id": 3100,
    "themoviedb_id": {"movie": [90100]},
    "imdb_id": ["tt2000100"]
  }
]`

func mustStruct(t testing.TB, value map[string]any) *structpb.Struct {
	t.Helper()
	result, err := structpb.NewStruct(value)
	if err != nil {
		t.Fatalf("structpb.NewStruct() error = %v", err)
	}
	return result
}

// TestMain keeps the ID map cache out of the real cache directory.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "anime-metadata-test-")
	if err != nil {
		panic(err)
	}
	for _, name := range []string{"HOME", "XDG_CACHE_HOME"} {
		if err := os.Setenv(name, dir); err != nil {
			panic(err)
		}
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// fakeUpstreams answers requests by host without opening any connection.
type fakeUpstreams map[string]http.Handler

func (f fakeUpstreams) RoundTrip(r *http.Request) (*http.Response, error) {
	h, ok := f[r.URL.Host]
	if !ok {
		return nil, fmt.Errorf("unexpected request to %s", r.URL)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Result(), nil
}

func newTestMetadataServer(t testing.TB, anilistStatus int, anilistBody string, malStatus int, malBody string) (*metadataServer, *atomic.Int32, *atomic.Int32) {
	t.Helper()

	var alHits, malHits atomic.Int32
	answer := func(hits *atomic.Int32, status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}
	}
	mal := answer(&malHits, malStatus, malBody)
	// The extra IDs satisfy the check for a truncated download.
	mapping := "[" + strings.Repeat(`{"anilist_id":1,"tvdb_id":1},`, 5000) + testMainFribbJSON[1:]
	client := provider.NewClient("test", fakeUpstreams{
		"raw.githubusercontent.com": answer(new(atomic.Int32), http.StatusOK, mapping),
		"graphql.anilist.co":        answer(&alHits, anilistStatus, anilistBody),
		"api.jikan.moe":             mal,
		"api.myanimelist.net":       mal,
	})
	return &metadataServer{client: client}, &alHits, &malHits
}

func TestManifestContract(t *testing.T) {
	t.Parallel()

	manifest, err := publicmanifest.LoadWithChecksum(manifestJSON, version)
	if err != nil {
		t.Fatalf("LoadWithChecksum() error = %v", err)
	}
	if got, want := manifest.GetPluginId(), "bulderi.anime-metadata"; got != want {
		t.Fatalf("plugin_id = %q, want %q", got, want)
	}
	if got := manifest.GetChecksum(); got == "" || got == "__CHECKSUM__" {
		t.Fatalf("checksum = %q, want running binary sha256", got)
	}

	capabilities := manifest.GetCapabilities()
	if len(capabilities) != 1 {
		t.Fatalf("capabilities count = %d, want 1", len(capabilities))
	}
	cap := capabilities[0]
	if got, want := cap.GetType(), "metadata_provider.v1"; got != want {
		t.Fatalf("capability type = %q, want %q", got, want)
	}
	if got, want := cap.GetId(), "anime"; got != want {
		t.Fatalf("capability id = %q, want %q", got, want)
	}

	meta := cap.GetMetadata().AsMap()
	if want := []any{"tvdb", "tmdb", "imdb"}; !reflect.DeepEqual(meta["lookup_provider_ids"], want) {
		t.Fatalf("lookup_provider_ids = %v, want %v", meta["lookup_provider_ids"], want)
	}
	if got, want := meta["lookup_images"], true; got != want {
		t.Fatalf("lookup_images = %v, want %v", got, want)
	}
	if got, want := meta["bulk_lookup_limit"], float64(50); got != want {
		t.Fatalf("bulk_lookup_limit = %v, want %v", got, want)
	}
	if want := map[string]any{"movie": float64(9), "series": float64(9), "season": float64(9)}; !reflect.DeepEqual(meta["default_priority"], want) {
		t.Fatalf("default_priority = %v, want %v", meta["default_priority"], want)
	}

	ratingSources, ok := meta["rating_sources"].([]any)
	if !ok {
		t.Fatalf("rating_sources missing: %v", meta)
	}
	if len(ratingSources) > 8 {
		t.Fatalf("rating_sources has %d entries, want <= 8", len(ratingSources))
	}
	var declaredIDs []string
	for _, raw := range ratingSources {
		entry, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("rating_sources entry = %v, want object", raw)
		}
		id, _ := entry["id"].(string)
		declaredIDs = append(declaredIDs, id)
		if name, _ := entry["name"].(string); name == "" || utf8.RuneCountInString(name) > 24 {
			t.Fatalf("rating_sources[%q] name = %q, want 1-24 chars", id, name)
		}
		if label, _ := entry["label"].(string); utf8.RuneCountInString(label) > 60 {
			t.Fatalf("rating_sources[%q] label = %q, want <= 60 chars", id, label)
		}
		if scale, _ := entry["scale"].(float64); scale <= 0 || scale > 100 {
			t.Fatalf("rating_sources[%q] scale = %v, want within (0, 100]", id, entry["scale"])
		}
	}
	slices.Sort(declaredIDs)
	if want := []string{provider.RatingSourceAniList, provider.RatingSourceMyAnimeList}; !reflect.DeepEqual(declaredIDs, want) {
		t.Fatalf("declared rating_sources = %v, want %v", declaredIDs, want)
	}

	schemas := manifest.GetGlobalConfigSchema()
	if len(schemas) != 2 {
		t.Fatalf("global_config_schema count = %d, want 2", len(schemas))
	}
	if schemas[0].GetKey() != "sources" || schemas[0].GetRequired() {
		t.Fatalf("schema[0] = (%q, required=%v), want (sources, false)", schemas[0].GetKey(), schemas[0].GetRequired())
	}
	if schemas[1].GetKey() != "enrichment" || schemas[1].GetRequired() {
		t.Fatalf("schema[1] = (%q, required=%v), want (enrichment, false)", schemas[1].GetKey(), schemas[1].GetRequired())
	}
}

func TestManifestPresentation(t *testing.T) {
	t.Parallel()

	manifest, err := publicmanifest.Load(manifestJSON)
	if err != nil {
		t.Fatal(err)
	}
	if err := publicmanifest.ValidateCatalogPresentation(manifest, "https://github.com/bulderi/silo-plugin-metadata-anime"); err != nil {
		t.Fatalf("ValidateCatalogPresentation() error = %v", err)
	}
	pres := manifest.GetPresentation()
	if got, want := pres.GetPublisherName(), "bulderi"; got != want {
		t.Errorf("publisher_name = %q, want %q", got, want)
	}
	if got, want := pres.GetChangelogUrl(), "https://github.com/bulderi/silo-plugin-metadata-anime/releases"; got != want {
		t.Errorf("changelog_url = %q, want %q", got, want)
	}
	if got, want := pres.GetLicenseSpdx(), "AGPL-3.0-only"; got != want {
		t.Errorf("license_spdx = %q, want %q", got, want)
	}
}

func TestGetMetadataEndToEndAndEmptyProviderIDs(t *testing.T) {
	t.Parallel()

	alBody, err := json.Marshal(map[string]any{
		"data": map[string]any{
			"Page": map[string]any{
				"media": []map[string]any{
					{
						"id":              2100,
						"idMal":           3100,
						"format":          "MOVIE",
						"status":          "FINISHED",
						"seasonYear":      1997,
						"startDate":       map[string]any{"year": 1997, "month": 7, "day": 12},
						"duration":        134,
						"countryOfOrigin": "JP",
						"averageScore":    86,
						"stats": map[string]any{
							"scoreDistribution": []map[string]any{{"score": 86, "amount": 180000}},
						},
						"title": map[string]any{
							"romaji":  "Mononoke Hime",
							"english": "Princess Mononoke",
							"native":  "もののけ姫",
						},
						"genres": []string{"Action", "Fantasy"},
						"tags":   []map[string]any{{"name": "Environmental", "rank": 94}},
						"studios": map[string]any{
							"edges": []map[string]any{
								{"isMain": true, "node": map[string]any{"name": "Studio Ghibli", "isAnimationStudio": true}},
							},
						},
						"coverImage": map[string]any{"extraLarge": "https://s4.anilist.co/movie.jpg"},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	ms, _, _ := newTestMetadataServer(t, http.StatusOK, string(alBody), http.StatusNotFound, "")
	resp, err := ms.GetMetadata(context.Background(), &pluginv1.GetMetadataRequest{
		ItemType:    "movie",
		ProviderIds: mustStruct(t, map[string]any{"tmdb": "90100"}),
	})
	if err != nil {
		t.Fatalf("GetMetadata() error = %v", err)
	}
	item := resp.GetItem()
	if item == nil {
		t.Fatal("GetMetadata() returned nil item")
	}

	// Enrichment-only contract: never return identity fields or overwrite primary Title.
	if item.GetProviderId() != "" {
		t.Fatalf("ProviderId = %q, want empty", item.GetProviderId())
	}
	if item.GetProviderIds() != nil {
		t.Fatalf("ProviderIds = %v, want nil", item.GetProviderIds().AsMap())
	}
	if item.GetTitle() != "" {
		t.Fatalf("Title = %q, want empty", item.GetTitle())
	}

	wantRatings := map[string]any{
		"sources": map[string]any{
			"anilist": map[string]any{"score": float64(86), "votes": float64(180000)},
		},
	}
	if got := item.GetRatings().AsMap(); !reflect.DeepEqual(got, wantRatings) {
		t.Fatalf("Ratings = %v, want %v", got, wantRatings)
	}
	wantMeta := map[string]any{"keywords": []any{"Environmental"}}
	if got := item.GetMetadata().AsMap(); !reflect.DeepEqual(got, wantMeta) {
		t.Fatalf("Metadata = %v, want %v", got, wantMeta)
	}
	if want := []string{"Studio Ghibli"}; !reflect.DeepEqual(item.GetStudios(), want) {
		t.Fatalf("Studios = %v, want %v", item.GetStudios(), want)
	}
	if item.GetPosterPath() != "https://s4.anilist.co/movie.jpg" || item.GetBackdropPath() != "" {
		t.Fatalf("artwork: poster=%q backdrop=%q", item.GetPosterPath(), item.GetBackdropPath())
	}
	if len(item.GetCountries()) != 0 {
		t.Fatalf("Countries = %v, want empty (Silo unions countries across providers)", item.GetCountries())
	}
}

func TestGetMetadataNonAnimeAndGetImagesRPC(t *testing.T) {
	t.Parallel()

	alBody, err := json.Marshal(map[string]any{
		"data": map[string]any{
			"Page": map[string]any{
				"media": []map[string]any{
					{
						"id":          2001,
						"coverImage":  map[string]any{"extraLarge": "https://s4.anilist.co/s1.jpg"},
						"bannerImage": "https://s4.anilist.co/s1-banner.jpg",
					},
					{
						"id":         2002,
						"coverImage": map[string]any{"extraLarge": "https://s4.anilist.co/s2.jpg"},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	ms, alHits, malHits := newTestMetadataServer(t, http.StatusOK, string(alBody), http.StatusNotFound, "")
	ctx := context.Background()

	// Non-anime title returns OK with nil Item and zero upstream calls.
	nonAnimeResp, err := ms.GetMetadata(ctx, &pluginv1.GetMetadataRequest{
		ItemType:    "movie",
		ProviderIds: mustStruct(t, map[string]any{"tmdb": "578", "imdb": "tt0073195"}),
	})
	if err != nil {
		t.Fatalf("GetMetadata(non-anime) error = %v", err)
	}
	if nonAnimeResp.GetItem() != nil {
		t.Fatalf("GetMetadata(non-anime) item = %v, want nil", nonAnimeResp.GetItem())
	}
	if alHits.Load() != 0 || malHits.Load() != 0 {
		t.Fatalf("non-anime made upstream calls: anilist=%d mal=%d", alHits.Load(), malHits.Load())
	}

	// GetImages for season 2 maps SeasonNumber on both request and response records.
	s2 := int32(2)
	imgResp, err := ms.GetImages(ctx, &pluginv1.GetImagesRequest{
		ItemType:     "series",
		ProviderIds:  mustStruct(t, map[string]any{"tvdb": "70001"}),
		SeasonNumber: &s2,
	})
	if err != nil {
		t.Fatalf("GetImages(s2) error = %v", err)
	}
	imgs := imgResp.GetImages()
	if len(imgs) != 1 || imgs[0].GetUrl() != "https://s4.anilist.co/s2.jpg" || imgs[0].SeasonNumber == nil || imgs[0].GetSeasonNumber() != 2 {
		t.Fatalf("GetImages(s2) = %+v, want season 2 poster", imgs)
	}
}

func TestGetMetadataGRPCStatusCodes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		entries   []*pluginv1.ConfigEntry
		alStatus  int
		alBody    string
		malStatus int
		malBody   string
		wantCode  codes.Code
	}{
		{
			name:     "AniList 429 -> ResourceExhausted",
			alStatus: http.StatusTooManyRequests,
			alBody:   `{}`,
			wantCode: codes.ResourceExhausted,
		},
		{
			name:     "AniList 503 -> Unavailable",
			alStatus: http.StatusServiceUnavailable,
			alBody:   `down`,
			wantCode: codes.Unavailable,
		},
		{
			name:     "AniList garbled JSON -> Internal",
			alStatus: http.StatusOK,
			alBody:   `<html>nope</html>`,
			wantCode: codes.Internal,
		},
		{
			name: "MAL 401 rejected client ID -> Unauthenticated",
			entries: []*pluginv1.ConfigEntry{{
				Key:   "sources",
				Value: mustStruct(t, map[string]any{"anilist": false, "mal_client_id": "bad-id"}),
			}},
			alStatus:  http.StatusOK,
			alBody:    `{}`,
			malStatus: http.StatusUnauthorized,
			malBody:   `{"error":"invalid_client"}`,
			wantCode:  codes.Unauthenticated,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ms, _, _ := newTestMetadataServer(t, tt.alStatus, tt.alBody, tt.malStatus, tt.malBody)
			if err := ms.configure(context.Background(), tt.entries); err != nil {
				t.Fatalf("configure() error = %v", err)
			}
			_, err := ms.GetMetadata(context.Background(), &pluginv1.GetMetadataRequest{
				ItemType:    "movie",
				ProviderIds: mustStruct(t, map[string]any{"tmdb": "90100"}),
			})
			if got := status.Code(err); got != tt.wantCode {
				t.Fatalf("GetMetadata() status = %v (%v), want %v", got, err, tt.wantCode)
			}
		})
	}

	// Direct and wrapped context errors map to Canceled / DeadlineExceeded.
	if got := status.Code(lookupStatus(context.Canceled)); got != codes.Canceled {
		t.Fatalf("lookupStatus(context.Canceled) = %v, want Canceled", got)
	}
	if got := status.Code(lookupStatus(fmt.Errorf("upstream: %w", context.DeadlineExceeded))); got != codes.DeadlineExceeded {
		t.Fatalf("lookupStatus(wrapped DeadlineExceeded) = %v, want DeadlineExceeded", got)
	}

	t.Run("caller canceled context -> Canceled", func(t *testing.T) {
		t.Parallel()
		ms, _, _ := newTestMetadataServer(t, http.StatusOK, `{}`, http.StatusNotFound, "")
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := ms.GetMetadata(ctx, &pluginv1.GetMetadataRequest{
			ItemType:    "movie",
			ProviderIds: mustStruct(t, map[string]any{"tmdb": "90100"}),
		})
		if got := status.Code(err); got != codes.Canceled {
			t.Fatalf("GetMetadata(canceled) status = %v (%v), want %v", got, err, codes.Canceled)
		}
	})
}

func TestConfigFromEntries(t *testing.T) {
	t.Parallel()

	// Empty entries yield zero-setup defaults.
	def := configFromEntries(nil)
	if def.PreferRetries || !def.EnableAniList || def.EnableJikan || def.MALClientID != "" || !def.IncludeTags || def.MinTagRank != 60 || !def.HideSpoilerTags || def.MaxTags != 15 || def.MultiSeasonRating != provider.MultiSeasonWeighted {
		t.Fatalf("unexpected defaults: %+v", def)
	}

	// Custom entries including trimming, range clamping, and nil entry skipping.
	entries := []*pluginv1.ConfigEntry{
		nil,
		{Key: "unknown", Value: mustStruct(t, map[string]any{"anilist": false})},
		{
			Key: "sources",
			Value: mustStruct(t, map[string]any{
				"anilist":        false,
				"mal_jikan":      true,
				"prefer_retries": true,
				"mal_client_id":  "  client-123  ",
			}),
		},
		{
			Key: "enrichment",
			Value: mustStruct(t, map[string]any{
				"include_tags":        false,
				"min_tag_rank":        float64(150), // clamped to 100
				"hide_spoiler_tags":   false,
				"max_tags":            float64(-5), // clamped to 0
				"include_studios":     false,
				"include_artwork":     false,
				"include_people":      false,
				"include_trailers":    false,
				"multi_season_rating": "first_season",
			}),
		},
	}
	got := configFromEntries(entries)
	want := provider.Config{
		PreferRetries:     true,
		EnableAniList:     false,
		EnableJikan:       true,
		MALClientID:       "client-123",
		IncludeTags:       false,
		MinTagRank:        100,
		HideSpoilerTags:   false,
		MaxTags:           0,
		IncludeStudios:    false,
		IncludeArtwork:    false,
		IncludePeople:     false,
		IncludeTrailers:   false,
		MultiSeasonRating: provider.MultiSeasonFirstSeason,
	}
	if got != want {
		t.Fatalf("configFromEntries() = %+v, want %+v", got, want)
	}
}

func TestUnsupportedRPCsAndImageResolvers(t *testing.T) {
	t.Parallel()

	ms, alHits, malHits := newTestMetadataServer(t, http.StatusOK, `{"data":{"Page":{"media":[]}}}`, http.StatusOK, `{}`)
	ctx := context.Background()
	ids := mustStruct(t, map[string]any{"tvdb": "70001"})

	searchResp, err := ms.Search(ctx, &pluginv1.SearchMetadataRequest{Query: "Black Knight", ItemType: "series"})
	if err != nil || len(searchResp.GetResults()) != 0 {
		t.Fatalf("Search() = (%+v, %v), want empty", searchResp, err)
	}
	seasonsResp, err := ms.GetSeasons(ctx, &pluginv1.GetSeasonsRequest{ProviderIds: ids})
	if err != nil || len(seasonsResp.GetSeasons()) != 0 {
		t.Fatalf("GetSeasons() = (%+v, %v), want empty", seasonsResp, err)
	}
	episodesResp, err := ms.GetEpisodes(ctx, &pluginv1.GetEpisodesRequest{ProviderIds: ids, SeasonNumber: 1})
	if err != nil || len(episodesResp.GetEpisodes()) != 0 {
		t.Fatalf("GetEpisodes() = (%+v, %v), want empty", episodesResp, err)
	}
	personResp, err := ms.GetPersonDetail(ctx, &pluginv1.GetPersonDetailRequest{ProviderIds: ids})
	if err != nil || personResp.GetPerson() != nil {
		t.Fatalf("GetPersonDetail() = (%+v, %v), want empty", personResp, err)
	}

	singleOK, err := ms.ResolveImageURL(ctx, &pluginv1.ResolveImageURLRequest{Path: "https://s4.anilist.co/poster.jpg"})
	if err != nil || singleOK.GetUrl() != "https://s4.anilist.co/poster.jpg" {
		t.Fatalf("ResolveImageURL(https) = (%q, %v)", singleOK.GetUrl(), err)
	}
	trimmedOK, err := ms.ResolveImageURL(ctx, &pluginv1.ResolveImageURLRequest{Path: "  https://s4.anilist.co/trimmed.jpg  "})
	if err != nil || trimmedOK.GetUrl() != "https://s4.anilist.co/trimmed.jpg" {
		t.Fatalf("ResolveImageURL(trimmed https) = (%q, %v)", trimmedOK.GetUrl(), err)
	}

	invalidURLs := []string{
		"",
		"anime://poster.jpg",
		"http://insecure.example/b.jpg",
		"javascript:alert(1)",
		"relative.jpg",
		"https://",
		"https:///etc/passwd",
		"https://:443/a.jpg",
		"https://user:pass@example.com/a.jpg",
		"https://example.com/a.jpg\r\nX-Injected: 1",
		"https://example.com/a\x00.jpg",
		"https://example.com/a\x7f.jpg",
	}
	for _, raw := range invalidURLs {
		resp, err := ms.ResolveImageURL(ctx, &pluginv1.ResolveImageURLRequest{Path: raw})
		if err != nil || resp.GetUrl() != "" {
			t.Fatalf("ResolveImageURL(%q) = (%q, %v), want empty", raw, resp.GetUrl(), err)
		}
	}

	batchPaths := append([]string{"https://s4.anilist.co/a.jpg"}, invalidURLs...)
	batch, err := ms.ResolveImageURLs(ctx, &pluginv1.ResolveImageURLsRequest{Paths: batchPaths})
	if err != nil {
		t.Fatalf("ResolveImageURLs() error = %v", err)
	}
	wantURLs := map[string]string{"https://s4.anilist.co/a.jpg": "https://s4.anilist.co/a.jpg"}
	if !reflect.DeepEqual(batch.GetUrls(), wantURLs) {
		t.Fatalf("ResolveImageURLs() = %v, want %v", batch.GetUrls(), wantURLs)
	}

	if alHits.Load() != 0 || malHits.Load() != 0 {
		t.Fatalf("unsupported RPCs made upstream calls: anilist=%d mal=%d", alHits.Load(), malHits.Load())
	}
}

func TestGetMetadataBoundsUpstreamErrorText(t *testing.T) {
	t.Parallel()
	server, _, _ := newTestMetadataServer(t, http.StatusOK,
		`{"errors":[{"status":500,"message":"`+strings.Repeat("x", 1<<16)+`"}]}`, http.StatusOK, `{}`)
	_, err := server.GetMetadata(t.Context(), &pluginv1.GetMetadataRequest{
		ItemType: "movie", ProviderIds: mustStruct(t, map[string]any{"tmdb": "90100"}),
	})
	got := status.Convert(err)
	if got.Code() != codes.Unavailable || len(got.Message()) > 1024 {
		t.Fatalf("status = %v with a %d byte message, want Unavailable and at most 1024", got.Code(), len(got.Message()))
	}
}
