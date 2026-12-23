package provider

// Rating source keys declared in manifest.json and emitted under ratings.sources.
// Silo keeps a source key only when the capability declares it in manifest.json.
const (
	// RatingSourceAniList is AniList's score (0-100 percentage).
	RatingSourceAniList = "anilist"
	// RatingSourceMyAnimeList is MyAnimeList's score (0-100 normalized, displayed /10).
	RatingSourceMyAnimeList = "myanimelist"
)

// RatingSourceKeys returns every rating source key the provider can emit, in
// sorted order, for manifest parity tests.
func RatingSourceKeys() []string {
	return []string{RatingSourceAniList, RatingSourceMyAnimeList}
}

// Request is one enrichment lookup for a movie or series already identified by
// a primary metadata provider such as TVDB or TMDB.
type Request struct {
	ExternalIDs map[string]string // keys "tvdb", "tmdb" and "imdb"
	ContentType string // "movie" or "series"
}

// ImageRequest is one artwork lookup for an already identified item or season.
type ImageRequest struct {
	ExternalIDs  map[string]string
	ContentType  string // "movie" or "series"
	SeasonNumber *int
}

// RatingSource holds one rating source normalized to Silo's 0-100 scale.
type RatingSource struct {
	Score float64
	Votes int64
}

// TitleAlias is an alternate title (for example Romaji or native Japanese) that
// improves search in Silo without overriding the primary provider's title.
type TitleAlias struct {
	Title    string
	Language string
	Kind     string // "original", "localized", or "alternate"
}

// Person represents a voice actor or key staff member returned on full refresh.
type Person struct {
	Name      string
	Kind      string // "actor", "director", "writer", "creator", "composer"
	Character string
	SortOrder int
	PhotoURL  string
}

// Video represents a remote trailer or teaser.
type Video struct {
	ProviderKey string
	Kind        string // "trailer"
	Site        string // "youtube", "dailymotion"
	SiteKey     string
	Name        string
	IsOfficial  bool
}

// Image represents a remote artwork candidate returned by GetImages.
type Image struct {
	Kind         string // "poster", "banner"
	URL          string
	SeasonNumber *int
}

// Result is what one anime enrichment lookup contributes. Every field is
// optional: Silo merges scalar fields fill-empty, unions studios and keywords,
// and merges rating sources per key. Identity fields (ProviderIds) and
// unioned Countries are never emitted by this enrichment-only provider.
type Result struct {
	OriginalTitle    string
	TitleAliases     []TitleAlias
	Overview         string
	OverviewLanguage string
	Year             int
	ReleaseDate      string // movies only (YYYY-MM-DD)
	FirstAirDate     string // series only (YYYY-MM-DD)
	LastAirDate      string // series only (YYYY-MM-DD)
	Runtime          int    // minutes
	OriginalLanguage string
	Genres           []string
	Studios          []string
	Keywords         []string
	ShowStatus       string // "Continuing" or "Ended"
	RatingSources    map[string]RatingSource
	People           []Person
	Videos           []Video
	PosterURL        string
}

// A partial response completes bulk enrichment. Require a rating, artwork,
// descriptive content or a mergeable list before giving up a retry. Basic
// fill-empty fields like year, status and language alone rarely add anything.
func (r *Result) hasPartialEnrichment() bool {
	return len(r.RatingSources) > 0 || r.PosterURL != "" || r.Overview != "" ||
		len(r.TitleAliases) > 0 || len(r.Genres) > 0 || len(r.Studios) > 0 ||
		len(r.Keywords) > 0 || len(r.People) > 0 || len(r.Videos) > 0
}
