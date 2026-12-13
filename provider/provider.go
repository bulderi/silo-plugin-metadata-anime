package provider

import (
	"context"
	"strings"
	"sync"
)

// Client orchestrates ID mapping (Fribb/anime-lists), AniList GraphQL batch
// lookups, and optional MyAnimeList (Jikan v4 or official API v2) lookups.
type Client struct {
	mapper  *IDMapper
	anilist *AniListClient
	mal     *MALClient

	mu  sync.RWMutex
	cfg Config
}

// ClientOption configures a Client.
type ClientOption func(*Client)

// WithMapper injects a custom IDMapper.
func WithMapper(m *IDMapper) ClientOption {
	return func(c *Client) {
		if m != nil {
			c.mapper = m
		}
	}
}

// WithAniListClient injects a custom AniListClient.
func WithAniListClient(a *AniListClient) ClientOption {
	return func(c *Client) {
		if a != nil {
			c.anilist = a
		}
	}
}

// WithMALClient injects a custom MALClient.
func WithMALClient(m *MALClient) ClientOption {
	return func(c *Client) {
		if m != nil {
			c.mal = m
		}
	}
}

// WithConfig sets the initial Config.
func WithConfig(cfg Config) ClientOption {
	return func(c *Client) {
		c.cfg = cfg.Normalize()
	}
}

// WithUserAgent sets the User-Agent on default sub-clients.
func WithUserAgent(ua string) ClientOption {
	return func(c *Client) {
		if strings.TrimSpace(ua) == "" {
			return
		}
		if c.mapper == nil {
			c.mapper = NewIDMapper(WithMappingUserAgent(ua))
		}
		if c.anilist == nil {
			c.anilist = NewAniListClient(WithAniListUserAgent(ua))
		}
		if c.mal == nil {
			c.mal = NewMALClient(WithMALUserAgent(ua))
		}
	}
}

// NewClient creates a ready-to-use anime enrichment Client.
func NewClient(opts ...ClientOption) *Client {
	c := &Client{
		cfg: DefaultConfig(),
	}
	for _, opt := range opts {
		opt(c)
	}
	if c.mapper == nil {
		c.mapper = NewIDMapper()
	}
	if c.anilist == nil {
		c.anilist = NewAniListClient()
	}
	if c.mal == nil {
		c.mal = NewMALClient()
	}
	return c
}

// SetConfig atomically updates the client's runtime configuration.
func (c *Client) SetConfig(cfg Config) {
	norm := cfg.Normalize()
	c.mu.Lock()
	prevKey := c.cfg.MALClientID
	c.cfg = norm
	c.mu.Unlock()
	if norm.MALClientID != prevKey {
		c.mal.ResetPause()
	}
}

// Config returns a copy of the active configuration.
func (c *Client) Config() Config {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg
}

// GetMetadata enriches one movie or series already identified by TVDB/TMDB/IMDb.
// Non-anime titles return (nil, nil) directly from the in-memory ID index with
// zero outbound API calls.
func (c *Client) GetMetadata(ctx context.Context, req Request) (*Result, error) {
	cfg := c.Config()
	if !cfg.EnableAniList && !cfg.UseMAL() {
		return nil, nil
	}

	kind := parseContentKind(req.ContentType)
	if kind == contentKindUnknown {
		return nil, nil
	}

	extIDs := normalizeExternalIDs(req.ExternalIDs)
	mapping, err := c.mapper.Lookup(ctx, string(kind), extIDs)
	if err != nil {
		return nil, err
	}
	if len(mapping.Entries) == 0 {
		return nil, nil
	}

	var orderedAniList []*AniListMedia
	if cfg.EnableAniList {
		alIDs := mapping.AniListIDs()
		if len(alIDs) > 0 {
			fetched, err := c.anilist.FetchMany(ctx, alIDs)
			if err != nil {
				return nil, err
			}
			for _, id := range alIDs {
				if m := fetched[id]; m != nil {
					orderedAniList = append(orderedAniList, m)
				}
			}
		}
	}

	var malMedia *MALMedia
	if cfg.UseMAL() {
		malID := mapping.Primary().MALID
		if malID <= 0 && len(orderedAniList) > 0 {
			malID = orderedAniList[0].IDMal
		}
		if malID > 0 {
			fetched, err := c.mal.Fetch(ctx, malID, cfg.MALClientID)
			if err != nil {
				return nil, err
			}
			malMedia = fetched
		}
	}

	if len(orderedAniList) == 0 && malMedia == nil {
		return nil, nil
	}

	return buildResult(kind, orderedAniList, malMedia, cfg), nil
}

