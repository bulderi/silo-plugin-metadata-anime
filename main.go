// Command plugin is the Anime Metadata enrichment provider for Silo.
//
// It is enrichment only. It never identifies an item: Search returns nothing,
// and GetMetadata / GetImages resolve already-matched TVDB, TMDB, or IMDb IDs
// through Fribb/anime-lists before querying AniList GraphQL (batched up to 50
// titles per request, no API key needed) and optional MyAnimeList sources. Run
// it below a primary provider such as TVDB or TMDB.
package main

import (
	"context"
	_ "embed"
	"errors"
	"math"
	"net/url"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtime"
	"github.com/bulderi/silo-plugin-metadata-anime/provider"
)

// version is set at build time via -ldflags "-X main.version=...".
var version string

//go:embed manifest.json
var manifestJSON []byte

type metadataServer struct {
	pluginv1.UnimplementedMetadataProviderServer
	client *provider.Client
}

func (s *metadataServer) configure(_ context.Context, entries []*pluginv1.ConfigEntry) error {
	s.client.SetConfig(configFromEntries(entries))
	return nil
}

// Search always returns empty: this plugin enriches titles already matched by a
// primary provider such as TVDB or TMDB and must never compete for identity.
func (s *metadataServer) Search(context.Context, *pluginv1.SearchMetadataRequest) (*pluginv1.SearchMetadataResponse, error) {
	return &pluginv1.SearchMetadataResponse{}, nil
}

func (s *metadataServer) GetMetadata(ctx context.Context, req *pluginv1.GetMetadataRequest) (*pluginv1.GetMetadataResponse, error) {
	result, err := s.client.GetMetadata(ctx, provider.Request{
		ExternalIDs: stringMapFromStruct(req.GetProviderIds()),
		ContentType: req.GetItemType(),
	})
	if err != nil {
		return nil, lookupStatus(err)
	}
	if result == nil {
		return &pluginv1.GetMetadataResponse{}, nil
	}

	item, err := metadataItemFromResult(result, req.GetItemType())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "encode metadata item: %v", err)
	}
	return &pluginv1.GetMetadataResponse{Item: item}, nil
}

func (s *metadataServer) GetImages(ctx context.Context, req *pluginv1.GetImagesRequest) (*pluginv1.GetImagesResponse, error) {
	var season *int
	if req.SeasonNumber != nil {
		v := int(req.GetSeasonNumber())
		season = &v
	}
	images, err := s.client.GetImages(ctx, provider.ImageRequest{
		ExternalIDs:  stringMapFromStruct(req.GetProviderIds()),
		ContentType:  req.GetItemType(),
		SeasonNumber: season,
	})
	if err != nil {
		return nil, lookupStatus(err)
	}
	if len(images) == 0 {
		return &pluginv1.GetImagesResponse{}, nil
	}
	records := make([]*pluginv1.ImageRecord, 0, len(images))
	for _, img := range images {
		rec := &pluginv1.ImageRecord{
			Kind: img.Kind,
			Url:  img.URL,
		}
		if img.SeasonNumber != nil {
			n := clampInt32(*img.SeasonNumber)
			rec.SeasonNumber = &n
		}
		records = append(records, rec)
	}
	return &pluginv1.GetImagesResponse{Images: records}, nil
}

// ResolveImageURL echoes valid remote HTTPS URLs unchanged; AniList and MAL
// artwork URLs are directly fetchable by Silo.
func (s *metadataServer) ResolveImageURL(_ context.Context, req *pluginv1.ResolveImageURLRequest) (*pluginv1.ResolveImageURLResponse, error) {
	if u := validHTTPSURL(req.GetPath()); u != "" {
		return &pluginv1.ResolveImageURLResponse{Url: u}, nil
	}
	return &pluginv1.ResolveImageURLResponse{}, nil
}

