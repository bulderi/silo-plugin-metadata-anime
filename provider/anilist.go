package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

const (
	// DefaultAniListURL is AniList's public GraphQL v2 endpoint (no API key needed).
	DefaultAniListURL = "https://graphql.anilist.co"

	anilistBatchWindow  = 200 * time.Millisecond
	anilistMaxBatchSize = 50
	anilistCacheTTL     = 30 * time.Minute
	anilistMaxCacheSize = 2000
	anilistMaxBodyBytes = 8 << 20
	anilistBatchBudget  = 45 * time.Second
	// Start safely paced for AniList's 30 req/min limit (26 req/min, burst 2, so
	// at most ~28 requests can ever land inside a 60s window); adapts
	// automatically if X-RateLimit-Limit reports a higher or lower cap.
	anilistDefaultPerMin = 26
	anilistDefaultBurst  = 2
	anilistDefaultPause  = 60 * time.Second
	anilistSoftCooldown  = 8 * time.Second
	anilistMaxInlineWait = 15 * time.Second
)

const anilistBatchQuery = `
query ($ids: [Int]) {
  Page(page: 1, perPage: 50) {
    media(id_in: $ids, type: ANIME) {
      id
      idMal
      status
      seasonYear
      startDate { year month day }
      endDate { year month day }
      duration
      countryOfOrigin
      averageScore
      meanScore
      popularity
      stats { scoreDistribution { score amount } }
      title { romaji english native }
      synonyms
      description(asHtml: false)
      genres
      tags { name rank isGeneralSpoiler isMediaSpoiler }
      studios { edges { isMain node { name isAnimationStudio } } }
      coverImage { extraLarge large }
      bannerImage
      trailer { id site }
      characters(sort: [ROLE, RELEVANCE], perPage: 8) {
        edges {
          role
          node { name { full } }
          voiceActors(language: JAPANESE, sort: RELEVANCE) {
            name { full }
            image { large }
          }
        }
      }
      staff(sort: RELEVANCE, perPage: 6) {
        edges {
          role
          node { name { full } image { large } }
        }
      }
    }
  }
}
`

// AniListMedia holds the fields retrieved from AniList GraphQL for one anime.
type AniListMedia struct {
	ID              int          `json:"id"`
	IDMal           int          `json:"idMal"`
	Status          string       `json:"status"`
	SeasonYear      int          `json:"seasonYear"`
	StartDate       AniListDate  `json:"startDate"`
	EndDate         AniListDate  `json:"endDate"`
	Duration        int          `json:"duration"`
	CountryOfOrigin string       `json:"countryOfOrigin"`
	AverageScore    int          `json:"averageScore"`
	MeanScore       int          `json:"meanScore"`
	Popularity      int          `json:"popularity"`
	Stats           *AniListStat `json:"stats"`
	Title           struct {
		Romaji  string `json:"romaji"`
		English string `json:"english"`
		Native  string `json:"native"`
	} `json:"title"`
	Synonyms    []string       `json:"synonyms"`
	Description string         `json:"description"`
	Genres      []string       `json:"genres"`
	Tags        []AniListTag   `json:"tags"`
	Studios     AniListStudios `json:"studios"`
	CoverImage  struct {
		ExtraLarge string `json:"extraLarge"`
		Large      string `json:"large"`
	} `json:"coverImage"`
	BannerImage string            `json:"bannerImage"`
	Trailer     *AniListTrailer   `json:"trailer"`
	Characters  AniListCharacters `json:"characters"`
	Staff       AniListStaff      `json:"staff"`
}

// VoteCount returns the total number of user score ratings reported in
// stats.scoreDistribution, falling back to 0 when unavailable.
func (m *AniListMedia) VoteCount() int64 {
	if m == nil || m.Stats == nil {
		return 0
	}
	var total int64
	for _, bucket := range m.Stats.ScoreDistribution {
		if bucket.Amount > 0 {
			total += int64(bucket.Amount)
		}
	}
	return total
}

// Score returns AniList's 0-100 rating (averageScore, falling back to meanScore).
func (m *AniListMedia) Score() float64 {
	if m == nil {
		return 0
	}
	score := m.AverageScore
	if score <= 0 {
		score = m.MeanScore
	}
	if score <= 0 {
		return 0
	}
	if score > 100 {
		score = 100
	}
	return float64(score)
}

// BestCoverURL returns the highest-resolution AniList cover URL available.
func (m *AniListMedia) BestCoverURL() string {
	if m == nil {
		return ""
	}
	if u := strings.TrimSpace(m.CoverImage.ExtraLarge); u != "" {
		return u
	}
	return strings.TrimSpace(m.CoverImage.Large)
}

// AniListDate is a fuzzy calendar date from AniList.
type AniListDate struct {
	Year  int `json:"year"`
	Month int `json:"month"`
	Day   int `json:"day"`
}

