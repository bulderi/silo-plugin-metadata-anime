package provider

import (
	"fmt"
	"html"
	"math"
	"net/url"
	"regexp"
	"sort"
	"strings"
)

var (
	htmlBreakRe   = regexp.MustCompile(`(?i)<br\s*/?>`)
	htmlTagRe     = regexp.MustCompile(`<[^>]+>`)
	multiSpaceRe  = regexp.MustCompile(`[ \t]+`)
	multiNewlineR = regexp.MustCompile(`\n{3,}`)
)

func buildResult(kind contentKind, primary *AniListMedia, alMedia []*AniListMedia, malMedia *MALMedia, cfg Config) *Result {
	res := &Result{
		RatingSources: make(map[string]RatingSource, 2),
	}

	if primary != nil {
		res.OriginalTitle = firstNonEmpty(primary.Title.Native, primary.Title.Romaji)
		nativeLang := languageForCountry(normalizeCountryCode(primary.CountryOfOrigin))
		res.OriginalLanguage = nativeLang
		res.TitleAliases = collectAliases(primary.Title.Native, nativeLang, primary.Title.Romaji, primary.Title.English, primary.Synonyms)
		if desc := cleanDescription(primary.Description); desc != "" {
			res.Overview = desc
			res.OverviewLanguage = "en"
		}
		res.Year = firstYear(primary)
		if kind == contentKindMovie {
			res.ReleaseDate = primary.StartDate.FormatISO()
			if primary.Duration > 0 {
				res.Runtime = primary.Duration
			}
		} else {
			res.FirstAirDate = primary.StartDate.FormatISO()
		}

		res.Genres = cleanStringList(primary.Genres)

		if cfg.IncludePeople {
			res.People = collectAniListPeople(primary)
		}
		if cfg.IncludeArtwork {
			res.PosterURL = ValidHTTPSURL(primary.BestCoverURL())
		}
	}

	if len(alMedia) > 0 {
		if kind == contentKindSeries {
			res.ShowStatus = aggregateSeriesStatus(alMedia)
			if res.ShowStatus == "Ended" {
				res.LastAirDate = latestEndDate(alMedia)
			}
		}
		if score, votes := aggregateAniListRating(primary, alMedia, cfg.MultiSeasonRating); score > 0 {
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
	}

	if malMedia != nil {
		if malMedia.Score > 0 {
			score := math.Round(malMedia.Score*100) / 10 // 0-10 -> 0-100 rounded to 0.1
			if score > 100 {
				score = 100
			}
			if score > 0 {
				res.RatingSources[RatingSourceMyAnimeList] = RatingSource{
					Score: score,
					Votes: malMedia.ScoredBy,
				}
			}
		}
		if res.OriginalTitle == "" {
			res.OriginalTitle = firstNonEmpty(malMedia.TitleJapanese, malMedia.Title)
		}
		if len(res.TitleAliases) == 0 {
			res.TitleAliases = collectAliases(malMedia.TitleJapanese, "ja", malMedia.Title, malMedia.TitleEnglish, malMedia.Synonyms)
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
		if kind == contentKindMovie {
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
		if cfg.IncludeArtwork && res.PosterURL == "" {
			res.PosterURL = ValidHTTPSURL(malMedia.PosterURL)
		}
	}

	if cfg.IncludeTrailers {
		res.Videos = collectVideos(primary, alMedia, malMedia)
	}
	if len(res.RatingSources) == 0 {
		res.RatingSources = nil
	}
	return res
}

// aggregateAniListRating computes either the Season-1 score or a weighted
// multi-season average. When any rated season reports exact vote counts from
// stats.scoreDistribution, weighting uses only those vote counts so popularity
// numbers (a different scale) are never mixed with votes. When no season has
// vote counts, it falls back to Popularity (or equal weights).
func aggregateAniListRating(primary *AniListMedia, entries []*AniListMedia, mode string) (float64, int64) {
	if len(entries) == 0 {
		return 0, 0
	}
	if mode == MultiSeasonFirstSeason {
		return primary.Score(), primary.VoteCount()
	}
	if len(entries) == 1 {
		return entries[0].Score(), entries[0].VoteCount()
	}

	var (
		voteWeightedSum float64
		totalVotes      int64
		popWeightedSum  float64
		totalPop        float64
	)
	for _, m := range entries {
		score := m.Score()
		if score <= 0 {
			continue
		}
		if votes := m.VoteCount(); votes > 0 {
			voteWeightedSum += score * float64(votes)
			totalVotes += votes
		}
		pop := float64(max(m.Popularity, 1))
		popWeightedSum += score * pop
		totalPop += pop
	}
	if totalVotes > 0 {
		avg := math.Round((voteWeightedSum/float64(totalVotes))*10) / 10
		return avg, totalVotes
	}
	if totalPop > 0 {
		avg := math.Round((popWeightedSum/totalPop)*10) / 10
		return avg, 0
	}
	return 0, 0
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
	if maxTags <= 0 {
		return nil
	}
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

func collectAliases(native, nativeLang, romaji, english string, synonyms []string) []TitleAlias {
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

	add(native, nativeLang, "original")
	add(romaji, "ja-Latn", "alternate")
	add(english, "en", "localized")
	for _, syn := range synonyms {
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
				PhotoURL:  ValidHTTPSURL(va.Image.Large),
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
			PhotoURL:  ValidHTTPSURL(edge.Node.Image.Large),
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

func aniListTrailer(m *AniListMedia) (string, string) {
	if m == nil || m.Trailer == nil {
		return "", ""
	}
	site := strings.ToLower(strings.TrimSpace(m.Trailer.Site))
	if site != "youtube" && site != "dailymotion" {
		return "", ""
	}
	return site, strings.TrimSpace(m.Trailer.ID)
}

func collectVideos(primary *AniListMedia, entries []*AniListMedia, mal *MALMedia) []Video {
	var out []Video
	seen := make(map[string]struct{})
	// Only a usable primary trailer takes precedence over MAL.
	if _, key := aniListTrailer(primary); key == "" && mal != nil && mal.TrailerYouTube != "" {
		out = append(out, Video{
			ProviderKey: fmt.Sprintf("mal:%d:%s", mal.ID, mal.TrailerYouTube),
			Kind:        "trailer",
			Site:        "youtube",
			SiteKey:     mal.TrailerYouTube,
			Name:        "Official Trailer",
			IsOfficial:  true,
		})
		seen["youtube|"+mal.TrailerYouTube] = struct{}{}
	}
	for _, m := range entries {
		site, key := aniListTrailer(m)
		if key == "" {
			continue
		}
		dedup := site + "|" + key
		if _, dup := seen[dedup]; dup {
			continue
		}
		seen[dedup] = struct{}{}
		name := "Official Trailer"
		if m != primary || len(entries) > 1 {
			if title := firstNonEmpty(m.Title.English, m.Title.Romaji, m.Title.Native); title != "" {
				name = title + " - Trailer"
			} else if m != primary {
				name = "Season Trailer"
			}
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

// ValidHTTPSURL trims raw and returns it if it is a valid HTTPS URL with a
// non-empty host, no userinfo, and no ASCII control bytes; otherwise it returns "".
func ValidHTTPSURL(raw string) string {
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
