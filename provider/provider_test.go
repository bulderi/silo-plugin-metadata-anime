package provider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
	"time"
)

func newMockProviderHarness(t *testing.T, anilistByID map[int]map[string]any, malHandler http.HandlerFunc) (*Client, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	return newMockProviderWithMapping(t, testFribbJSON, anilistByID, malHandler)
}

func newMockProviderWithMapping(t *testing.T, mapping string, anilistByID map[int]map[string]any, malHandler http.HandlerFunc) (*Client, *atomic.Int32, *atomic.Int32) {
	t.Helper()

	mappingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(mapping))
	}))
	t.Cleanup(mappingSrv.Close)

	var anilistHits atomic.Int32
	anilistSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		anilistHits.Add(1)
		var req struct {
			Variables struct {
				IDs []int `json:"ids"`
			} `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		media := make([]map[string]any, 0, len(req.Variables.IDs))
		for _, id := range req.Variables.IDs {
			if m, ok := anilistByID[id]; ok {
				media = append(media, m)
			}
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
	t.Cleanup(anilistSrv.Close)

	var malHits atomic.Int32
	malSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		malHits.Add(1)
		if malHandler != nil {
			malHandler(w, r)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(malSrv.Close)

	mapper := testMapper(
		WithMappingURL(mappingSrv.URL),
		WithMappingCachePath(""),
		WithMappingMinEntries(1),
	)
	alClient := testAniList(
		WithAniListEndpoint(anilistSrv.URL),
		WithAniListBatchWindow(5*time.Millisecond),
	)
	malClient := testMAL(
		WithJikanBaseURL(malSrv.URL),
		WithMALBaseURL(malSrv.URL),
	)
	client := NewClient("test", nil)
	client.mapper, client.anilist, client.mal = mapper, alClient, malClient
	return client, &anilistHits, &malHits
}

func sampleMultiSeasonAniList() map[int]map[string]any {
	return map[int]map[string]any{
		2001: {
			"id":              2001,
			"idMal":           3001,
			"format":          "TV",
			"status":          "FINISHED",
			"seasonYear":      2020,
			"startDate":       map[string]any{"year": 2020, "month": 10, "day": 3},
			"endDate":         map[string]any{"year": 2021, "month": 3, "day": 27},
			"duration":        24,
			"episodes":        24,
			"countryOfOrigin": "JP",
			"averageScore":    80,
			"popularity":      500000,
			"stats": map[string]any{
				"scoreDistribution": []map[string]any{
					{"score": 80, "amount": 1000},
				},
			},
			"title": map[string]any{
				"romaji":  "Kuro no Kishi",
				"english": "Black Knight",
				"native":  "黒の騎士",
			},
			"synonyms":    []string{"BK", "KuroKishi"},
			"description": "A story about <i>knights</i>.<br><br>Season one synopsis. (Source: AniList)",
			"genres":      []string{"Action", "Fantasy"},
			"tags": []map[string]any{
				{"name": "Shounen", "rank": 92, "isGeneralSpoiler": false, "isMediaSpoiler": false},
				{"name": "Swordplay", "rank": 85, "isGeneralSpoiler": false, "isMediaSpoiler": false},
				{"name": "Secret Betrayal", "rank": 95, "isGeneralSpoiler": false, "isMediaSpoiler": true},
				{"name": "Low Relevance", "rank": 40, "isGeneralSpoiler": false, "isMediaSpoiler": false},
			},
			"studios": map[string]any{
				"edges": []map[string]any{
					{"isMain": true, "node": map[string]any{"name": "MAPPA", "isAnimationStudio": true}},
					{"isMain": false, "node": map[string]any{"name": "Aniplex", "isAnimationStudio": false}},
				},
			},
			"coverImage": map[string]any{
				"extraLarge": "https://s4.anilist.co/file/s1-xl.jpg",
				"large":      "https://s4.anilist.co/file/s1-lg.jpg",
			},
			"bannerImage": "https://s4.anilist.co/file/s1-banner.jpg",
			"trailer":     map[string]any{"id": "ytS1Trailer", "site": "youtube"},
			"characters": map[string]any{
				"edges": []map[string]any{
					{
						"role": "MAIN",
						"node": map[string]any{"name": map[string]any{"full": "Ren"}},
						"voiceActors": []map[string]any{
							{
								"name":  map[string]any{"full": "Yuki Kaji"},
								"image": map[string]any{"large": "https://s4.anilist.co/va1.jpg"},
							},
						},
					},
				},
			},
			"staff": map[string]any{
				"edges": []map[string]any{
					{
						"role": "Director",
						"node": map[string]any{"name": map[string]any{"full": "Taro Director"}, "image": map[string]any{"large": "https://s4.anilist.co/dir1.jpg"}},
					},
					{
						"role": "Original Creator",
						"node": map[string]any{"name": map[string]any{"full": "Hana Author"}},
					},
					{
						"role": "Music",
						"node": map[string]any{"name": map[string]any{"full": "Ken Composer"}},
					},
					{
						"role": "Key Animation",
						"node": map[string]any{"name": map[string]any{"full": "Ignored Staff"}},
					},
				},
			},
		},
		2002: {
			"id":              2002,
			"idMal":           3002,
			"format":          "TV",
			"status":          "FINISHED",
			"seasonYear":      2022,
			"startDate":       map[string]any{"year": 2022, "month": 4, "day": 10},
			"endDate":         map[string]any{"year": 2022, "month": 9, "day": 25},
			"countryOfOrigin": "JP",
			"averageScore":    90,
			"popularity":      600000,
			"stats": map[string]any{
				"scoreDistribution": []map[string]any{
					{"score": 90, "amount": 3000},
				},
			},
			"title": map[string]any{
				"romaji":  "Kuro no Kishi 2nd Season",
				"english": "Black Knight Season 2",
			},
			"tags": []map[string]any{
				{"name": "Time Manipulation", "rank": 88, "isGeneralSpoiler": false, "isMediaSpoiler": false},
				{"name": "Swordplay", "rank": 91, "isGeneralSpoiler": false, "isMediaSpoiler": false},
				{"name": "Secret Betrayal", "rank": 90, "isGeneralSpoiler": false, "isMediaSpoiler": false}, // spoiler in S1 must still hide it
				{"name": "Plot Twist", "rank": 80, "isGeneralSpoiler": true, "isMediaSpoiler": false},
			},
			"studios": map[string]any{
				"edges": []map[string]any{
					{"isMain": true, "node": map[string]any{"name": "ufotable", "isAnimationStudio": true}},
					{"isMain": false, "node": map[string]any{"name": "CloverWorks", "isAnimationStudio": true}},
				},
			},
			"coverImage": map[string]any{
				"extraLarge": "https://s4.anilist.co/file/s2-xl.jpg",
			},
			"bannerImage": "https://s4.anilist.co/file/s2-banner.jpg",
			"trailer":     map[string]any{"id": "ytS2Trailer", "site": "youtube"},
		},
		2003: {
			"id":              2003,
			"idMal":           3003,
			"format":          "ONA",
			"status":          "RELEASING",
			"seasonYear":      2024,
			"startDate":       map[string]any{"year": 2024, "month": 1, "day": 7},
			"countryOfOrigin": "JP",
			"averageScore":    0, // unrated upcoming/airing season should not drag score down
			"coverImage": map[string]any{
				"large": "https://s4.anilist.co/file/s3-lg.jpg",
			},
		},
		2100: {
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
				"scoreDistribution": []map[string]any{
					{"score": 86, "amount": 180000},
				},
			},
			"title": map[string]any{
				"romaji":  "Mononoke Hime",
				"english": "Princess Mononoke",
				"native":  "もののけ姫",
			},
			"description": "Forest spirits and ironworks.",
			"genres":      []string{"Action", "Adventure", "Fantasy"},
			"tags": []map[string]any{
				{"name": "Environmental", "rank": 94},
				{"name": "Historical", "rank": 82},
			},
			"studios": map[string]any{
				"edges": []map[string]any{
					{"isMain": true, "node": map[string]any{"name": "Studio Ghibli", "isAnimationStudio": true}},
				},
			},
			"coverImage": map[string]any{
				"extraLarge": "https://s4.anilist.co/file/movie-xl.jpg",
			},
			"bannerImage": "https://s4.anilist.co/file/movie-banner.jpg",
		},
	}
}

func TestClientMultiSeasonSeriesWeightedAndFirstSeason(t *testing.T) {
	t.Parallel()
	client, alHits, malHits := newMockProviderHarness(t, sampleMultiSeasonAniList(), nil)
	ctx := context.Background()

	// Default config: AniList weighted across seasons, hide spoilers, min rank 60, max tags 15.
	got, err := client.GetMetadata(ctx, Request{
		ContentType: "series",
		ExternalIDs: map[string]string{"tvdb": "70001"},
	})
	if err != nil {
		t.Fatalf("GetMetadata(series) error = %v", err)
	}
	if got == nil {
		t.Fatal("GetMetadata(series) returned nil")
	}
	if alHits.Load() != 1 || malHits.Load() != 0 {
		t.Fatalf("hits anilist=%d mal=%d, want 1 and 0", alHits.Load(), malHits.Load())
	}

	// Weighted score: (80*1000 + 90*3000) / 4000 = 87.5, total votes = 4000.
	wantRating := RatingSource{Score: 87.5, Votes: 4000}
	if got.RatingSources[RatingSourceAniList] != wantRating {
		t.Fatalf("AniList weighted rating = %+v, want %+v", got.RatingSources[RatingSourceAniList], wantRating)
	}
	if _, hasMAL := got.RatingSources[RatingSourceMyAnimeList]; hasMAL {
		t.Fatal("unexpected MAL rating when MAL sources are disabled")
	}

	// Studios unioned across seasons (main animation studios first, then supporting, no producer).
	if want := []string{"MAPPA", "ufotable", "CloverWorks"}; !reflect.DeepEqual(got.Studios, want) {
		t.Fatalf("Studios = %v, want %v", got.Studios, want)
	}

	// Tags filtered by min_rank >= 60, spoilers hidden across seasons, sorted descending by best rank.
	if want := []string{"Shounen", "Swordplay", "Time Manipulation"}; !reflect.DeepEqual(got.Keywords, want) {
		t.Fatalf("Keywords = %v, want %v", got.Keywords, want)
	}

	// Cleaned description and dates/status.
	if got.Overview != "A story about knights.\n\nSeason one synopsis." {
		t.Fatalf("Overview = %q", got.Overview)
	}
	if got.FirstAirDate != "2020-10-03" || got.ShowStatus != "Continuing" || got.LastAirDate != "" {
		t.Fatalf("series dates/status: first=%q last=%q status=%q", got.FirstAirDate, got.LastAirDate, got.ShowStatus)
	}
	if got.ReleaseDate != "" || got.Runtime != 0 {
		t.Fatalf("series should not set ReleaseDate (%q) or Runtime (%d)", got.ReleaseDate, got.Runtime)
	}
	if got.OriginalTitle != "黒の騎士" || got.OriginalLanguage != "ja" {
		t.Fatalf("origin fields: orig=%q lang=%q", got.OriginalTitle, got.OriginalLanguage)
	}
	if got.PosterURL != "https://s4.anilist.co/file/s1-xl.jpg" {
		t.Fatalf("artwork: poster=%q", got.PosterURL)
	}
	if len(got.People) != 4 {
		t.Fatalf("People len = %d (%+v), want 4 (1 VA + director + creator + composer)", len(got.People), got.People)
	}
	if len(got.Videos) != 2 {
		t.Fatalf("Videos len = %d (%+v), want 2 trailers", len(got.Videos), got.Videos)
	}

	// Switch to first_season rating mode, allow spoilers, and limit max_tags to 2.
	cfg := DefaultConfig()
	cfg.MultiSeasonRating = MultiSeasonFirstSeason
	cfg.HideSpoilerTags = false
	cfg.MaxTags = 2
	client.SetConfig(cfg)

	gotFirst, err := client.GetMetadata(ctx, Request{
		ContentType: "series",
		ExternalIDs: map[string]string{"tvdb": "70001"},
	})
	if err != nil {
		t.Fatalf("GetMetadata(first_season) error = %v", err)
	}
	if want := (RatingSource{Score: 80, Votes: 1000}); gotFirst.RatingSources[RatingSourceAniList] != want {
		t.Fatalf("first_season rating = %+v, want %+v", gotFirst.RatingSources[RatingSourceAniList], want)
	}
	if want := []string{"Secret Betrayal", "Shounen"}; !reflect.DeepEqual(gotFirst.Keywords, want) {
		t.Fatalf("unhidden top-2 Keywords = %v, want %v", gotFirst.Keywords, want)
	}
}

func TestClientAnimeMovieWithAniListAndMAL(t *testing.T) {
	t.Parallel()

	malHandler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"data": {
				"mal_id": 3100,
				"title": "Mononoke Hime",
				"score": 8.67,
				"scored_by": 910000,
				"year": 1997
			}
		}`))
	}
	client, alHits, malHits := newMockProviderHarness(t, sampleMultiSeasonAniList(), malHandler)
	cfg := DefaultConfig()
	cfg.EnableJikan = true
	client.SetConfig(cfg)

	got, err := client.GetMetadata(context.Background(), Request{
		ContentType: "movie",
		ExternalIDs: map[string]string{"tmdb": "90100"},
	})
	if err != nil {
		t.Fatalf("GetMetadata(movie) error = %v", err)
	}
	if got == nil {
		t.Fatal("GetMetadata(movie) returned nil")
	}
	if alHits.Load() != 1 || malHits.Load() != 1 {
		t.Fatalf("hits anilist=%d mal=%d, want 1 and 1", alHits.Load(), malHits.Load())
	}
	if got.ReleaseDate != "1997-07-12" || got.Runtime != 134 || got.Year != 1997 {
		t.Fatalf("movie release=%q runtime=%d year=%d", got.ReleaseDate, got.Runtime, got.Year)
	}
	if got.FirstAirDate != "" || got.ShowStatus != "" {
		t.Fatalf("movie should not set series fields: first=%q status=%q", got.FirstAirDate, got.ShowStatus)
	}
	if want := (RatingSource{Score: 86, Votes: 180000}); got.RatingSources[RatingSourceAniList] != want {
		t.Fatalf("AniList movie rating = %+v, want %+v", got.RatingSources[RatingSourceAniList], want)
	}
	if want := (RatingSource{Score: 86.7, Votes: 910000}); got.RatingSources[RatingSourceMyAnimeList] != want {
		t.Fatalf("MAL movie rating = %+v, want %+v", got.RatingSources[RatingSourceMyAnimeList], want)
	}
	if want := []string{"Studio Ghibli"}; !reflect.DeepEqual(got.Studios, want) {
		t.Fatalf("Studios = %v, want %v", got.Studios, want)
	}
}