// FormatISO returns YYYY-MM-DD when all three parts are present, else "".
func (d AniListDate) FormatISO() string {
	if d.Year < 1 || d.Year > 9999 || d.Month < 1 || d.Month > 12 || d.Day < 1 || d.Day > 31 {
		return ""
	}
	return fmt.Sprintf("%04d-%02d-%02d", d.Year, d.Month, d.Day)
}

type AniListStat struct {
	ScoreDistribution []struct {
		Score  int `json:"score"`
		Amount int `json:"amount"`
	} `json:"scoreDistribution"`
}

type AniListTag struct {
	Name             string `json:"name"`
	Rank             int    `json:"rank"`
	IsGeneralSpoiler bool   `json:"isGeneralSpoiler"`
	IsMediaSpoiler   bool   `json:"isMediaSpoiler"`
}

type AniListStudios struct {
	Edges []struct {
		IsMain bool `json:"isMain"`
		Node   struct {
			Name              string `json:"name"`
			IsAnimationStudio bool   `json:"isAnimationStudio"`
		} `json:"node"`
	} `json:"edges"`
}

type AniListTrailer struct {
	ID   string `json:"id"`
	Site string `json:"site"`
}

type AniListCharacters struct {
	Edges []struct {
		Role string `json:"role"`
		Node struct {
			Name struct {
				Full string `json:"full"`
			} `json:"name"`
		} `json:"node"`
		VoiceActors []struct {
			Name struct {
				Full string `json:"full"`
			} `json:"name"`
			Image struct {
				Large string `json:"large"`
			} `json:"image"`
		} `json:"voiceActors"`
	} `json:"edges"`
}

type AniListStaff struct {
	Edges []struct {
		Role string `json:"role"`
		Node struct {
			Name struct {
				Full string `json:"full"`
			} `json:"name"`
			Image struct {
				Large string `json:"large"`
			} `json:"image"`
		} `json:"node"`
	} `json:"edges"`
}

type anilistAnswer struct {
	media *AniListMedia
	err   error
}

type anilistBatch struct {
	ids     []int
	waiters map[int][]chan anilistAnswer
	timer   *time.Timer
}

// AniListClient fetches anime metadata from AniList GraphQL in coalesced
// batches of up to 50 IDs with adaptive rate-limit pacing and a short TTL cache.
type AniListClient struct {
	endpoint    string
	httpClient  *http.Client
	userAgent   string
	batchWindow time.Duration
	batchBudget time.Duration
	now         func() time.Time
	sleep       func(context.Context, time.Duration) error

	limiter *rate.Limiter
	gate    pauseGate
	cache   *ttlCache[int, *AniListMedia]

	mu            sync.Mutex
	knownLimit    int
	cooldownUntil time.Time
	queue         *anilistBatch
}

// AniListOption configures an AniListClient.
type AniListOption func(*AniListClient)

// WithAniListEndpoint overrides the GraphQL URL (for tests).
func WithAniListEndpoint(rawURL string) AniListOption {
	return func(c *AniListClient) {
		if strings.TrimSpace(rawURL) != "" {
			c.endpoint = rawURL
		}
	}
}

// WithAniListHTTPClient sets the HTTP client used by AniListClient.
func WithAniListHTTPClient(hc *http.Client) AniListOption {
	return func(c *AniListClient) {
		if hc != nil {
			c.httpClient = hc
		}
	}
}

// WithAniListUserAgent sets the User-Agent header.
func WithAniListUserAgent(ua string) AniListOption {
	return func(c *AniListClient) {
		if strings.TrimSpace(ua) != "" {
			c.userAgent = ua
		}
	}
}

// WithAniListBatchWindow overrides the coalescing delay (for tests).
func WithAniListBatchWindow(d time.Duration) AniListOption {
	return func(c *AniListClient) {
		if d > 0 {
			c.batchWindow = d
		}
	}
}

// WithAniListClock overrides the clock (for tests).
func WithAniListClock(fn func() time.Time) AniListOption {
	return func(c *AniListClient) {
		if fn != nil {
			c.now = fn
		}
	}
}

