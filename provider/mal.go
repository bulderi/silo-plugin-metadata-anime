package provider

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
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
	malMaxBodyBytes = 256 << 10 // one title without its cast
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
	Genres          []string
	Studios         []string
	PosterURL       string
	TrailerYouTube  string
}

type malCacheKey struct {
	id       int
	official bool
}

type malNamedItem struct {
	Name string `json:"name"`
}

// MALClient fetches single-title anime metadata from either official MAL API v2
// (when a Client ID is configured) or Jikan v4 (public, no key), with polite
// rate limiting and an in-memory TTL cache keyed per source.
type MALClient struct {
	jikanBase  string
	malBase    string
	httpClient *http.Client
	userAgent  string
	now        func() time.Time

	jikanLimiter *rate.Limiter
	malLimiter   *rate.Limiter
	gate         pauseGate
	cache        *ttlCache[malCacheKey, *MALMedia]
}

func newMALClient(userAgent string, transport http.RoundTripper) *MALClient {
	return &MALClient{
		jikanBase:    DefaultJikanURL,
		malBase:      DefaultMALAPIURL,
		httpClient:   newConfinedHTTPClient(20*time.Second, transport),
		userAgent:    userAgent,
		now:          time.Now,
		jikanLimiter: rate.NewLimiter(rate.Every(1100*time.Millisecond), 2), // ~54/min, under Jikan's 60/min cap
		malLimiter:   rate.NewLimiter(rate.Every(1050*time.Millisecond), 2), // ~1 req/s polite pace
		gate:         pauseGate{label: "mal/jikan"},
		cache:        newTTLCache[malCacheKey, *MALMedia](malCacheTTL, malMaxCacheSize),
	}
}

// ResetPause clears any active rate-limit pause (called when credentials change).
func (c *MALClient) ResetPause() {
	c.gate.reset()
}

// Fetch retrieves one anime by MyAnimeList ID. When clientID is non-empty it
// queries official MAL API v2; otherwise it uses public Jikan v4.
func (c *MALClient) Fetch(ctx context.Context, malID int, clientID string) (*MALMedia, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	clientID = strings.TrimSpace(clientID)
	if !isValidHeaderSecret(clientID) {
		return nil, fmt.Errorf("%w: invalid MAL client ID", ErrKeyRejected)
	}
	key := malCacheKey{id: malID, official: clientID != ""}

	if media, ok := c.cache.get(key, c.now()); ok {
		return media, nil
	}

	var (
		media *MALMedia
		err   error
	)
	if key.official {
		media, err = c.fetchOfficial(ctx, malID, clientID)
	} else {
		media, err = c.fetchJikan(ctx, malID)
	}
	if err != nil {
		return nil, err
	}

	c.cache.put(key, media, c.now())
	return media, nil
}

func (c *MALClient) doGet(ctx context.Context, url string, limiter *rate.Limiter, clientID, label string) (body []byte, notFound bool, err error) {
	if err := c.gate.check(c.now()); err != nil {
		return nil, false, err
	}
	if err := waitForTurn(ctx, limiter); err != nil {
		return nil, false, err
	}
	// Re-check pause after waking from the limiter so queued requests never
	// hit an upstream that just returned HTTP 429.
	if err := c.gate.check(c.now()); err != nil {
		return nil, false, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, false, fmt.Errorf("%w: %s", ErrUnavailable, redactSecret(err.Error(), clientID))
	}
	if clientID != "" {
		req.Header.Set("X-MAL-CLIENT-ID", clientID)
	}
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, false, fmt.Errorf("%w: %s", ErrUnavailable, redactSecret(err.Error(), clientID))
	}
	defer func() { _ = resp.Body.Close() }()

	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, true, nil
	case clientID != "" && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden):
		return nil, false, fmt.Errorf("%w: %s HTTP %d", ErrKeyRejected, label, resp.StatusCode)
	case resp.StatusCode == http.StatusTooManyRequests:
		wait := parseRetryAfter(resp.Header.Get("Retry-After"), c.now(), malDefaultPause)
		c.gate.pauseUntil(c.now().Add(wait), label+" HTTP 429")
		return nil, false, ErrRateLimited
	}
	body, err = readAnswer(resp, label, malMaxBodyBytes, clientID)
	return body, false, err
}

// waitForTurn waits for the limiter, but leaves a sixth of the caller's time for
// the request itself. A caller the queue has no room for fails at once.
func waitForTurn(ctx context.Context, limiter *rate.Limiter) error {
	if deadline, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline.Add(-time.Until(deadline)/6))
		defer cancel()
	}
	if err := limiter.Wait(ctx); err != nil {
		return fmt.Errorf("%w: %s", ErrQueueFull, err.Error())
	}
	return nil
}