func TestClientGetImagesPerSeasonAndSeries(t *testing.T) {
	t.Parallel()
	client, _, _ := newMockProviderHarness(t, sampleMultiSeasonAniList(), nil)
	ctx := context.Background()

	// Series-level GetImages returns primary poster+banner plus season 2 & 3 posters tagged with SeasonNumber.
	allImgs, err := client.GetImages(ctx, ImageRequest{
		ContentType: "series",
		ExternalIDs: map[string]string{"tvdb": "70001"},
	})
	if err != nil {
		t.Fatalf("GetImages(series) error = %v", err)
	}
	if len(allImgs) != 4 {
		t.Fatalf("len(allImgs) = %d (%+v), want 4 (s1 poster, s1 banner, s2 poster, s3 poster)", len(allImgs), allImgs)
	}
	if allImgs[0].Kind != "poster" || allImgs[0].URL != "https://s4.anilist.co/file/s1-xl.jpg" || allImgs[0].SeasonNumber != nil {
		t.Fatalf("allImgs[0] = %+v", allImgs[0])
	}
	if allImgs[1].Kind != "banner" || allImgs[1].URL != "https://s4.anilist.co/file/s1-banner.jpg" || allImgs[1].SeasonNumber != nil {
		t.Fatalf("allImgs[1] = %+v", allImgs[1])
	}
	if allImgs[2].SeasonNumber == nil || *allImgs[2].SeasonNumber != 2 || allImgs[2].URL != "https://s4.anilist.co/file/s2-xl.jpg" {
		t.Fatalf("allImgs[2] = %+v, want season 2 poster", allImgs[2])
	}
	if allImgs[3].SeasonNumber == nil || *allImgs[3].SeasonNumber != 3 || allImgs[3].URL != "https://s4.anilist.co/file/s3-lg.jpg" {
		t.Fatalf("allImgs[3] = %+v, want season 3 poster", allImgs[3])
	}

	// Specific season 2 request returns only season 2 poster tagged with SeasonNumber=2
	// (no banner, matching Silo's FetchSeasonImages contract).
	s2 := 2
	s2Imgs, err := client.GetImages(ctx, ImageRequest{
		ContentType:  "series",
		ExternalIDs:  map[string]string{"tvdb": "70001"},
		SeasonNumber: &s2,
	})
	if err != nil {
		t.Fatalf("GetImages(series s2) error = %v", err)
	}
	if len(s2Imgs) != 1 || s2Imgs[0].Kind != "poster" || s2Imgs[0].URL != "https://s4.anilist.co/file/s2-xl.jpg" || s2Imgs[0].SeasonNumber == nil || *s2Imgs[0].SeasonNumber != 2 {
		t.Fatalf("s2Imgs = %+v, want only season 2 poster", s2Imgs)
	}

	// Unmapped season number returns empty (no un-tagged series fallback).
	s9 := 9
	s9Imgs, err := client.GetImages(ctx, ImageRequest{
		ContentType:  "series",
		ExternalIDs:  map[string]string{"tvdb": "70001"},
		SeasonNumber: &s9,
	})
	if err != nil {
		t.Fatalf("GetImages(series s9) error = %v", err)
	}
	if len(s9Imgs) != 0 {
		t.Fatalf("s9Imgs = %+v, want empty for unmapped season", s9Imgs)
	}

	// Disabling IncludeArtwork suppresses GetImages completely.
	cfg := DefaultConfig()
	cfg.IncludeArtwork = false
	client.SetConfig(cfg)
	disabledImgs, err := client.GetImages(ctx, ImageRequest{
		ContentType: "series",
		ExternalIDs: map[string]string{"tvdb": "70001"},
	})
	if err != nil || len(disabledImgs) != 0 {
		t.Fatalf("GetImages(disabled) = (%+v, %v), want empty", disabledImgs, err)
	}
}

