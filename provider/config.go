package provider

import "strings"

// Multi-season rating aggregation strategies.
const (
	MultiSeasonWeighted    = "weighted"
	MultiSeasonFirstSeason = "first_season"
)

// Config holds the user-configurable settings for the anime enrichment provider.
// Zero-configuration defaults enable AniList with spoiler-free tags, animation
// studios, artwork, voice actors/staff, trailers, and vote-weighted multi-season
// ratings, while leaving optional MyAnimeList lookups disabled until opted in.
type Config struct {
	// Sources
	PreferRetries bool
	EnableAniList bool
	EnableJikan   bool
	MALClientID   string

	// Enrichment options
	IncludeTags       bool
	MinTagRank        int
	HideSpoilerTags   bool
	MaxTags           int
	IncludeStudios    bool
	IncludeArtwork    bool
	IncludePeople     bool
	IncludeTrailers   bool
	MultiSeasonRating string
}

// DefaultConfig returns the out-of-the-box configuration requiring zero keys.
func DefaultConfig() Config {
	return Config{
		EnableAniList:     true,
		EnableJikan:       false,
		MALClientID:       "",
		IncludeTags:       true,
		MinTagRank:        60,
		HideSpoilerTags:   true,
		MaxTags:           15,
		IncludeStudios:    true,
		IncludeArtwork:    true,
		IncludePeople:     true,
		IncludeTrailers:   true,
		MultiSeasonRating: MultiSeasonWeighted,
	}
}

// Normalize clamps numeric ranges and normalizes enum fields on a copy of c.
func (c Config) Normalize() Config {
	c.MALClientID = strings.TrimSpace(c.MALClientID)
	if c.MinTagRank < 0 {
		c.MinTagRank = 0
	} else if c.MinTagRank > 100 {
		c.MinTagRank = 100
	}
	if c.MaxTags < 0 {
		c.MaxTags = 0
	} else if c.MaxTags > 50 {
		c.MaxTags = 50
	}
	switch strings.ToLower(strings.TrimSpace(c.MultiSeasonRating)) {
	case MultiSeasonFirstSeason:
		c.MultiSeasonRating = MultiSeasonFirstSeason
	default:
		c.MultiSeasonRating = MultiSeasonWeighted
	}
	return c
}

// UseMAL reports whether any MyAnimeList source (official API v2 or Jikan v4)
// is enabled.
func (c Config) UseMAL() bool {
	return c.MALClientID != "" || c.EnableJikan
}
