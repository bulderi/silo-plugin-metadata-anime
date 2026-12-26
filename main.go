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

// metadataServer answers only Search, GetMetadata and GetImages; the embedded
// server reports the other RPCs as unimplemented. Silo then asks another provider
// for a person, where an empty answer would count as not found. It never asks
// this plugin for seasons or episodes, which takes an ID of the plugin's own, or
// to resolve images, since the plugin only returns https URLs.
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
		ExternalIDs: externalIDs(req.GetProviderIds()),
		ContentType: req.GetItemType(),
	})
	if err != nil {
		return nil, lookupStatus(err)
	}
	if result == nil {
		return &pluginv1.GetMetadataResponse{}, nil
	}

	return &pluginv1.GetMetadataResponse{Item: metadataItemFromResult(result, req.GetItemType())}, nil
}

func (s *metadataServer) GetImages(ctx context.Context, req *pluginv1.GetImagesRequest) (*pluginv1.GetImagesResponse, error) {
	var season *int
	if req.SeasonNumber != nil {
		v := int(req.GetSeasonNumber())
		season = &v
	}
	images, err := s.client.GetImages(ctx, provider.ImageRequest{
		ExternalIDs:  externalIDs(req.GetProviderIds()),
		ContentType:  req.GetItemType(),
		SeasonNumber: season,
	})
	if err != nil {
		return nil, lookupStatus(err)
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
	case errors.Is(err, provider.ErrUnusableAnswer), errors.Is(err, provider.ErrQueueFull):
		code = codes.Internal
	default:
		return err
	}
	return status.Error(code, provider.ErrorText(err))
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
	return provider.NewClient(userAgent, nil)
}

// set stores the setting under key in dst, unless it is missing or of another type.
func set[T any](settings map[string]any, key string, dst *T) {
	if v, ok := settings[key].(T); ok {
		*dst = v
	}
}

func setInt(settings map[string]any, key string, dst *int) {
	number := float64(*dst)
	set(settings, key, &number)
	*dst = int(number)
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
			set(m, "prefer_retries", &cfg.PreferRetries)
			set(m, "anilist", &cfg.EnableAniList)
			set(m, "mal_jikan", &cfg.EnableJikan)
			set(m, "mal_client_id", &cfg.MALClientID)
		case "enrichment":
			set(m, "include_tags", &cfg.IncludeTags)
			setInt(m, "min_tag_rank", &cfg.MinTagRank)
			set(m, "hide_spoiler_tags", &cfg.HideSpoilerTags)
			setInt(m, "max_tags", &cfg.MaxTags)
			set(m, "include_studios", &cfg.IncludeStudios)
			set(m, "include_artwork", &cfg.IncludeArtwork)
			set(m, "include_people", &cfg.IncludePeople)
			set(m, "include_trailers", &cfg.IncludeTrailers)
			set(m, "multi_season_rating", &cfg.MultiSeasonRating)
		}
	}
	return cfg.Normalize()
}

// metadataItemFromResult converts a provider.Result into Silo's protobuf wire
// type. ProviderId and ProviderIds are intentionally left empty so this
// enrichment provider never modifies an item's primary identity.
func metadataItemFromResult(result *provider.Result, itemType string) *pluginv1.MetadataItem {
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
		Ratings:          ratingsStruct(result.RatingSources),
		Metadata:         metadataStruct(result),
		People:           people,
		Videos:           videos,
		PosterPath:       result.PosterURL,
	}
}

func metadataStruct(result *provider.Result) *structpb.Struct {
	if len(result.Keywords) == 0 {
		return nil
	}
	keywords := &structpb.ListValue{}
	for _, keyword := range result.Keywords {
		keywords.Values = append(keywords.Values, structpb.NewStringValue(keyword))
	}
	return newStruct("keywords", structpb.NewListValue(keywords))
}

func ratingsStruct(sources map[string]provider.RatingSource) *structpb.Struct {
	if len(sources) == 0 {
		return nil
	}
	perSource := &structpb.Struct{Fields: map[string]*structpb.Value{}}
	for name, source := range sources {
		entry := newStruct("score", structpb.NewNumberValue(source.Score))
		if source.Votes > 0 {
			entry.Fields["votes"] = structpb.NewNumberValue(float64(source.Votes))
		}
		perSource.Fields[name] = structpb.NewStructValue(entry)
	}
	return newStruct("sources", structpb.NewStructValue(perSource))
}

func newStruct(key string, value *structpb.Value) *structpb.Struct {
	return &structpb.Struct{Fields: map[string]*structpb.Value{key: value}}
}

// externalIDs returns the nonempty string values with normalized keys.
func externalIDs(value *structpb.Struct) map[string]string {
	ids := make(map[string]string, len(value.GetFields()))
	for key, raw := range value.GetFields() {
		if id := strings.TrimSpace(raw.GetStringValue()); id != "" {
			ids[strings.ToLower(strings.TrimSpace(key))] = id
		}
	}
	return ids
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