func TestClientGetImagesSeasonWithMALOnlyAndRatingWeightingSeparation(t *testing.T) {
	t.Parallel()

	malHandler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"data": {
				"mal_id": 3002,
				"title": "Black Knight S2",
				"images": {"jpg": {"large_image_url": "https://cdn.myanimelist.net/s2.jpg"}}
			}
		}`))
	}
	client, _, _ := newMockProviderHarness(t, nil, malHandler)
	cfg := DefaultConfig()
	cfg.EnableAniList = false
	cfg.EnableJikan = true
	client.SetConfig(cfg)

	s2 := 2
	imgs, err := client.GetImages(context.Background(), ImageRequest{
		ContentType:  "series",
		ExternalIDs:  map[string]string{"tvdb": "70001"},
		SeasonNumber: &s2,
	})
	if err != nil {
		t.Fatalf("GetImages(MAL-only s2) error = %v", err)
	}
	if len(imgs) != 1 || imgs[0].URL != "https://cdn.myanimelist.net/s2.jpg" || imgs[0].SeasonNumber == nil || *imgs[0].SeasonNumber != 2 {
		t.Fatalf("MAL-only s2 imgs = %+v, want season 2 MAL poster", imgs)
	}

	// aggregateAniListRating must not mix vote counts with popularity when one season lacks scoreDistribution.
	s1 := &AniListMedia{
		AverageScore: 90,
		Popularity:   100000,
		Stats: &AniListStat{ScoreDistribution: []struct {
			Amount int `json:"amount"`
		}{{Amount: 50000}}},
	}
	s2NoStats := &AniListMedia{
		AverageScore: 50,
		Popularity:   500000, // huge popularity, no vote distribution
	}
	score, votes := aggregateAniListRating(s1, []*AniListMedia{s1, s2NoStats}, MultiSeasonWeighted)
	if score != 90 || votes != 50000 {
		t.Fatalf("aggregateAniListRating(mixed votes + popularity) = (%v, %d), want (90, 50000)", score, votes)
	}
}

func TestClientGetImagesPropagatesMALAuthFailureAfterAniListSuccess(t *testing.T) {
	t.Parallel()

	malHandler := func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
	}
	client, _, _ := newMockProviderHarness(t, sampleMultiSeasonAniList(), malHandler)
	cfg := DefaultConfig()
	cfg.MALClientID = "bad-key"
	client.SetConfig(cfg)

	if _, err := client.GetImages(context.Background(), ImageRequest{
		ContentType: "series",
		ExternalIDs: map[string]string{"tvdb": "70001"},
	}); !errors.Is(err, ErrKeyRejected) {
		t.Fatalf("GetImages(AniList ok + MAL 401) error = %v, want ErrKeyRejected", err)
	}

	s2 := 2
	if _, err := client.GetImages(context.Background(), ImageRequest{
		ContentType:  "series",
		ExternalIDs:  map[string]string{"tvdb": "70001"},
		SeasonNumber: &s2,
	}); !errors.Is(err, ErrKeyRejected) {
		t.Fatalf("GetImages(season 2, AniList ok + MAL 401) error = %v, want ErrKeyRejected", err)
	}
}

func TestClientMissingPrimarySeason(t *testing.T) {
	t.Parallel()
	const mapping = `[
		{"type":"TV","tvdb_id":70001,"anilist_id":2001,"season":{"tvdb":1}},
		{"type":"TV","tvdb_id":70001,"anilist_id":2002,"season":{"tvdb":2}}
	]`
	seasons := sampleMultiSeasonAniList()
	media := map[int]map[string]any{2002: seasons[2002]}
	media[2002]["description"] = "Second season synopsis."
	media[2002]["genres"] = []string{"Drama"}
	media[2002]["staff"] = seasons[2001]["staff"]
	req := Request{ContentType: "series", ExternalIDs: map[string]string{"tvdb": "70001"}}
	client, _, malHits := newMockProviderWithMapping(t, mapping, media, nil)
	cfg := DefaultConfig()
	cfg.EnableJikan = true
	for _, mode := range []string{MultiSeasonWeighted, MultiSeasonFirstSeason} {
		cfg.MultiSeasonRating = mode
		client.SetConfig(cfg)
		got, err := client.GetMetadata(t.Context(), req)
		if err != nil || got == nil {
			t.Fatalf("%s: GetMetadata = %+v, %v", mode, got, err)
		}
		if got.OriginalTitle != "" || got.Year != 0 || got.FirstAirDate != "" || got.PosterURL != "" ||
			len(got.TitleAliases) != 0 || got.OriginalLanguage != "" || got.Overview != "" ||
			got.OverviewLanguage != "" || len(got.Genres) != 0 || len(got.People) != 0 {
			t.Errorf("%s: later season supplied primary fields: %+v", mode, got)
		}
		rating, ok := got.RatingSources[RatingSourceAniList]
		if mode == MultiSeasonWeighted && rating != (RatingSource{Score: 90, Votes: 3000}) || mode == MultiSeasonFirstSeason && ok {
			t.Errorf("%s: unexpected ratings: %+v", mode, got.RatingSources)
		}
		if len(got.Studios) == 0 || len(got.Keywords) == 0 || len(got.Videos) != 1 || got.ShowStatus != "Ended" || got.LastAirDate != "2022-09-25" {
			t.Errorf("%s: missing aggregate data: %+v", mode, got)
		}
	}
	if malHits.Load() != 0 {
		t.Error("queried MAL using a later season's ID")
	}

	mapped, _, _ := newMockProviderHarness(t, media, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/anime/3001" {
			t.Errorf("unexpected MAL path %q", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"data":{"mal_id":3001,"title":"Primary","year":2020}}`))
	})
	mapped.SetConfig(cfg)
	got, err := mapped.GetMetadata(t.Context(), req)
	if err != nil || got == nil || got.OriginalTitle != "Primary" || got.Year != 2020 {
		t.Fatalf("expected mapped MAL fallback, got %+v, %v", got, err)
	}
}