func (c *MALClient) fetchOfficial(ctx context.Context, malID int, clientID string) (*MALMedia, error) {
	fields := "title,main_picture,alternative_titles,start_date,end_date,synopsis,mean,num_scoring_users,status,genres,average_episode_duration,studios"
	url := fmt.Sprintf("%s/anime/%d?fields=%s", c.malBase, malID, fields)
	body, notFound, err := c.doGet(ctx, url, c.malLimiter, clientID, "MAL API")
	if err != nil || notFound {
		return nil, err
	}

	out, err := decodeMALOfficialResponse(body)
	if err != nil {
		return nil, fmt.Errorf("%w: decode MAL JSON: %s", ErrUnusableAnswer, redactSecret(err.Error(), clientID))
	}
	return out, nil
}

func decodeMALOfficialResponse(body []byte) (*MALMedia, error) {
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
		StartDate       string         `json:"start_date"`
		EndDate         string         `json:"end_date"`
		Synopsis        string         `json:"synopsis"`
		Mean            float64        `json:"mean"`
		NumScoringUsers int64          `json:"num_scoring_users"`
		Status          string         `json:"status"`
		AvgEpDuration   int            `json:"average_episode_duration"` // seconds
		Genres          []malNamedItem `json:"genres"`
		Studios         []malNamedItem `json:"studios"`
	}
	if err := unmarshalAnswer(body, &raw); err != nil {
		return nil, err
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
		DurationMinutes: max(raw.AvgEpDuration/60, 0),
		Status:          raw.Status,
		Genres:          extractNamedItems(raw.Genres),
		Studios:         extractNamedItems(raw.Studios),
	}
	if raw.AlternativeTitles != nil {
		out.TitleEnglish = strings.TrimSpace(raw.AlternativeTitles.En)
		out.TitleJapanese = strings.TrimSpace(raw.AlternativeTitles.Ja)
		out.Synonyms = raw.AlternativeTitles.Synonyms
	}
	if raw.MainPicture != nil {
		out.PosterURL = firstNonEmpty(raw.MainPicture.Large, raw.MainPicture.Medium)
	}
	return out, nil
}

func (c *MALClient) fetchJikan(ctx context.Context, malID int) (*MALMedia, error) {
	url := fmt.Sprintf("%s/anime/%d", c.jikanBase, malID)
	body, notFound, err := c.doGet(ctx, url, c.jikanLimiter, "", "Jikan")
	if err != nil || notFound {
		return nil, err
	}

	out, err := decodeJikanResponse(body)
	if err != nil {
		return nil, fmt.Errorf("%w: decode Jikan JSON: %w", ErrUnusableAnswer, err)
	}
	return out, nil
}

func decodeJikanResponse(body []byte) (*MALMedia, error) {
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
			Genres  []malNamedItem `json:"genres"`
			Studios []malNamedItem `json:"studios"`
		} `json:"data"`
	}
	if err := unmarshalAnswer(body, &envelope); err != nil {
		return nil, err
	}
	d := envelope.Data
	if d.MalID <= 0 {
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
		PosterURL:      firstNonEmpty(d.Images.JPG.LargeImageURL, d.Images.JPG.ImageURL),
		TrailerYouTube: strings.TrimSpace(d.Trailer.YouTubeID),
		Genres:         extractNamedItems(d.Genres),
		Studios:        extractNamedItems(d.Studios),
	}
	if out.Year == 0 {
		out.Year = yearFromDate(out.StartDate)
	}
	return out, nil
}

func extractNamedItems(items []malNamedItem) []string {
	var out []string
	for _, item := range items {
		if name := strings.TrimSpace(item.Name); name != "" {
			out = append(out, name)
		}
	}
	return out
}

// normalizeDatePrefix returns the YYYY-MM-DD that raw starts with, or "".
// PostgreSQL has no year 0, which Go accepts.
func normalizeDatePrefix(raw string) string {
	raw = strings.TrimSpace(raw)
	if len(raw) < 10 {
		return ""
	}
	if day, err := time.Parse(time.DateOnly, raw[:10]); err != nil || day.Year() == 0 {
		return ""
	}
	return raw[:10]
}

// yearFromDate reads the year of a possibly partial date such as "2009-04".
func yearFromDate(raw string) int {
	raw = strings.TrimSpace(raw)
	if len(raw) < 4 {
		return 0
	}
	year, err := strconv.ParseUint(raw[:4], 10, 16)
	if err != nil {
		return 0
	}
	return int(year)
}
