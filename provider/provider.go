package provider

import (
	"context"
	"fmt"
	"html"
	"math"
	"regexp"
	"sort"
	"strings"
	"sync"
)

var (
	htmlBreakRe   = regexp.MustCompile(`(?i)<br\s*/?>`)
	htmlTagRe     = regexp.MustCompile(`<[^>]+>`)
	multiSpaceRe  = regexp.MustCompile(`[ \t]+`)
	multiNewlineR = regexp.MustCompile(`\n{3,}`)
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

	contentType := normalizeContentType(req.ContentType)
	if contentType == "" {
		return nil, nil
	}

	extIDs := normalizeExternalIDs(req.ExternalIDs)
	mapping, err := c.mapper.Lookup(ctx, contentType, extIDs)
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

	return buildResult(contentType, orderedAniList, malMedia, cfg), nil
}

// GetImages returns high-resolution AniList (and optional MAL) artwork for an
// already-identified anime movie, series, or specific TVDB season.
func (c *Client) GetImages(ctx context.Context, req ImageRequest) ([]Image, error) {
	cfg := c.Config()
	if !cfg.IncludeArtwork || (!cfg.EnableAniList && !cfg.UseMAL()) {
		return nil, nil
	}

	contentType := normalizeContentType(req.ContentType)
	if contentType == "" {
		return nil, nil
	}

	extIDs := normalizeExternalIDs(req.ExternalIDs)
	mapping, err := c.mapper.Lookup(ctx, contentType, extIDs)
	if err != nil {
		return nil, err
	}
	if len(mapping.Entries) == 0 {
		return nil, nil
	}

	seenURL := make(map[string]struct{})
	var images []Image
	addImage := func(img Image) {
		img.URL = strings.TrimSpace(img.URL)
		if img.URL == "" || !strings.HasPrefix(img.URL, "https://") {
			return
		}
		key := img.Kind + "|" + img.URL
		if _, dup := seenURL[key]; dup {
			return
		}
		seenURL[key] = struct{}{}
		images = append(images, img)
	}

	if cfg.EnableAniList {
		alIDs := mapping.AniListIDs()
		if len(alIDs) > 0 {
			fetched, err := c.anilist.FetchMany(ctx, alIDs)
			if err != nil {
				return nil, err
			}
			seasonByID := mapping.SeasonMap()

			if req.SeasonNumber != nil && contentType == "series" {
				want := *req.SeasonNumber
				matchedExact := false
				for _, id := range alIDs {
					m := fetched[id]
					if m == nil {
						continue
					}
					if s, ok := seasonByID[id]; ok && s == want {
						seasonCopy := s
						if u := m.BestCoverURL(); u != "" {
							addImage(Image{Kind: "poster", URL: u, SeasonNumber: &seasonCopy})
							matchedExact = true
						}
						if u := strings.TrimSpace(m.BannerImage); u != "" {
							addImage(Image{Kind: "banner", URL: u, SeasonNumber: &seasonCopy})
						}
					}
				}
				// Offer primary series poster as fallback if no season-specific AniList entry exists.
				if !matchedExact {
					if primary := fetched[alIDs[0]]; primary != nil {
						if u := primary.BestCoverURL(); u != "" {
							addImage(Image{Kind: "poster", URL: u})
						}
					}
				}
				return images, nil
			}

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
				if contentType == "series" {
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

	if cfg.UseMAL() && req.SeasonNumber == nil {
		malID := mapping.Primary().MALID
		if malID > 0 {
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

func buildResult(contentType string, alMedia []*AniListMedia, malMedia *MALMedia, cfg Config) *Result {
	res := &Result{
		RatingSources: make(map[string]RatingSource, 2),
	}

	if len(alMedia) > 0 {
		primary := alMedia[0]

		res.OriginalTitle = firstNonEmpty(primary.Title.Native, primary.Title.Romaji)
		res.TitleAliases = collectAniListAliases(alMedia)
		if desc := cleanDescription(primary.Description); desc != "" {
			res.Overview = desc
			res.OverviewLanguage = "en"
		}
		res.Year = firstYear(primary)
		if contentType == "movie" {
			res.ReleaseDate = primary.StartDate.FormatISO()
			if primary.Duration > 0 {
				res.Runtime = primary.Duration
			}
		} else {
			res.FirstAirDate = earliestStartDate(alMedia)
			res.ShowStatus = aggregateSeriesStatus(alMedia)
			if res.ShowStatus == "Ended" {
				res.LastAirDate = latestEndDate(alMedia)
			}
		}

		if cc := normalizeCountryCode(primary.CountryOfOrigin); cc != "" {
			res.Countries = []string{cc}
			res.OriginalLanguage = languageForCountry(cc)
		}
		res.Genres = cleanStringList(primary.Genres)

		if score, votes := aggregateAniListRating(alMedia, cfg.MultiSeasonRating); score > 0 {
			res.RatingSources[RatingSourceAniList] = RatingSource{
				Score: score,
				Votes: votes,
			}
		}
		if cfg.IncludeStudios {
			res.Studios = collectAniListStudios(alMedia)
		}
		if cfg.IncludeTags && cfg.MaxTags > 0 {
			res.Keywords = collectAniListTags(alMedia, cfg.MinTagRank, cfg.HideSpoilerTags, cfg.MaxTags)
		}
		if cfg.IncludePeople {
			res.People = collectAniListPeople(primary)
		}
		if cfg.IncludeTrailers {
			res.Videos = collectAniListVideos(alMedia)
		}
		if cfg.IncludeArtwork {
			res.PosterURL = primary.BestCoverURL()
		}
	}

	if malMedia != nil {
		if malMedia.Score > 0 {
			score := math.Round(malMedia.Score*100) / 10 // 0-10 -> 0-100 rounded to 0.1
			if score > 100 {
				score = 100
			}
			res.RatingSources[RatingSourceMyAnimeList] = RatingSource{
				Score: score,
				Votes: malMedia.ScoredBy,
			}
		}
		if res.OriginalTitle == "" {
			res.OriginalTitle = firstNonEmpty(malMedia.TitleJapanese, malMedia.Title)
		}
		if len(res.TitleAliases) == 0 {
			res.TitleAliases = collectMALAliases(malMedia)
		}
		if res.Overview == "" {
			if desc := cleanDescription(malMedia.Synopsis); desc != "" {
				res.Overview = desc
				res.OverviewLanguage = "en"
			}
		}
		if res.Year == 0 && malMedia.Year > 0 {
			res.Year = malMedia.Year
		}
		if contentType == "movie" {
			if res.ReleaseDate == "" {
				res.ReleaseDate = malMedia.StartDate
			}
			if res.Runtime == 0 && malMedia.DurationMinutes > 0 {
				res.Runtime = malMedia.DurationMinutes
			}
		} else {
			if res.FirstAirDate == "" {
				res.FirstAirDate = malMedia.StartDate
			}
			if res.ShowStatus == "" {
				res.ShowStatus = normalizeMALStatus(malMedia.Status)
			}
			if res.ShowStatus == "Ended" && res.LastAirDate == "" {
				res.LastAirDate = malMedia.EndDate
			}
		}
		if len(res.Genres) == 0 {
			res.Genres = cleanStringList(malMedia.Genres)
		}
		if cfg.IncludeStudios && len(res.Studios) == 0 {
			res.Studios = cleanStringList(malMedia.Studios)
		}
		if cfg.IncludeTrailers && len(res.Videos) == 0 && malMedia.TrailerYouTube != "" {
			res.Videos = []Video{{
				ProviderKey: fmt.Sprintf("mal:%d:%s", malMedia.ID, malMedia.TrailerYouTube),
				Kind:        "trailer",
				Site:        "youtube",
				SiteKey:     malMedia.TrailerYouTube,
				Name:        "Official Trailer",
				IsOfficial:  true,
			}}
		}
		if cfg.IncludeArtwork && res.PosterURL == "" && strings.HasPrefix(malMedia.PosterURL, "https://") {
			res.PosterURL = malMedia.PosterURL
		}
	}

	if len(res.RatingSources) == 0 {
		res.RatingSources = nil
	}
	return res
}

func aggregateAniListRating(entries []*AniListMedia, mode string) (float64, int64) {
	if len(entries) == 0 {
		return 0, 0
	}
	if mode == MultiSeasonFirstSeason || len(entries) == 1 {
		return entries[0].Score(), entries[0].VoteCount()
	}

	var (
		weightedSum float64
		totalWeight float64
		totalVotes  int64
	)
	for _, m := range entries {
		score := m.Score()
		if score <= 0 {
			continue
		}
		votes := m.VoteCount()
		weight := float64(votes)
		if weight <= 0 {
			weight = float64(max(m.Popularity, 1))
		}
		weightedSum += score * weight
		totalWeight += weight
		totalVotes += votes
	}
	if totalWeight <= 0 {
		return 0, 0
	}
	avg := math.Round((weightedSum/totalWeight)*10) / 10
	return avg, totalVotes
}

func collectAniListStudios(entries []*AniListMedia) []string {
	var mainAnim, otherAnim, producers []string
	seen := make(map[string]struct{})
	addUnique := func(dst *[]string, name string) {
		name = strings.TrimSpace(name)
		if name == "" {
			return
		}
		key := strings.ToLower(name)
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		*dst = append(*dst, name)
	}

	for _, m := range entries {
		for _, edge := range m.Studios.Edges {
			if edge.Node.IsAnimationStudio && edge.IsMain {
				addUnique(&mainAnim, edge.Node.Name)
			}
		}
	}
	for _, m := range entries {
		for _, edge := range m.Studios.Edges {
			if edge.Node.IsAnimationStudio && !edge.IsMain {
				addUnique(&otherAnim, edge.Node.Name)
			}
		}
	}
	out := append(mainAnim, otherAnim...)
	if len(out) > 0 {
		return out
	}
	for _, m := range entries {
		for _, edge := range m.Studios.Edges {
			if edge.IsMain {
				addUnique(&producers, edge.Node.Name)
			}
		}
	}
	return producers
}

func collectAniListTags(entries []*AniListMedia, minRank int, hideSpoilers bool, maxTags int) []string {
	type rankedTag struct {
		name string
		rank int
	}
	best := make(map[string]rankedTag)
	spoiled := make(map[string]struct{})

	for _, m := range entries {
		for _, tag := range m.Tags {
			name := strings.TrimSpace(tag.Name)
			if name == "" {
				continue
			}
			key := strings.ToLower(name)
			if hideSpoilers && (tag.IsMediaSpoiler || tag.IsGeneralSpoiler) {
				spoiled[key] = struct{}{}
				continue
			}
			if tag.Rank < minRank {
				continue
			}
			if cur, exists := best[key]; !exists || tag.Rank > cur.rank {
				best[key] = rankedTag{name: name, rank: tag.Rank}
			}
		}
	}

	tags := make([]rankedTag, 0, len(best))
	for key, rt := range best {
		if _, isSpoiler := spoiled[key]; isSpoiler {
			continue
		}
		tags = append(tags, rt)
	}
	sort.Slice(tags, func(i, j int) bool {
		if tags[i].rank != tags[j].rank {
			return tags[i].rank > tags[j].rank
		}
		return tags[i].name < tags[j].name
	})
	if len(tags) > maxTags {
		tags = tags[:maxTags]
	}
	out := make([]string, len(tags))
	for i, rt := range tags {
		out[i] = rt.name
	}
	return out
}

func collectAniListAliases(entries []*AniListMedia) []TitleAlias {
	if len(entries) == 0 {
		return nil
	}
	primary := entries[0]
	var out []TitleAlias
	seen := make(map[string]struct{})
	add := func(title, lang, kind string) {
		title = strings.TrimSpace(title)
		if title == "" {
			return
		}
		key := strings.ToLower(title)
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		out = append(out, TitleAlias{Title: title, Language: lang, Kind: kind})
	}

	add(primary.Title.Native, languageForCountry(normalizeCountryCode(primary.CountryOfOrigin)), "original")
	add(primary.Title.Romaji, "ja-Latn", "alternate")
	add(primary.Title.English, "en", "localized")
	for _, syn := range primary.Synonyms {
		if len(out) >= 10 {
			break
		}
		add(syn, "", "alternate")
	}
	return out
}

func collectMALAliases(m *MALMedia) []TitleAlias {
	var out []TitleAlias
	seen := make(map[string]struct{})
	add := func(title, lang, kind string) {
		title = strings.TrimSpace(title)
		if title == "" {
			return
		}
		key := strings.ToLower(title)
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		out = append(out, TitleAlias{Title: title, Language: lang, Kind: kind})
	}
	add(m.TitleJapanese, "ja", "original")
	add(m.Title, "ja-Latn", "alternate")
	add(m.TitleEnglish, "en", "localized")
	for _, syn := range m.Synonyms {
		if len(out) >= 10 {
			break
		}
		add(syn, "", "alternate")
	}
	return out
}

func collectAniListPeople(m *AniListMedia) []Person {
	var out []Person
	seen := make(map[string]struct{})
	order := 0

	for _, edge := range m.Characters.Edges {
		charName := strings.TrimSpace(edge.Node.Name.Full)
		for _, va := range edge.VoiceActors {
			name := strings.TrimSpace(va.Name.Full)
			if name == "" {
				continue
			}
			key := "actor|" + strings.ToLower(name) + "|" + strings.ToLower(charName)
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, Person{
				Name:      name,
				Kind:      "actor",
				Character: charName,
				SortOrder: order,
				PhotoURL:  strings.TrimSpace(va.Image.Large),
			})
			order++
			break // primary Japanese voice actor per character
		}
	}

	for _, edge := range m.Staff.Edges {
		kind := mapAniListStaffRole(edge.Role)
		if kind == "" {
			continue
		}
		name := strings.TrimSpace(edge.Node.Name.Full)
		if name == "" {
			continue
		}
		key := kind + "|" + strings.ToLower(name)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, Person{
			Name:      name,
			Kind:      kind,
			SortOrder: order,
			PhotoURL:  strings.TrimSpace(edge.Node.Image.Large),
		})
		order++
	}
	return out
}

func mapAniListStaffRole(role string) string {
	r := strings.ToLower(strings.TrimSpace(role))
	switch {
	case r == "director" || strings.HasPrefix(r, "chief director") || strings.HasPrefix(r, "series director"):
		return "director"
	case strings.HasPrefix(r, "original creator") || strings.HasPrefix(r, "original story"):
		return "creator"
	case strings.HasPrefix(r, "series composition") || r == "script" || r == "screenplay":
		return "writer"
	case r == "music" || strings.HasPrefix(r, "music composition"):
		return "composer"
	default:
		return ""
	}
}

func collectAniListVideos(entries []*AniListMedia) []Video {
	var out []Video
	seen := make(map[string]struct{})
	for _, m := range entries {
		if m.Trailer == nil {
			continue
		}
		site := strings.ToLower(strings.TrimSpace(m.Trailer.Site))
		key := strings.TrimSpace(m.Trailer.ID)
		if key == "" || (site != "youtube" && site != "dailymotion") {
			continue
		}
		dedup := site + "|" + key
		if _, dup := seen[dedup]; dup {
			continue
		}
		seen[dedup] = struct{}{}
		name := "Official Trailer"
		if title := firstNonEmpty(m.Title.English, m.Title.Romaji); title != "" && len(entries) > 1 {
			name = title + " - Trailer"
		}
		out = append(out, Video{
			ProviderKey: fmt.Sprintf("anilist:%d:%s", m.ID, key),
			Kind:        "trailer",
			Site:        site,
			SiteKey:     key,
			Name:        name,
			IsOfficial:  true,
		})
	}
	return out
}

func firstYear(m *AniListMedia) int {
	if m.StartDate.Year > 0 {
		return m.StartDate.Year
	}
	if m.SeasonYear > 0 {
		return m.SeasonYear
	}
	return 0
}

func earliestStartDate(entries []*AniListMedia) string {
	best := ""
	for _, m := range entries {
		d := m.StartDate.FormatISO()
		if d != "" && (best == "" || d < best) {
			best = d
		}
	}
	return best
}

func latestEndDate(entries []*AniListMedia) string {
	best := ""
	for _, m := range entries {
		d := m.EndDate.FormatISO()
		if d != "" && (best == "" || d > best) {
			best = d
		}
	}
	return best
}

func aggregateSeriesStatus(entries []*AniListMedia) string {
	hasEnded := false
	for _, m := range entries {
		switch strings.ToUpper(strings.TrimSpace(m.Status)) {
		case "RELEASING", "NOT_YET_RELEASED", "HIATUS":
			return "Continuing"
		case "FINISHED", "CANCELLED":
			hasEnded = true
		}
	}
	if hasEnded {
		return "Ended"
	}
	return ""
}

func normalizeMALStatus(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "currently_airing", "currently airing", "not_yet_aired", "not yet aired":
		return "Continuing"
	case "finished_airing", "finished airing":
		return "Ended"
	default:
		return ""
	}
}

func cleanDescription(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	s := htmlBreakRe.ReplaceAllString(raw, "\n")
	s = htmlTagRe.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	// Strip common boilerplate attributions appended by AniList/MAL.
	for _, marker := range []string{"(Source:", "[Written by MAL Rewrite]"} {
		if idx := strings.LastIndex(s, marker); idx > 0 {
			s = s[:idx]
		}
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = multiSpaceRe.ReplaceAllString(s, " ")
	s = multiNewlineR.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
}

func normalizeCountryCode(raw string) string {
	s := strings.ToUpper(strings.TrimSpace(raw))
	if len(s) == 2 && s[0] >= 'A' && s[0] <= 'Z' && s[1] >= 'A' && s[1] <= 'Z' {
		return s
	}
	return ""
}

func languageForCountry(cc string) string {
	switch cc {
	case "JP":
		return "ja"
	case "CN", "TW":
		return "zh"
	case "KR":
		return "ko"
	default:
		return ""
	}
}

func cleanStringList(items []string) []string {
	out := make([]string, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for _, s := range items {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		key := strings.ToLower(s)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, s)
	}
	return out
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func normalizeExternalIDs(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		nk := strings.ToLower(strings.TrimSpace(k))
		nv := strings.TrimSpace(v)
		if nk != "" && nv != "" {
			out[nk] = nv
		}
	}
	return out
}