func TestClientUsesPrimaryAniListMALID(t *testing.T) {
	t.Parallel()
	const mapping = `[
		{"type":"TV","tvdb_id":70001,"anilist_id":2001,"season":{"tvdb":1}},
		{"type":"TV","tvdb_id":70001,"anilist_id":2002,"season":{"tvdb":2}}
	]`
	client, _, hits := newMockProviderWithMapping(t, mapping, sampleMultiSeasonAniList(), func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/anime/3001" {
			t.Errorf("unexpected MAL path %q", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"data":{"mal_id":3001,"score":8.5}}`))
	})
	cfg := DefaultConfig()
	cfg.EnableJikan = true
	client.SetConfig(cfg)
	got, err := client.GetMetadata(t.Context(), Request{
		ContentType: "series",
		ExternalIDs: map[string]string{"tvdb": "70001"},
	})
	if err != nil || got == nil || hits.Load() != 1 || got.RatingSources[RatingSourceMyAnimeList].Score != 85 {
		t.Fatalf("expected one primary MAL lookup and rating, got %d calls, %+v, %v", hits.Load(), got, err)
	}
}

func TestClientImagesWithoutPrimaryAniListID(t *testing.T) {
	t.Parallel()
	const mapping = `[
		{"type":"TV","tvdb_id":70001,"mal_id":3001,"season":{"tvdb":1}},
		{"type":"TV","tvdb_id":70001,"anilist_id":2002,"season":{"tvdb":2}}
	]`
	client, _, _ := newMockProviderWithMapping(t, mapping, sampleMultiSeasonAniList(), nil)
	images, err := client.GetImages(t.Context(), ImageRequest{
		ContentType: "series",
		ExternalIDs: map[string]string{"tvdb": "70001"},
	})
	if err != nil || len(images) != 0 {
		t.Fatalf("a later season's poster could become the series', got %+v, %v", images, err)
	}
	// Nor does a banner make a later poster safe.
	banner := sampleMultiSeasonAniList()
	delete(banner[2001], "coverImage")
	bannerOnly, _, _ := newMockProviderHarness(t, banner, nil)
	images, err = bannerOnly.GetImages(t.Context(), ImageRequest{ContentType: "series", ExternalIDs: map[string]string{"tvdb": "70001"}})
	if err != nil || len(images) != 1 || images[0].Kind != "banner" {
		t.Fatalf("expected only the banner, got %+v, %v", images, err)
	}
	// With a poster from MAL, the later season's is safe to offer.
	withMAL, _, _ := newMockProviderWithMapping(t, mapping, sampleMultiSeasonAniList(), func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"mal_id":3001,"images":{"jpg":{"large_image_url":"https://example.org/s1.jpg"}}}}`))
	})
	cfg := DefaultConfig()
	cfg.EnableJikan = true
	withMAL.SetConfig(cfg)
	images, err = withMAL.GetImages(t.Context(), ImageRequest{ContentType: "series", ExternalIDs: map[string]string{"tvdb": "70001"}})
	if err != nil || len(images) != 2 || images[0].SeasonNumber != nil || images[1].SeasonNumber == nil {
		t.Fatalf("expected MAL's poster before the season 2 poster, got %+v, %v", images, err)
	}
	season := 2
	images, err = client.GetImages(t.Context(), ImageRequest{
		ContentType:  "series",
		ExternalIDs:  map[string]string{"tvdb": "70001"},
		SeasonNumber: &season,
	})
	if err != nil || len(images) != 1 || images[0].SeasonNumber == nil || *images[0].SeasonNumber != 2 {
		t.Fatalf("expected the season 2 poster on request, got %+v, %v", images, err)
	}
}

