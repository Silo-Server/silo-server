package models

import "time"

// EpisodeInsertNumbers supplies file and provider coordinates for new rows.
// A nil pair means the display numbers already match that order.
type EpisodeInsertNumbers struct {
	FileSeason, FileEpisode         *int32
	ProviderSeason, ProviderEpisode *int32
	Provider                        *string
}

// Episode represents a row in the episodes table.
type Episode struct {
	ContentID               string // episode Sonyflake ID (PK)
	SeriesID                string
	SeasonID                string // FK to seasons.content_id
	SeasonNumber            int
	EpisodeNumber           int
	Title                   string
	DefaultMetadataLanguage string
	Overview                string
	AirDate                 *time.Time
	Runtime                 int // minutes
	RatingIMDB              *float64
	RatingTMDB              *float64
	ImdbID                  string
	TmdbID                  string
	TvdbID                  string
	StillPath               string
	StillSourcePath         string
	StillThumbhash          string
	MetadataS3Path          string
	MetadataEtag            string
	MetadataSource          string
	CreatedAt               time.Time
	UpdatedAt               time.Time
	// Conflict updates preserve the stored order.
	InsertNumbers EpisodeInsertNumbers `json:"-"`
	// MachineTranslatedFields is transient; see MediaItem.
	MachineTranslatedFields []string `json:"-"`
	// PendingTranslationLanguage is transient presentation metadata set by
	// batch localization: the viewer's language this episode's description is
	// missing, so an episode list can start on-view translation.
	PendingTranslationLanguage string `json:"-"`
	// LockedFields lists the fields a refresh keeps; see catalog.childLockedColumn.
	LockedFields []int
	// No metadata provider writes these; admin edits and seed imports do.
	SortTitle     string
	OriginalTitle string
	Tagline       string
	// ProviderSeasonNumber and ProviderEpisodeNumber are the episode's numbers in its
	// provider's default order when the series shows another; nil means the same.
	ProviderSeasonNumber  *int
	ProviderEpisodeNumber *int
	// Unlisted is true for an episode row the series' structure provider no
	// longer lists in its order.
	Unlisted bool `json:"-"`
}

// ProviderNumbers are the episode's season and episode numbers in its
// provider's default order: the stored provider numbers when the series shows
// another order, else the shown ones.
func (e *Episode) ProviderNumbers() (season, episode int) {
	if e.ProviderSeasonNumber != nil && e.ProviderEpisodeNumber != nil {
		return *e.ProviderSeasonNumber, *e.ProviderEpisodeNumber
	}
	return e.SeasonNumber, e.EpisodeNumber
}
