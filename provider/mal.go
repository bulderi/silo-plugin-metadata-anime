package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

const (
	// DefaultJikanURL is the public Jikan v4 REST API base URL (no API key).
	DefaultJikanURL = "https://api.jikan.moe/v4"
	// DefaultMALAPIURL is the official MyAnimeList v2 REST API base URL.
	DefaultMALAPIURL = "https://api.myanimelist.net/v2"

	malCacheTTL     = 30 * time.Minute
	malMaxCacheSize = 2000
	malMaxBodyBytes = 4 << 20
	malDefaultPause = 60 * time.Second
)

// MALMedia holds the normalized metadata fetched from either official MAL API v2
// or Jikan v4 for a single MyAnimeList anime ID.
type MALMedia struct {
	ID              int
	Title           string
	TitleEnglish    string
	TitleJapanese   string
	Synonyms        []string
	Synopsis        string
	Score           float64 // 0-10 scale
	ScoredBy        int64
	Year            int
	StartDate       string
	EndDate         string
	DurationMinutes int
	Status          string
	Rating          string
	Genres          []string
	Studios         []string
	PosterURL       string
	TrailerYouTube  string
}

type cachedMAL struct {
	media     *MALMedia
	expiresAt time.Time
}

// MALClient fetches single-title anime metadata from either official MAL API v2
// (when a Client ID is configured) or Jikan v4 (public, no key), with polite
// rate limiting and an in-memory TTL cache.
type MALClient struct {
	jikanBase  string
	malBase    string
	httpClient *http.Client
	userAgent  string
	now        func() time.Time

	jikanLimiter *rate.Limiter
	malLimiter   *rate.Limiter

	mu          sync.Mutex
	pausedUntil time.Time
	pauseLogged bool
	cache       map[int]cachedMAL
}

// MALOption configures a MALClient.
type MALOption func(*MALClient)

// WithJikanBaseURL overrides Jikan's base URL (for tests).
func WithJikanBaseURL(rawURL string) MALOption {
	return func(c *MALClient) {
		if strings.TrimSpace(rawURL) != "" {
			c.jikanBase = strings.TrimRight(rawURL, "/")
		}
	}
}

// WithMALBaseURL overrides official MAL API v2's base URL (for tests).
func WithMALBaseURL(rawURL string) MALOption {
	return func(c *MALClient) {
		if strings.TrimSpace(rawURL) != "" {
			c.malBase = strings.TrimRight(rawURL, "/")
		}
	}
}

// WithMALHTTPClient sets the HTTP client used by MALClient.
func WithMALHTTPClient(hc *http.Client) MALOption {
	return func(c *MALClient) {
		if hc != nil {
			c.httpClient = hc
		}
	}
}

// WithMALUserAgent sets the User-Agent header.
func WithMALUserAgent(ua string) MALOption {
	return func(c *MALClient) {
		if strings.TrimSpace(ua) != "" {
			c.userAgent = ua
		}
	}
}

// WithMALClock overrides the clock (for tests).
func WithMALClock(fn func() time.Time) MALOption {
	return func(c *MALClient) {
		if fn != nil {
			c.now = fn
		}
	}
}