func TestSeriesPremiereWithPartialPrimaryDate(t *testing.T) {
	t.Parallel()
	primary := &AniListMedia{StartDate: AniListDate{Year: 2020, Month: 10}}
	later := &AniListMedia{StartDate: AniListDate{Year: 2022, Month: 4, Day: 10}}
	entries := []*AniListMedia{primary, later}
	got := buildResult(contentKindSeries, primary, entries, nil, seasonCoverage{last: true}, DefaultConfig())
	if got.Year != 2020 || got.FirstAirDate != "" {
		t.Errorf("partial premiere: year=%d date=%q", got.Year, got.FirstAirDate)
	}
	mal := &MALMedia{StartDate: "2020-10-03"}
	got = buildResult(contentKindSeries, primary, entries, mal, seasonCoverage{last: true}, DefaultConfig())
	if got.FirstAirDate != mal.StartDate {
		t.Errorf("expected MAL premiere, got %q", got.FirstAirDate)
	}
}

// The MAL record is season 1's, which says nothing about how a longer series
// ended.
func TestSeriesEndComesFromTheLastSeason(t *testing.T) {
	t.Parallel()
	ended := &MALMedia{Score: 8, Status: "Finished Airing", EndDate: "2013-09-28"}
	airing := &MALMedia{Score: 8, Status: "Currently Airing"}
	season := func(status string, start int, end AniListDate) *AniListMedia {
		return &AniListMedia{Status: status, StartDate: AniListDate{Year: start}, EndDate: end}
	}
	full := season("FINISHED", 2013, AniListDate{2013, 9, 28})
	one, many, noLast := seasonCoverage{one: true, last: true}, seasonCoverage{last: true}, seasonCoverage{}
	for name, tc := range map[string]struct {
		seasons      seasonCoverage
		media        []*AniListMedia
		mal          *MALMedia
		status, last string
	}{
		"one season from MAL":               {one, nil, ended, "Ended", "2013-09-28"},
		"first of many ended, from MAL":     {many, nil, ended, "", ""},
		"first of many airing, from MAL":    {many, nil, airing, "Continuing", ""},
		"last season's day unknown":         {many, []*AniListMedia{full, season("FINISHED", 2017, AniListDate{Year: 2017})}, ended, "Ended", ""},
		"last season's end unknown":         {many, []*AniListMedia{full, season("FINISHED", 2017, AniListDate{})}, ended, "Ended", ""},
		"nothing known about a season":      {many, []*AniListMedia{full, season("FINISHED", 0, AniListDate{})}, ended, "Ended", ""},
		"two seasons in one year, one open": {many, []*AniListMedia{full, season("FINISHED", 2013, AniListDate{Year: 2013})}, ended, "Ended", ""},
		"early season's end unknown":        {many, []*AniListMedia{season("FINISHED", 1998, AniListDate{}), full}, ended, "Ended", "2013-09-28"},
		"early season's day unknown":        {many, []*AniListMedia{season("FINISHED", 1998, AniListDate{Year: 1998}), full}, ended, "Ended", "2013-09-28"},
		"canceled season never aired":       {many, []*AniListMedia{full, season("CANCELLED", 0, AniListDate{})}, ended, "Ended", "2013-09-28"},
		"seasons listed out of order":       {many, []*AniListMedia{full, season("FINISHED", 2012, AniListDate{2012, 1, 1})}, ended, "Ended", "2013-09-28"},
		"AniList knows no last season":      {noLast, []*AniListMedia{full}, ended, "", ""},
		"one season, MAL fills in the date": {one, []*AniListMedia{season("FINISHED", 2013, AniListDate{Year: 2013})}, ended, "Ended", "2013-09-28"},
	} {
		got := buildResult(contentKindSeries, nil, tc.media, tc.mal, tc.seasons, DefaultConfig())
		if got.ShowStatus != tc.status || got.LastAirDate != tc.last {
			t.Errorf("%s: status %q, last aired %q; want %q, %q", name, got.ShowStatus, got.LastAirDate, tc.status, tc.last)
		}
	}
}