func (s *metadataServer) ResolveImageURLs(_ context.Context, req *pluginv1.ResolveImageURLsRequest) (*pluginv1.ResolveImageURLsResponse, error) {
	resolved := make(map[string]string, len(req.GetPaths()))
	for _, raw := range req.GetPaths() {
		if u := validHTTPSURL(raw); u != "" {
			resolved[raw] = u
		}
	}
	return &pluginv1.ResolveImageURLsResponse{Urls: resolved}, nil
}

func validHTTPSURL(raw string) string {
	u := strings.TrimSpace(raw)
	if !strings.HasPrefix(u, "https://") {
		return ""
	}
	for i := range len(u) {
		if u[i] < 0x20 || u[i] == 0x7f {
			return ""
		}
	}
	parsed, err := url.Parse(u)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.Hostname() == "" || parsed.User != nil {
		return ""
	}
	return u
}

func (s *metadataServer) GetPersonDetail(context.Context, *pluginv1.GetPersonDetailRequest) (*pluginv1.GetPersonDetailResponse, error) {
	return &pluginv1.GetPersonDetailResponse{}, nil
}

func (s *metadataServer) GetSeasons(context.Context, *pluginv1.GetSeasonsRequest) (*pluginv1.GetSeasonsResponse, error) {
	return &pluginv1.GetSeasonsResponse{}, nil
}

func (s *metadataServer) GetEpisodes(context.Context, *pluginv1.GetEpisodesRequest) (*pluginv1.GetEpisodesResponse, error) {
	return &pluginv1.GetEpisodesResponse{}, nil
}

func lookupStatus(err error) error {
	var code codes.Code
	switch {
	case errors.Is(err, context.Canceled):
		code = codes.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		code = codes.DeadlineExceeded
	case errors.Is(err, provider.ErrRateLimited):
		code = codes.ResourceExhausted
	case errors.Is(err, provider.ErrKeyRejected):
		code = codes.Unauthenticated
	case errors.Is(err, provider.ErrUnavailable):
		code = codes.Unavailable
	case errors.Is(err, provider.ErrUnusableAnswer):
		code = codes.Internal
	default:
		return err
	}
	return status.Error(code, err.Error())
}

func main() {
	server := &metadataServer{client: newClient()}
	runtime.ServeManifestWithOptions(manifestJSON, version,
		runtime.CapabilityServers{MetadataProvider: server},
		runtime.WithConfigure(server.configure),
	)
}

func newClient() *provider.Client {
	userAgent := "silo-plugin-metadata-anime"
	if version != "" {
		userAgent += "/" + version
	}
	return provider.NewClient(provider.WithUserAgent(userAgent))
}

func configFromEntries(entries []*pluginv1.ConfigEntry) provider.Config {
	cfg := provider.DefaultConfig()
	for _, entry := range entries {
		if entry == nil || entry.GetValue() == nil {
			continue
		}
		m := entry.GetValue().AsMap()
		switch entry.GetKey() {
		case "sources":
			if v, ok := m["anilist"].(bool); ok {
				cfg.EnableAniList = v
			}
			if v, ok := m["mal_jikan"].(bool); ok {
				cfg.EnableJikan = v
			}
			if v, ok := m["mal_client_id"].(string); ok {
				cfg.MALClientID = strings.TrimSpace(v)
			}
		case "enrichment":
			if v, ok := m["include_tags"].(bool); ok {
				cfg.IncludeTags = v
			}
			if v, ok := asInt(m["min_tag_rank"]); ok {
				cfg.MinTagRank = v
			}
			if v, ok := m["hide_spoiler_tags"].(bool); ok {
				cfg.HideSpoilerTags = v
			}
			if v, ok := asInt(m["max_tags"]); ok {
				cfg.MaxTags = v
			}
			if v, ok := m["include_studios"].(bool); ok {
				cfg.IncludeStudios = v
			}
			if v, ok := m["include_artwork"].(bool); ok {
				cfg.IncludeArtwork = v
			}
			if v, ok := m["include_people"].(bool); ok {
				cfg.IncludePeople = v
			}
			if v, ok := m["include_trailers"].(bool); ok {
				cfg.IncludeTrailers = v
			}
			if v, ok := m["multi_season_rating"].(string); ok {
				cfg.MultiSeasonRating = v
			}
		}
	}
	return cfg.Normalize()
}