// WithAniListSleep overrides the inline cooldown sleeper (for tests).
func WithAniListSleep(fn func(context.Context, time.Duration) error) AniListOption {
	return func(c *AniListClient) {
		if fn != nil {
			c.sleep = fn
		}
	}
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// NewAniListClient creates a new batched AniList GraphQL client.
func NewAniListClient(opts ...AniListOption) *AniListClient {
	c := &AniListClient{
		endpoint:    DefaultAniListURL,
		httpClient:  newConfinedHTTPClient(25 * time.Second),
		userAgent:   "silo-plugin-metadata-anime",
		batchWindow: anilistBatchWindow,
		batchBudget: anilistBatchBudget,
		now:         time.Now,
		sleep:       sleepContext,
		limiter:     rate.NewLimiter(rate.Every(time.Minute/anilistDefaultPerMin), anilistDefaultBurst),
		gate:        pauseGate{label: "anilist"},
		cache:       newTTLCache[int, *AniListMedia](anilistCacheTTL, anilistMaxCacheSize),
		knownLimit:  anilistDefaultPerMin,
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// FetchMany retrieves AniList media records for the given AniList IDs, serving
// warm cache hits immediately and coalescing cold IDs into 50-item GraphQL batches.
func (c *AniListClient) FetchMany(ctx context.Context, ids []int) (map[int]*AniListMedia, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := make(map[int]*AniListMedia, len(ids))
	var missing []int
	seen := make(map[int]struct{}, len(ids))
	now := c.now()

	for _, id := range ids {
		if id <= 0 {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		if media, ok := c.cache.get(id, now); ok {
			if media != nil {
				out[id] = media
			}
			continue
		}
		missing = append(missing, id)
	}

	if len(missing) == 0 {
		return out, nil
	}

	if err := c.gate.check(now); err != nil {
		return nil, err
	}

	waiters := make(map[int]<-chan anilistAnswer, len(missing))
	for _, id := range missing {
		waiters[id] = c.enqueue(id)
	}

	var firstErr error
	for id, ch := range waiters {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case ans := <-ch:
			if ans.err != nil {
				if firstErr == nil {
					firstErr = ans.err
				}
				continue
			}
			if ans.media != nil {
				out[id] = ans.media
			}
		}
	}
	if firstErr != nil {
		return nil, firstErr
	}
	return out, nil
}

func (c *AniListClient) enqueue(id int) <-chan anilistAnswer {
	ch := make(chan anilistAnswer, 1)

	c.mu.Lock()
	defer c.mu.Unlock()

	q := c.queue
	if q == nil {
		q = &anilistBatch{waiters: make(map[int][]chan anilistAnswer)}
		c.queue = q
		q.timer = time.AfterFunc(c.batchWindow, func() { c.flush(q) })
	}
	if _, queued := q.waiters[id]; !queued {
		q.ids = append(q.ids, id)
	}
	q.waiters[id] = append(q.waiters[id], ch)

	if len(q.ids) >= anilistMaxBatchSize {
		q.timer.Stop()
		c.queue = nil
		go c.runBatch(q)
	}
	return ch
}

func (c *AniListClient) flush(q *anilistBatch) {
	c.mu.Lock()
	if c.queue != q {
		c.mu.Unlock()
		return
	}
	c.queue = nil
	c.mu.Unlock()

	c.runBatch(q)
}

func (c *AniListClient) runBatch(b *anilistBatch) {
	ctx, cancel := context.WithTimeout(context.Background(), c.batchBudget)
	defer cancel()

	found, err := c.fetchBatch(ctx, b.ids)
	if err != nil {
		for _, chs := range b.waiters {
			for _, ch := range chs {
				ch <- anilistAnswer{err: err}
			}
		}
		return
	}

	toCache := make(map[int]*AniListMedia, len(b.ids))
	for _, id := range b.ids {
		toCache[id] = found[id]
	}
	c.cache.putBatch(toCache, c.now())

	for id, chs := range b.waiters {
		media := found[id]
		for _, ch := range chs {
			ch <- anilistAnswer{media: media}
		}
	}
}

func (c *AniListClient) setCooldownUntil(until time.Time) {
	c.mu.Lock()
	if until.After(c.cooldownUntil) {
		c.cooldownUntil = until
	}
	c.mu.Unlock()
}

func (c *AniListClient) waitCooldown(ctx context.Context) error {
	c.mu.Lock()
	until := c.cooldownUntil
	c.mu.Unlock()
	if wait := until.Sub(c.now()); wait > 0 {
		if err := c.sleep(ctx, wait); err != nil {
			return fmt.Errorf("%w: AniList cooldown wait: %s", ErrRateLimited, err.Error())
		}
	}
	return nil
}

func (c *AniListClient) waitGateAndCooldown(ctx context.Context) error {
	if err := c.gate.check(c.now()); err != nil {
		return err
	}
	if err := c.waitCooldown(ctx); err != nil {
		return err
	}
	return c.gate.check(c.now())
}

func (c *AniListClient) fetchBatch(ctx context.Context, ids []int) (map[int]*AniListMedia, error) {
	if err := c.waitGateAndCooldown(ctx); err != nil {
		return nil, err
	}
	if err := c.limiter.Wait(ctx); err != nil {
		return nil, fmt.Errorf("%w: %s", ErrRateLimited, err.Error())
	}
	// Re-check pause and cooldown after waking from limiter.Wait so queued
	// batches never fire into an active 429 pause or reset window.
	if err := c.waitGateAndCooldown(ctx); err != nil {
		return nil, err
	}

	payload := struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}{
		Query:     anilistBatchQuery,
		Variables: map[string]any{"ids": ids},
	}
	rawReq, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(rawReq))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.userAgent)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrUnavailable, err.Error())
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusTooManyRequests {
		c.observeRateLimitCap(resp.Header)
		wait := parseRetryAfter(resp.Header.Get("Retry-After"), c.now(), anilistDefaultPause)
		c.gate.pauseUntil(c.now().Add(wait), "HTTP 429")
		return nil, ErrRateLimited
	}
	c.observeRateHeaders(resp.Header)

	if sourceUnavailable(resp.StatusCode) {
		return nil, fmt.Errorf("%w: AniList HTTP %d", ErrUnavailable, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: AniList HTTP %d", ErrUnusableAnswer, resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, anilistMaxBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: read AniList body: %s", ErrUnavailable, err.Error())
	}
	if len(body) > anilistMaxBodyBytes {
		return nil, fmt.Errorf("%w: AniList response too large", ErrUnusableAnswer)
	}

	if maintenancePage(body) {
		return nil, fmt.Errorf("%w: AniList maintenance page", ErrUnavailable)
	}
	out, gqlErrs, err := decodeAniListBatchResponse(body)
	if err != nil {
		return nil, err
	}
	if len(gqlErrs) > 0 {
		for _, e := range gqlErrs {
			if e.Status == http.StatusTooManyRequests {
				wait := parseRetryAfter(resp.Header.Get("Retry-After"), c.now(), anilistDefaultPause)
				c.gate.pauseUntil(c.now().Add(wait), "GraphQL 429")
				return nil, ErrRateLimited
			}
			if sourceUnavailable(e.Status) || (e.Status == 0 && strings.EqualFold(strings.TrimSpace(e.Message), "Internal Server Error")) {
				return nil, fmt.Errorf("%w: AniList GraphQL %d: %s", ErrUnavailable, e.Status, e.Message)
			}
		}
		return nil, fmt.Errorf("%w: AniList GraphQL: %s", ErrUnusableAnswer, gqlErrs[0].Message)
	}
	return out, nil
}