func TestSeriesWithoutItsLastSeasonOnAniListHasNoEnd(t *testing.T) {
	t.Parallel()
	const mapping = `[
		{"type":"TV","tvdb_id":70001,"anilist_id":2001,"season":{"tvdb":1}},
		{"type":"TV","tvdb_id":70001,"mal_id":3002,"season":{"tvdb":2}}
	]`
	client, _, _ := newMockProviderWithMapping(t, mapping, sampleMultiSeasonAniList(), func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"mal_id":3001,"status":"Finished Airing","aired":{"to":"2021-03-27"}}}`))
	})
	for _, withMAL := range []bool{false, true} {
		cfg := DefaultConfig()
		cfg.EnableJikan = withMAL
		client.SetConfig(cfg)
		got, err := client.GetMetadata(t.Context(), Request{ContentType: "series", ExternalIDs: map[string]string{"tvdb": "70001"}})
		if err != nil || got == nil || got.ShowStatus != "" || got.LastAirDate != "" {
			t.Fatalf("with MAL %v: GetMetadata = %+v, %v; want no status or last air date", withMAL, got, err)
		}
	}
}

func TestStudiosListMainOnesFirst(t *testing.T) {
	t.Parallel()
	media := func(edges string) *AniListMedia {
		var m AniListMedia
		if err := json.Unmarshal([]byte(`{"studios":{"edges":[`+edges+`]}}`), &m); err != nil {
			t.Fatal(err)
		}
		return &m
	}
	const producer = `{"isMain":true,"node":{"name":"Producer"}}`
	first := media(producer + `,{"node":{"name":"Support","isAnimationStudio":true}},{"isMain":true,"node":{"name":"Main","isAnimationStudio":true}}`)
	second := media(`{"isMain":true,"node":{"name":" MAIN ","isAnimationStudio":true}},{"isMain":true,"node":{"name":"Other","isAnimationStudio":true}}`)
	if got, want := collectAniListStudios([]*AniListMedia{first, second}), []string{"Main", "Other", "Support"}; !reflect.DeepEqual(got, want) {
		t.Errorf("studios = %q, want %q", got, want)
	}
	if got, want := collectAniListStudios([]*AniListMedia{media(producer), media(producer)}), []string{"Producer"}; !reflect.DeepEqual(got, want) {
		t.Errorf("studios without an animation studio = %q, want %q", got, want)
	}
}

func TestSeriesTrailerFallback(t *testing.T) {
	t.Parallel()
	media := sampleMultiSeasonAniList()
	delete(media, 2001)
	delete(media, 2003)
	client, _, _ := newMockProviderHarness(t, media, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"mal_id":3001,"trailer":{"youtube_id":"ytPrimary"}}}`))
	})
	cfg := DefaultConfig()
	cfg.EnableJikan = true
	client.SetConfig(cfg)
	got, err := client.GetMetadata(t.Context(), Request{
		ContentType: "series",
		ExternalIDs: map[string]string{"tvdb": "70001"},
	})
	if err != nil || got == nil {
		t.Fatalf("GetMetadata = %+v, %v", got, err)
	}
	if len(got.Videos) != 2 || got.Videos[0].SiteKey != "ytPrimary" ||
		got.Videos[1].Name != "Black Knight Season 2 - Trailer" || got.Videos[1].SiteKey != "ytS2Trailer" {
		t.Fatalf("expected primary MAL trailer followed by named season trailer, got %+v", got.Videos)
	}
}

