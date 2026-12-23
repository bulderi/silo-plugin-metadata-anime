package main

import (
	"net/http"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

// BenchmarkGetMetadata covers the plugin's own work per call once the ID map
// and any AniList data are in memory.
func BenchmarkGetMetadata(b *testing.B) {
	server, _, _ := newTestMetadataServer(b, http.StatusOK, benchAniListBody, http.StatusNotFound, "")
	for name, ids := range map[string]map[string]any{
		"non-anime": {"tvdb": "81189", "tmdb": "1396", "imdb": "tt0903747"},
		"anime":     {"tvdb": "70001", "tmdb": "80001", "imdb": "tt1000001"},
	} {
		req := &pluginv1.GetMetadataRequest{ItemType: "series", ProviderIds: mustStruct(b, ids)}
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := server.GetMetadata(b.Context(), req); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

const benchAniListBody = `{"data":{"Page":{"media":[
  {"id":2001,"averageScore":84,"status":"FINISHED","countryOfOrigin":"JP",
   "startDate":{"year":2020,"month":10,"day":3},"endDate":{"year":2021,"month":3,"day":27},
   "stats":{"scoreDistribution":[{"score":80,"amount":1200},{"score":90,"amount":800}]},
   "title":{"romaji":"Romaji Title","english":"English Title","native":"\u65e5\u672c\u8a9e"},
   "synonyms":["Other Title"],"description":"A <i>synthetic</i> description.<br><br>\n(Source: Example)",
   "genres":["Action","Fantasy"],
   "tags":[{"name":"Magic","rank":95},{"name":"School","rank":81},{"name":"Tragedy","rank":77,"isMediaSpoiler":true}],
   "studios":{"edges":[{"isMain":true,"node":{"name":"Studio One","isAnimationStudio":true}}]},
   "coverImage":{"extraLarge":"https://img.example/1.jpg"},"trailer":{"id":"abc","site":"youtube"}},
  {"id":2002,"averageScore":80,"status":"FINISHED",
   "tags":[{"name":"Magic","rank":90}],"coverImage":{"extraLarge":"https://img.example/2.jpg"}}
]}}}`