type anilistGraphQLError struct {
	Message string `json:"message"`
	Status  int    `json:"status"`
}

func decodeAniListBatchResponse(body []byte) (map[int]*AniListMedia, []anilistGraphQLError, error) {
	var decoded struct {
		Data struct {
			Page struct {
				Media []*AniListMedia `json:"media"`
			} `json:"Page"`
		} `json:"data"`
		Errors []anilistGraphQLError `json:"errors"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, nil, fmt.Errorf("%w: decode AniList JSON: %w", ErrUnusableAnswer, err)
	}
	if len(decoded.Errors) > 0 {
		return nil, decoded.Errors, nil
	}

	out := make(map[int]*AniListMedia, len(decoded.Data.Page.Media))
	for _, m := range decoded.Data.Page.Media {
		if m != nil && m.ID > 0 {
			out[m.ID] = m
		}
	}
	return out, nil, nil
}

func (c *AniListClient) observeRateLimitCap(h http.Header) {
	if raw := strings.TrimSpace(h.Get("X-RateLimit-Limit")); raw != "" {
		if lim, err := strconv.Atoi(raw); err == nil && lim >= 5 && lim <= 300 {
			safe := max(lim-4, 4)
			c.mu.Lock()
			if safe != c.knownLimit {
				c.knownLimit = safe
				c.limiter.SetLimit(rate.Every(time.Minute / time.Duration(safe)))
			}
			c.mu.Unlock()
		}
	}
}

// observeRateHeaders adapts the client-side limiter when AniList changes its
// advertised per-minute quota (for example 30/min vs 90/min). When remaining
// hits 0 on a 200 OK response, short resets are awaited inline so Silo's bulk
// enrichment pass keeps flowing instead of aborting for an hour; longer resets
// fall back to a hard pause.
func (c *AniListClient) observeRateHeaders(h http.Header) {
	c.observeRateLimitCap(h)
	if raw := strings.TrimSpace(h.Get("X-RateLimit-Remaining")); raw == "0" {
		now := c.now()
		if resetRaw := strings.TrimSpace(h.Get("X-RateLimit-Reset")); resetRaw != "" {
			if epoch, err := strconv.ParseInt(resetRaw, 10, 64); err == nil {
				resetAt := time.Unix(epoch, 0)
				if wait := resetAt.Sub(now); wait > 0 {
					if wait <= anilistMaxInlineWait {
						c.setCooldownUntil(resetAt)
					} else {
						c.gate.pauseUntil(now.Add(min(wait, maxRetryAfter)), "X-RateLimit-Remaining: 0")
					}
					return
				}
			}
		}
		c.setCooldownUntil(now.Add(anilistSoftCooldown))
	}
}