func TestDailymotionTrailerDoesNotHideYouTube(t *testing.T) {
	t.Parallel()
	primary := &AniListMedia{ID: 1, Trailer: &AniListTrailer{Site: "dailymotion", ID: "x8abc"}}
	got := collectVideos(primary, []*AniListMedia{primary}, &MALMedia{ID: 2, TrailerYouTube: "ytPrimary"})
	if len(got) != 1 || got[0].Site != "youtube" || got[0].SiteKey != "ytPrimary" {
		t.Errorf("trailers = %+v, want MAL's YouTube one", got)
	}
}

func TestSeriesTrailerPriorityAndDuplicates(t *testing.T) {
	t.Parallel()
	primary := &AniListMedia{ID: 1, Trailer: &AniListTrailer{Site: "youtube", ID: "first"}}
	later := &AniListMedia{ID: 2, Trailer: &AniListTrailer{Site: "YouTube", ID: "second"}}
	entries := []*AniListMedia{primary, later}
	mal := &MALMedia{ID: 3, TrailerYouTube: "fallback"}
	got := collectVideos(primary, entries, mal)
	if len(got) != 2 || got[0].SiteKey != "first" || got[1].Name != "Season Trailer" {
		t.Fatalf("expected AniList trailers only, got %+v", got)
	}
	primary.Trailer = nil
	mal.TrailerYouTube = "second"
	got = collectVideos(primary, entries, mal)
	if len(got) != 1 || got[0].ProviderKey != "mal:3:second" {
		t.Fatalf("expected one copy of shared trailer, got %+v", got)
	}
}

func TestSeasonTrailerUsesNativeTitle(t *testing.T) {
	t.Parallel()
	later := &AniListMedia{ID: 2, Trailer: &AniListTrailer{Site: "youtube", ID: "second"}}
	later.Title.Native = "星の旅 第二期"
	got := collectVideos(nil, []*AniListMedia{later}, nil)
	if len(got) != 1 || got[0].Name != "星の旅 第二期 - Trailer" {
		t.Fatalf("expected native season title, got %+v", got)
	}
}