// NewMALClient creates a new MyAnimeList/Jikan client.
func NewMALClient(opts ...MALOption) *MALClient {
	c := &MALClient{
		jikanBase:    DefaultJikanURL,
		malBase:      DefaultMALAPIURL,
		httpClient:   &http.Client{Timeout: 20 * time.Second},
		userAgent:    "silo-plugin-metadata-anime",
		now:          time.Now,
		jikanLimiter: rate.NewLimiter(rate.Every(1100*time.Millisecond), 2), // ~54/min, under Jikan's 60/min cap
		malLimiter:   rate.NewLimiter(rate.Every(1050*time.Millisecond), 2), // ~1 req/s polite pace
		cache:        make(map[int]cachedMAL, 256),
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// ResetPause clears any active rate-limit pause (called when credentials change).
func (c *MALClient) ResetPause() {
	c.mu.Lock()
	c.pausedUntil = time.Time{}
	c.pauseLogged = false
	c.mu.Unlock()
}

// Fetch retrieves one anime by MyAnimeList ID. When clientID is non-empty it
// queries official MAL API v2; otherwise it uses public Jikan v4.
func (c *MALClient) Fetch(ctx context.Context, malID int, clientID string) (*MALMedia, error) {
	if malID <= 0 {
		return nil, nil
	}

	now := c.now()
	c.mu.Lock()
	if entry, ok := c.cache[malID]; ok && now.Before(entry.expiresAt) {
		c.mu.Unlock()
		return entry.media, nil
	}
	if now.Before(c.pausedUntil) {
		c.mu.Unlock()
		return nil, ErrRateLimited
	}
	c.pauseLogged = false
	c.mu.Unlock()

	var (
		media *MALMedia
		err   error
	)
	if strings.TrimSpace(clientID) != "" {
		media, err = c.fetchOfficial(ctx, malID, strings.TrimSpace(clientID))
	} else {
		media, err = c.fetchJikan(ctx, malID)
	}
	if err != nil {
		return nil, err
	}

	c.putCache(malID, media)
	return media, nil
}

func (c *MALClient) pause(wait time.Duration, reason string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	until := c.now().Add(wait)
	if until.After(c.pausedUntil) {
		c.pausedUntil = until
	}
	if !c.pauseLogged {
		c.pauseLogged = true
		log.Printf("anime-metadata: mal/jikan paused until %s (%s)", c.pausedUntil.UTC().Format(time.RFC3339), reason)
	}
}

func (c *MALClient) putCache(id int, media *MALMedia) {
	exp := c.now().Add(malCacheTTL)
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.cache) >= malMaxCacheSize {
		now := c.now()
		for k, v := range c.cache {
			if !now.Before(v.expiresAt) {
				delete(c.cache, k)
			}
		}
		if len(c.cache) >= malMaxCacheSize {
			clear(c.cache)
		}
	}
	c.cache[id] = cachedMAL{media: media, expiresAt: exp}
}

func (c *MALClient) fetchOfficial(ctx context.Context, malID int, clientID string) (*MALMedia, error) {
	if err := c.malLimiter.Wait(ctx); err != nil {
		return nil, err
	}
	fields := "title,main_picture,alternative_titles,start_date,end_date,synopsis,mean,num_scoring_users,status,genres,average_episode_duration,rating,studios"
	url := fmt.Sprintf("%s/anime/%d?fields=%s", c.malBase, malID, fields)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-MAL-CLIENT-ID", clientID)
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()

	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, nil
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, fmt.Errorf("%w: MAL API HTTP %d", ErrKeyRejected, resp.StatusCode)
	case resp.StatusCode == http.StatusTooManyRequests:
		c.pause(parseRetryAfter(resp.Header.Get("Retry-After"), c.now(), malDefaultPause), "MAL HTTP 429")
		return nil, ErrRateLimited
	case resp.StatusCode >= 500:
		return nil, fmt.Errorf("%w: MAL API HTTP %d", ErrUnavailable, resp.StatusCode)
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("%w: MAL API HTTP %d", ErrUnusableAnswer, resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, malMaxBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: read MAL body: %v", ErrUnavailable, err)
	}
	if len(body) > malMaxBodyBytes {
		return nil, fmt.Errorf("%w: MAL response too large", ErrUnusableAnswer)
	}

	var raw struct {
		ID          int    `json:"id"`
		Title       string `json:"title"`
		MainPicture *struct {
			Large  string `json:"large"`
			Medium string `json:"medium"`
		} `json:"main_picture"`
		AlternativeTitles *struct {
			Synonyms []string `json:"synonyms"`
			En       string   `json:"en"`
			Ja       string   `json:"ja"`
		} `json:"alternative_titles"`
		StartDate       string  `json:"start_date"`
		EndDate         string  `json:"end_date"`
		Synopsis        string  `json:"synopsis"`
		Mean            float64 `json:"mean"`
		NumScoringUsers int64   `json:"num_scoring_users"`
		Status          string  `json:"status"`
		Rating          string  `json:"rating"`
		AvgEpDuration   int     `json:"average_episode_duration"` // seconds
		Genres          []struct {
			Name string `json:"name"`
		} `json:"genres"`
		Studios []struct {
			Name string `json:"name"`
		} `json:"studios"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("%w: decode MAL JSON: %v", ErrUnusableAnswer, err)
	}

	out := &MALMedia{
		ID:              raw.ID,
		Title:           strings.TrimSpace(raw.Title),
		Synopsis:        strings.TrimSpace(raw.Synopsis),
		Score:           raw.Mean,
		ScoredBy:        raw.NumScoringUsers,
		StartDate:       normalizeDatePrefix(raw.StartDate),
		EndDate:         normalizeDatePrefix(raw.EndDate),
		Year:            yearFromDate(raw.StartDate),
		DurationMinutes: raw.AvgEpDuration / 60,
		Status:          raw.Status,
		Rating:          raw.Rating,
	}
	if raw.AlternativeTitles != nil {
		out.TitleEnglish = strings.TrimSpace(raw.AlternativeTitles.En)
		out.TitleJapanese = strings.TrimSpace(raw.AlternativeTitles.Ja)
		out.Synonyms = raw.AlternativeTitles.Synonyms
	}
	if raw.MainPicture != nil {
		if raw.MainPicture.Large != "" {
			out.PosterURL = raw.MainPicture.Large
		} else {
			out.PosterURL = raw.MainPicture.Medium
		}
	}
	for _, g := range raw.Genres {
		if name := strings.TrimSpace(g.Name); name != "" {
			out.Genres = append(out.Genres, name)
		}
	}
	for _, s := range raw.Studios {
		if name := strings.TrimSpace(s.Name); name != "" {
			out.Studios = append(out.Studios, name)
		}
	}
	return out, nil
}

func (c *MALClient) fetchJikan(ctx context.Context, malID int) (*MALMedia, error) {
	if err := c.jikanLimiter.Wait(ctx); err != nil {
		return nil, err
	}
	url := fmt.Sprintf("%s/anime/%d", c.jikanBase, malID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()

	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, nil
	case resp.StatusCode == http.StatusTooManyRequests:
		c.pause(parseRetryAfter(resp.Header.Get("Retry-After"), c.now(), malDefaultPause), "Jikan HTTP 429")
		return nil, ErrRateLimited
	case resp.StatusCode >= 500:
		return nil, fmt.Errorf("%w: Jikan HTTP %d", ErrUnavailable, resp.StatusCode)
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("%w: Jikan HTTP %d", ErrUnusableAnswer, resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, malMaxBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: read Jikan body: %v", ErrUnavailable, err)
	}
	if len(body) > malMaxBodyBytes {
		return nil, fmt.Errorf("%w: Jikan response too large", ErrUnusableAnswer)
	}

	var envelope struct {
		Data struct {
			MalID         int      `json:"mal_id"`
			Title         string   `json:"title"`
			TitleEnglish  string   `json:"title_english"`
			TitleJapanese string   `json:"title_japanese"`
			TitleSynonyms []string `json:"title_synonyms"`
			Synopsis      string   `json:"synopsis"`
			Score         float64  `json:"score"`
			ScoredBy      int64    `json:"scored_by"`
			Year          int      `json:"year"`
			Status        string   `json:"status"`
			Rating        string   `json:"rating"`
			Aired         struct {
				From string `json:"from"`
				To   string `json:"to"`
			} `json:"aired"`
			Images struct {
				JPG struct {
					LargeImageURL string `json:"large_image_url"`
					ImageURL      string `json:"image_url"`
				} `json:"jpg"`
			} `json:"images"`
			Trailer struct {
				YouTubeID string `json:"youtube_id"`
			} `json:"trailer"`
			Genres []struct {
				Name string `json:"name"`
			} `json:"genres"`
			Studios []struct {
				Name string `json:"name"`
			} `json:"studios"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("%w: decode Jikan JSON: %v", ErrUnusableAnswer, err)
	}
	d := envelope.Data
	if d.MalID == 0 {
		return nil, nil
	}

	out := &MALMedia{
		ID:             d.MalID,
		Title:          strings.TrimSpace(d.Title),
		TitleEnglish:   strings.TrimSpace(d.TitleEnglish),
		TitleJapanese:  strings.TrimSpace(d.TitleJapanese),
		Synonyms:       d.TitleSynonyms,
		Synopsis:       strings.TrimSpace(d.Synopsis),
		Score:          d.Score,
		ScoredBy:       d.ScoredBy,
		Year:           d.Year,
		StartDate:      normalizeDatePrefix(d.Aired.From),
		EndDate:        normalizeDatePrefix(d.Aired.To),
		Status:         d.Status,
		Rating:         d.Rating,
		TrailerYouTube: strings.TrimSpace(d.Trailer.YouTubeID),
	}
	if out.Year == 0 {
		out.Year = yearFromDate(out.StartDate)
	}
	if d.Images.JPG.LargeImageURL != "" {
		out.PosterURL = d.Images.JPG.LargeImageURL
	} else {
		out.PosterURL = d.Images.JPG.ImageURL
	}
	for _, g := range d.Genres {
		if name := strings.TrimSpace(g.Name); name != "" {
			out.Genres = append(out.Genres, name)
		}
	}
	for _, s := range d.Studios {
		if name := strings.TrimSpace(s.Name); name != "" {
			out.Studios = append(out.Studios, name)
		}
	}
	return out, nil
}

func normalizeDatePrefix(raw string) string {
	raw = strings.TrimSpace(raw)
	if len(raw) >= 10 && raw[4] == '-' && raw[7] == '-' {
		return raw[:10]
	}
	return ""
}

func yearFromDate(raw string) int {
	raw = strings.TrimSpace(raw)
	if len(raw) < 4 {
		return 0
	}
	var year int
	for i := range 4 {
		c := raw[i]
		if c < '0' || c > '9' {
			return 0
		}
		year = year*10 + int(c-'0')
	}
	return year
}
