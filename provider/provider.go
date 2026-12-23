package provider

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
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

const (
	fallbackReserveDivisor = 3  // Leave one third for MAL.
	returnReserveDivisor   = 10 // Leave one tenth to return AniList data.
)

// Reserve part of the caller's remaining time for a fallback or for returning
// an existing result. Only the local budget expiring counts as an outage.
func fetchWithinBudget[T any](ctx context.Context, source string, reserve bool, reserveDivisor int, fetch func(context.Context) (T, error)) (T, error) {
	deadline, ok := ctx.Deadline()
	if !reserve || !ok {
		return fetch(ctx)
	}
	sourceCtx, cancel := context.WithDeadlineCause(ctx, deadline.Add(-time.Until(deadline)/time.Duration(reserveDivisor)), ErrUnavailable)
	defer cancel()
	value, err := fetch(sourceCtx)
	if errors.Is(err, context.DeadlineExceeded) && errors.Is(context.Cause(sourceCtx), ErrUnavailable) {
		return value, fmt.Errorf("%w: %s lookup budget exhausted", ErrUnavailable, source)
	}
	return value, err
}

func (c *Client) fetchAniList(ctx context.Context, ids []int, fallback bool) (map[int]*AniListMedia, error) {
	return fetchWithinBudget(ctx, "AniList", fallback, fallbackReserveDivisor, func(ctx context.Context) (map[int]*AniListMedia, error) {
		return c.anilist.FetchMany(ctx, ids)
	})
}

func (c *Client) fetchMAL(ctx context.Context, id int, key string, haveData bool) (*MALMedia, error) {
	return fetchWithinBudget(ctx, "MAL", haveData, returnReserveDivisor, func(ctx context.Context) (*MALMedia, error) {
		return c.mal.Fetch(ctx, id, key)
	})
}

// Retain the error until the caller can decide whether to accept partial data.
// Keep rate limits visible to the bulk worker when both sources fail.
type transientFailure struct {
	err error
}

func (f *transientFailure) recordOrReturn(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	// Keep a retryable failure over malformed fallback data. Rejected
	// credentials still require the administrator's attention.
	if f.err != nil && errors.Is(err, ErrUnusableAnswer) {
		return f.err
	}
	if errors.Is(err, ErrRateLimited) || errors.Is(err, ErrUnavailable) {
		if f.err == nil || errors.Is(err, ErrRateLimited) {
			f.err = err
		}
		return nil
	}
	return err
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

	mapping, err := c.mapper.Lookup(ctx, kind, normalizeExternalIDs(req.ExternalIDs))
	if err != nil {
		return nil, err
	}
	if len(mapping.Entries) == 0 {
		return nil, nil
	}

	var failure transientFailure
	var primary *AniListMedia
	var orderedAniList []*AniListMedia
	if cfg.EnableAniList {
		alIDs := mapping.AniListIDs()
		if len(alIDs) > 0 {
			fetched, err := c.fetchAniList(ctx, alIDs, cfg.UseMAL() && mapping.Primary().MALID > 0 && !cfg.PreferRetries)
			if err := failure.recordOrReturn(ctx, err); err != nil {
				return nil, err
			}
			if cfg.PreferRetries && failure.err != nil {
				return nil, failure.err
			}
			primary = fetched[mapping.Primary().AniListID]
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
		if malID <= 0 && primary != nil {
			malID = primary.IDMal
		}
		if malID > 0 {
			fetched, err := c.fetchMAL(ctx, malID, cfg.MALClientID, len(orderedAniList) > 0 && !cfg.PreferRetries)
			if err := failure.recordOrReturn(ctx, err); err != nil {
				return nil, err
			}
			malMedia = fetched
		}
	}

	if len(orderedAniList) == 0 && malMedia == nil {
		return nil, failure.err
	}

	result := buildResult(kind, primary, orderedAniList, malMedia, cfg)
	if failure.err != nil && (cfg.PreferRetries || !result.hasPartialEnrichment()) {
		return nil, failure.err
	}
	return result, nil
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

	mapping, err := c.mapper.Lookup(ctx, kind, normalizeExternalIDs(req.ExternalIDs))
	if err != nil {
		return nil, err
	}
	if len(mapping.Entries) == 0 {
		return nil, nil
	}

	var failure transientFailure
	seenURL := make(map[string]struct{})
	var images []Image
	addImage := func(img Image) {
		img.URL = ValidHTTPSURL(img.URL)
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

	seasonScoped := req.SeasonNumber != nil && kind == contentKindSeries
	var wantSeason int
	malID := mapping.Primary().MALID
	if seasonScoped {
		wantSeason = *req.SeasonNumber
		malID = mapping.MALIDForSeason(wantSeason)
	}

	if cfg.EnableAniList {
		if alIDs := mapping.AniListIDs(); len(alIDs) > 0 {
			fetched, err := c.fetchAniList(ctx, alIDs, cfg.UseMAL() && malID > 0)
			if err := failure.recordOrReturn(ctx, err); err != nil {
				return nil, err
			}
			seasonByID := mapping.SeasonMap()
			for _, id := range alIDs {
				m := fetched[id]
				if m == nil {
					continue
				}
				if seasonScoped {
					if s, ok := seasonByID[id]; ok && s == wantSeason {
						if u := m.BestCoverURL(); u != "" {
							seasonCopy := s
							addImage(Image{Kind: "poster", URL: u, SeasonNumber: &seasonCopy})
						}
					}
					continue
				}
				if id == mapping.Primary().AniListID {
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
						if u := m.BestCoverURL(); u != "" {
							seasonCopy := s
							addImage(Image{Kind: "poster", URL: u, SeasonNumber: &seasonCopy})
						}
					}
				}
			}
		}
	}

	if cfg.UseMAL() {
		var seasonPtr *int
		if seasonScoped {
			s := wantSeason
			seasonPtr = &s
		}
		if malID > 0 {
			m, err := c.fetchMAL(ctx, malID, cfg.MALClientID, len(images) > 0)
			if err := failure.recordOrReturn(ctx, err); err != nil {
				return nil, err
			}
			if m != nil && m.PosterURL != "" {
				addImage(Image{Kind: "poster", URL: m.PosterURL, SeasonNumber: seasonPtr})
			}
		}
	}

	if len(images) == 0 {
		return nil, failure.err
	}
	return images, nil
}