func asInt(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), true
	case int:
		return n, true
	case int64:
		return int(n), true
	default:
		return 0, false
	}
}

// metadataItemFromResult converts a provider.Result into Silo's protobuf wire
// type. ProviderId and ProviderIds are intentionally left empty so this
// enrichment provider never modifies an item's primary identity.
func metadataItemFromResult(result *provider.Result, itemType string) (*pluginv1.MetadataItem, error) {
	ratings, err := ratingsStruct(result.RatingSources)
	if err != nil {
		return nil, err
	}
	extra, err := metadataStruct(result)
	if err != nil {
		return nil, err
	}

	aliases := make([]*pluginv1.TitleAlias, 0, len(result.TitleAliases))
	for _, a := range result.TitleAliases {
		aliases = append(aliases, &pluginv1.TitleAlias{
			Title:    a.Title,
			Language: a.Language,
			Kind:     a.Kind,
		})
	}

	people := make([]*pluginv1.PersonRecord, 0, len(result.People))
	for _, p := range result.People {
		people = append(people, &pluginv1.PersonRecord{
			Name:      p.Name,
			Kind:      p.Kind,
			Character: p.Character,
			SortOrder: clampInt32(p.SortOrder),
			PhotoPath: p.PhotoURL,
		})
	}

	videos := make([]*pluginv1.VideoRecord, 0, len(result.Videos))
	for _, v := range result.Videos {
		videos = append(videos, &pluginv1.VideoRecord{
			ProviderKey: v.ProviderKey,
			Kind:        v.Kind,
			Site:        v.Site,
			SiteKey:     v.SiteKey,
			Name:        v.Name,
			IsOfficial:  v.IsOfficial,
		})
	}

	return &pluginv1.MetadataItem{
		ItemType:         itemType,
		OriginalTitle:    result.OriginalTitle,
		TitleAliases:     aliases,
		Overview:         result.Overview,
		OverviewLanguage: result.OverviewLanguage,
		Year:             clampInt32(result.Year),
		ReleaseDate:      result.ReleaseDate,
		FirstAirDate:     result.FirstAirDate,
		LastAirDate:      result.LastAirDate,
		Runtime:          clampInt32(result.Runtime),
		OriginalLanguage: result.OriginalLanguage,
		Genres:           result.Genres,
		Studios:          result.Studios,
		Status:           result.ShowStatus,
		Ratings:          ratings,
		Metadata:         extra,
		People:           people,
		Videos:           videos,
		PosterPath:       result.PosterURL,
	}, nil
}

func metadataStruct(result *provider.Result) (*structpb.Struct, error) {
	if len(result.Keywords) == 0 {
		return nil, nil
	}
	kw := make([]any, len(result.Keywords))
	for i, k := range result.Keywords {
		kw[i] = k
	}
	return structpb.NewStruct(map[string]any{"keywords": kw})
}

func ratingsStruct(sources map[string]provider.RatingSource) (*structpb.Struct, error) {
	if len(sources) == 0 {
		return nil, nil
	}
	perSource := make(map[string]any, len(sources))
	for name, source := range sources {
		if source.Score <= 0 {
			continue
		}
		entry := map[string]any{"score": source.Score}
		if source.Votes > 0 {
			entry["votes"] = float64(source.Votes)
		}
		perSource[name] = entry
	}
	if len(perSource) == 0 {
		return nil, nil
	}
	return structpb.NewStruct(map[string]any{"sources": perSource})
}

func stringMapFromStruct(value *structpb.Struct) map[string]string {
	result := make(map[string]string)
	if value == nil {
		return result
	}
	for key, raw := range value.AsMap() {
		text, ok := raw.(string)
		if !ok || text == "" {
			continue
		}
		result[key] = text
	}
	return result
}

func clampInt32(n int) int32 {
	if n > math.MaxInt32 {
		return math.MaxInt32
	}
	if n < math.MinInt32 {
		return math.MinInt32
	}
	return int32(n)
}