// GetImages returns high-resolution AniList (and optional MAL) artwork for an
// already-identified anime movie, series, or specific season.
func (c *Client) GetImages(ctx context.Context, req ImageRequest) ([]Image, error) {
	cfg := c.Config()
	if !cfg.IncludeArtwork || (!cfg.EnableAniList && !cfg.UseMAL()) {
		return nil, nil
	}

	kind := parseContentKind(req.ContentType)
	if kind == contentKindUnknown {
		return nil, nil
	}

	extIDs := normalizeExternalIDs(req.ExternalIDs)
	mapping, err := c.mapper.Lookup(ctx, string(kind), extIDs)
	if err != nil {
		return nil, err
	}
	if len(mapping.Entries) == 0 {
		return nil, nil
	}

	seenURL := make(map[string]struct{})
	var images []Image
	addImage := func(img Image) {
		img.URL = httpsURL(img.URL)
		if img.URL == "" {
			return
		}
		key := img.Kind + "|" + img.URL
		if _, dup := seenURL[key]; dup {
			return
		}
		seenURL[key] = struct{}{}
		images = append(images, img)
	}

	// Season-scoped gallery request: emit only season-matched posters (Silo's
	// FetchSeasonImages accepts poster/backdrop with matching SeasonNumber).
	if req.SeasonNumber != nil && kind == contentKindSeries {
		want := *req.SeasonNumber
		if cfg.EnableAniList {
			alIDs := mapping.AniListIDs()
			if len(alIDs) > 0 {
				fetched, err := c.anilist.FetchMany(ctx, alIDs)
				if err != nil {
					return nil, err
				}
				seasonByID := mapping.SeasonMap()
				for _, id := range alIDs {
					m := fetched[id]
					if m == nil {
						continue
					}
					if s, ok := seasonByID[id]; ok && s == want {
						seasonCopy := s
						if u := m.BestCoverURL(); u != "" {
							addImage(Image{Kind: "poster", URL: u, SeasonNumber: &seasonCopy})
						}
					}
				}
			}
		}
		if cfg.UseMAL() {
			if malID := mapping.MALIDForSeason(want); malID > 0 {
				m, err := c.mal.Fetch(ctx, malID, cfg.MALClientID)
				if err != nil {
					if len(images) == 0 {
						return nil, err
					}
				} else if m != nil && m.PosterURL != "" {
					seasonCopy := want
					addImage(Image{Kind: "poster", URL: m.PosterURL, SeasonNumber: &seasonCopy})
				}
			}
		}
		return images, nil
	}

	if cfg.EnableAniList {
		alIDs := mapping.AniListIDs()
		if len(alIDs) > 0 {
			fetched, err := c.anilist.FetchMany(ctx, alIDs)
			if err != nil {
				return nil, err
			}
			seasonByID := mapping.SeasonMap()
			for idx, id := range alIDs {
				m := fetched[id]
				if m == nil {
					continue
				}
				if idx == 0 {
					if u := m.BestCoverURL(); u != "" {
						addImage(Image{Kind: "poster", URL: u})
					}
					if u := strings.TrimSpace(m.BannerImage); u != "" {
						addImage(Image{Kind: "banner", URL: u})
					}
					continue
				}
				if kind == contentKindSeries {
					if s, ok := seasonByID[id]; ok && s > 0 {
						seasonCopy := s
						if u := m.BestCoverURL(); u != "" {
							addImage(Image{Kind: "poster", URL: u, SeasonNumber: &seasonCopy})
						}
					}
				}
			}
		}
	}

	if cfg.UseMAL() {
		if malID := mapping.Primary().MALID; malID > 0 {
			m, err := c.mal.Fetch(ctx, malID, cfg.MALClientID)
			if err != nil {
				if len(images) == 0 {
					return nil, err
				}
			} else if m != nil && m.PosterURL != "" {
				addImage(Image{Kind: "poster", URL: m.PosterURL})
			}
		}
	}

	return images, nil
}
