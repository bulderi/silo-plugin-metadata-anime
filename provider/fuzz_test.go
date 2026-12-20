package provider

import (
	"math"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

func FuzzParseFribbMapping(f *testing.F) {
	f.Add([]byte(``))
	f.Add([]byte(`[]`))
	f.Add([]byte(testFribbJSON))
	f.Add([]byte(`[{"type":"TV","anilist_id":1,"mal_id":2,"tvdb_id":[[[[[[70001]]]]]]}]`))
	f.Add([]byte(`[{"type":"MOVIE","anilist_id":5,"themoviedb_id":{"movie":[90100,"90101",null,-1]},"imdb_id":["TT2000100","bad"]}]`))
	f.Add([]byte(`[{"type":"SPECIAL","anilist_id":-1,"mal_id":0,"season":{"tvdb":0,"tmdb":null}}]`))
	f.Add([]byte(`{"not":"an array"}`))

	f.Fuzz(func(t *testing.T, data []byte) {
		idx, err := parseFribbMapping(data, 0)
		if err != nil || idx == nil {
			return
		}

		movie := lookupMovie(idx, "90100", "tt2000100")
		if len(movie.Entries) > 1 {
			t.Fatalf("lookupMovie returned %d entries, want <= 1", len(movie.Entries))
		}
		for _, e := range movie.Entries {
			if e.AniListID <= 0 && e.MALID <= 0 {
				t.Fatalf("movie entry missing positive ID: %+v", e)
			}
		}
		_ = movie.Primary()

		series := lookupSeries(idx, "70001", "80001", "tt1000001")
		if len(series.Entries) > maxSeriesEntries {
			t.Fatalf("lookupSeries returned %d entries, want <= %d", len(series.Entries), maxSeriesEntries)
		}
		for _, e := range series.Entries {
			if e.AniListID <= 0 && e.MALID <= 0 {
				t.Fatalf("series entry missing positive ID: %+v", e)
			}
		}
		_ = series.AniListIDs()
		_ = series.SeasonMap()
		_ = series.MALIDForSeason(1)
	})
}

func FuzzDecodeAniListBatchResponse(f *testing.F) {
	f.Add([]byte(``))
	f.Add([]byte(`{}`))
	f.Add([]byte(`{"data":{"Page":{"media":[null,{"id":-1},{"id":1,"averageScore":999,"startDate":{"year":2020,"month":10,"day":3},"endDate":{"year":99999,"month":99,"day":99},"description":"<b>Hi</b><br/>Test (Source: AniList)","coverImage":{"extraLarge":"https://s4.anilist.co/xl.jpg"},"bannerImage":"http://insecure.example/b.jpg","tags":[{"name":"Action","rank":90,"isMediaSpoiler":false}],"studios":{"edges":[{"isMain":true,"node":{"name":"MAPPA","isAnimationStudio":true}}]},"trailer":{"id":"abc","site":"youtube"}}]}}}`))
	f.Add([]byte(`{"errors":[{"message":"Too Many Requests","status":429}]}`))
	f.Add([]byte(`<html>not json</html>`))

	cfg := DefaultConfig()
	f.Fuzz(func(t *testing.T, data []byte) {
		media, gqlErrs, err := decodeAniListBatchResponse(data)
		if err != nil || len(gqlErrs) > 0 || len(media) == 0 {
			return
		}

		ids := make([]int, 0, len(media))
		for id, m := range media {
			if id <= 0 || m == nil {
				t.Fatalf("invalid media map entry: id=%d media=%v", id, m)
			}
			ids = append(ids, id)
		}
		sort.Ints(ids)
		ordered := make([]*AniListMedia, 0, len(ids))
		for _, id := range ids {
			ordered = append(ordered, media[id])
		}

		for _, kind := range []contentKind{contentKindSeries, contentKindMovie} {
			res := buildResult(kind, ordered[0], ordered, nil, cfg)
			if r, ok := res.RatingSources[RatingSourceAniList]; ok {
				if math.IsNaN(r.Score) || math.IsInf(r.Score, 0) || r.Score <= 0 || r.Score > 100 {
					t.Fatalf("AniList score out of (0, 100]: %v", r.Score)
				}
			}
			if res.PosterURL != "" && !strings.HasPrefix(res.PosterURL, "https://") {
				t.Fatalf("non-https PosterURL: %q", res.PosterURL)
			}
			for _, p := range res.People {
				if p.PhotoURL != "" && !strings.HasPrefix(p.PhotoURL, "https://") {
					t.Fatalf("non-https PhotoURL: %q", p.PhotoURL)
				}
			}
			if len(res.Keywords) > cfg.MaxTags {
				t.Fatalf("keywords count %d exceeds MaxTags %d", len(res.Keywords), cfg.MaxTags)
			}
		}
	})
}

func FuzzDecodeMALAndJikanResponses(f *testing.F) {
	f.Add([]byte(``))
	f.Add([]byte(`{"id":164,"title":"Mononoke Hime","main_picture":{"large":"https://cdn.myanimelist.net/164.jpg"},"start_date":"1997-07-12","end_date":"abcd-ef-gh","synopsis":"Test [Written by MAL Rewrite]","mean":8.67,"num_scoring_users":910000,"average_episode_duration":-120,"status":"finished_airing","genres":[{"name":"Action"}],"studios":[{"name":"Studio Ghibli"}]}`))
	f.Add([]byte(`{"data":{"mal_id":5114,"title":"FMA:B","score":1e308,"scored_by":100,"aired":{"from":"2009-04-05T00:00:00+00:00","to":"0000-00-00"},"images":{"jpg":{"large_image_url":"https://user:pass@cdn.example/p.jpg"}},"trailer":{"youtube_id":"xyz"}}}`))
	f.Add([]byte(`{"data":{"mal_id":-5,"title":"negative"}}`))
	f.Add([]byte(`<html>broken</html>`))

	cfg := DefaultConfig()
	checkMALResult := func(t *testing.T, m *MALMedia) {
		t.Helper()
		if m.DurationMinutes < 0 {
			t.Fatalf("negative DurationMinutes: %d", m.DurationMinutes)
		}
		if m.StartDate != "" && len(m.StartDate) != 10 {
			t.Fatalf("invalid StartDate length: %q", m.StartDate)
		}
		if m.EndDate != "" && len(m.EndDate) != 10 {
			t.Fatalf("invalid EndDate length: %q", m.EndDate)
		}
		for _, kind := range []contentKind{contentKindMovie, contentKindSeries} {
			res := buildResult(kind, nil, nil, m, cfg)
			if r, ok := res.RatingSources[RatingSourceMyAnimeList]; ok {
				if math.IsNaN(r.Score) || math.IsInf(r.Score, 0) || r.Score <= 0 || r.Score > 100 {
					t.Fatalf("MAL score out of (0, 100]: %v", r.Score)
				}
			}
			if res.PosterURL != "" && !strings.HasPrefix(res.PosterURL, "https://") {
				t.Fatalf("non-https PosterURL: %q", res.PosterURL)
			}
		}
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		if official, err := decodeMALOfficialResponse(data); err == nil && official != nil {
			checkMALResult(t, official)
		}
		if jikan, err := decodeJikanResponse(data); err == nil && jikan != nil {
			if jikan.ID <= 0 {
				t.Fatalf("decodeJikanResponse returned non-positive ID: %d", jikan.ID)
			}
			checkMALResult(t, jikan)
		}
	})
}

