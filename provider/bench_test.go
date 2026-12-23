package provider

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

// syntheticMapping mirrors the size and shape of the published anime-list-mini
// dataset: about 40,000 records, of which roughly a fifth carry IDs that Silo
// can look up.
func syntheticMapping() []byte {
	types := []string{"TV", "MOVIE", "ONA", "OVA", "SPECIAL"}
	var b bytes.Buffer
	b.WriteByte('[')
	for i := range 40_000 {
		if i > 0 {
			b.WriteString(",\n")
		}
		kind := types[i%len(types)]
		fmt.Fprintf(&b, `{"type":%q,"anidb_id":%d,"anilist_id":%d,"anime-planet_id":"synthetic-title-%d","anisearch_id":%d,"kitsu_id":%d,"livechart_id":%d,"mal_id":%d`,
			kind, i+1, i+1, i, i+1, i+1, i+1, i+1)
		switch {
		case i%5 != 0 && i%5 != 1:
		case kind == "MOVIE":
			fmt.Fprintf(&b, `,"imdb_id":["tt%07d"],"themoviedb_id":{"movie":[%d]}`, 5_000_000+i, 200_000+i)
		default:
			series := i / 10
			fmt.Fprintf(&b, `,"imdb_id":["tt%07d"],"themoviedb_id":{"tv":%d},"tvdb_id":%d,"season":{"tvdb":%d,"tmdb":%d}`,
				1_000_000+series, 100_000+series, 300_000+series, i/5%2+1, i/5%2+1)
		}
		b.WriteByte('}')
	}
	b.WriteByte(']')
	return b.Bytes()
}

func benchMapper(b *testing.B, cachePath string) (newMapper func() *IDMapper) {
	b.Helper()
	body := syntheticMapping()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(body)
	}))
	b.Cleanup(srv.Close)
	return func() *IDMapper {
		return NewIDMapper(WithMappingURL(srv.URL), WithMappingCachePath(cachePath))
	}
}

var nonAnime = map[string]string{"tvdb": "81189", "tmdb": "1396", "imdb": "tt0903747"}

// BenchmarkColdStartLookup is the first lookup after Silo starts the plugin.
// Silo stops an idle plugin after 30 minutes, so this runs many times a day.
func BenchmarkColdStartLookup(b *testing.B) {
	newMapper := benchMapper(b, filepath.Join(b.TempDir(), "mapping"))
	ctx := context.Background()
	if _, err := newMapper().Lookup(ctx, "series", nonAnime); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if got, err := newMapper().Lookup(ctx, "series", nonAnime); err != nil || len(got.Entries) != 0 {
			b.Fatal(got, err)
		}
	}
}

// BenchmarkMappingDownload is the daily refresh when the dataset has changed.
func BenchmarkMappingDownload(b *testing.B) {
	newMapper := benchMapper(b, "")
	b.ReportAllocs()
	for b.Loop() {
		if _, err := newMapper().Lookup(context.Background(), "series", nonAnime); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkWarmLookup(b *testing.B) {
	mapper := benchMapper(b, "")()
	for name, ids := range map[string]map[string]string{
		"non-anime": nonAnime,
		"series":    {"tvdb": "300010"},
	} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := mapper.Lookup(context.Background(), "series", ids); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