func FuzzParseRetryAfter(f *testing.F) {
	f.Add("")
	f.Add("0")
	f.Add("-10")
	f.Add("30")
	f.Add("3600")
	f.Add("9223372036854775807")
	f.Add("999999999999999999999")
	f.Add("Sun, 13 Dec 2026 12:01:00 GMT")
	f.Add("Wed, 21 Oct 2099 07:28:00 GMT")
	f.Add("Thu, 01 Jan 1970 00:00:00 GMT")
	f.Add("not-a-date")

	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	fallback := 60 * time.Second

	f.Fuzz(func(t *testing.T, raw string) {
		got := parseRetryAfter(raw, now, fallback)
		if got <= 0 || got > maxRetryAfter {
			t.Fatalf("parseRetryAfter(%q) = %v, want within (0, %v]", raw, got, maxRetryAfter)
		}
	})
}

func FuzzHTTPSURLAndNormalizers(f *testing.F) {
	f.Add("https://s4.anilist.co/file/s1-xl.jpg")
	f.Add("http://insecure.example/a.jpg")
	f.Add("https://")
	f.Add("https:///etc/passwd")
	f.Add("https://user:pass@s4.anilist.co/a.jpg")
	f.Add("https://s4.anilist.co/a.jpg\r\nX-Injected: 1")
	f.Add("javascript:alert(1)")
	f.Add("<b>Hello</b><br/>World (Source: AniList)")
	f.Add("2009-04-05T00:00:00+00:00")
	f.Add("abcd-ef-gh")
	f.Add("0000-01-01")
	f.Add("tt1234567")
	f.Add("70001")
	f.Add("   ")

	const secret = "super secret+token/1%"
	f.Fuzz(func(t *testing.T, raw string) {
		if u := ValidHTTPSURL(raw); u != "" {
			parsed, err := url.Parse(u)
			if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.Hostname() == "" || parsed.User != nil {
				t.Fatalf("ValidHTTPSURL(%q) accepted invalid URL %q", raw, u)
			}
			for i := range len(u) {
				if u[i] < 0x20 || u[i] == 0x7f {
					t.Fatalf("ValidHTTPSURL(%q) accepted control byte in %q", raw, u)
				}
			}
		}

		if d := normalizeDatePrefix(raw); d != "" {
			if len(d) != 10 || yearFromDate(d) <= 0 {
				t.Fatalf("normalizeDatePrefix(%q) = %q, invalid date", raw, d)
			}
			if _, err := time.Parse("2006-01-02", d); err != nil {
				t.Fatalf("normalizeDatePrefix(%q) = %q, time.Parse error: %v", raw, d, err)
			}
		}

		if n := normalizeNumericID(raw); n != "" {
			v, err := strconv.ParseInt(n, 10, 64)
			if err != nil || v <= 0 {
				t.Fatalf("normalizeNumericID(%q) = %q, want positive int64", raw, n)
			}
		}

		if imdb := normalizeIMDbID(raw); imdb != "" {
			if !strings.HasPrefix(imdb, "tt") || len(imdb) < 4 {
				t.Fatalf("normalizeIMDbID(%q) = %q, invalid prefix/length", raw, imdb)
			}
			for i := 2; i < len(imdb); i++ {
				if imdb[i] < '0' || imdb[i] > '9' {
					t.Fatalf("normalizeIMDbID(%q) = %q, non-digit character", raw, imdb)
				}
			}
		}

		_ = cleanDescription(raw)

		redacted := redactSecret(raw, secret)
		if strings.Contains(redacted, secret) ||
			strings.Contains(redacted, url.QueryEscape(secret)) ||
			strings.Contains(redacted, url.PathEscape(secret)) {
			t.Fatalf("redactSecret left secret in %q", redacted)
		}
	})
}
