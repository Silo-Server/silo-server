package catalog

import (
	"slices"
	"strings"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/models"
)

// These match metadata.FieldName and its siblings. Catalog cannot import
// metadata because metadata already depends on catalog.
const (
	fieldOverviewLocked      = 1
	fieldGenresLocked        = 2
	fieldStudiosLocked       = 3
	fieldCastLocked          = 4
	fieldCrewLocked          = 5
	fieldRatingLocked        = 6
	fieldRuntimeLocked       = 7
	fieldTagsLocked          = 8
	fieldContentRatingLocked = 9
	fieldImagesLocked        = 10
	fieldAirScheduleLocked   = 11
	fieldReleaseDatesLocked  = 13
	// One lock per artwork slot, on the row that shows it. FieldImages still
	// locks every slot of an item, and of its seasons and episodes.
	fieldPosterLocked   = 14
	fieldBackdropLocked = 15
	fieldLogoLocked     = 16
	fieldStillLocked    = 17

	fieldSeriesLocked = 18
)

// artworkSlotLocked reports whether a row's locked_fields keep slotField's
// image: the slot's own lock, or FieldImages, which locks every slot.
func artworkSlotLocked(locks []int, slotField int) bool {
	return slices.Contains(locks, fieldImagesLocked) || slices.Contains(locks, slotField)
}

// Machine-translated field names, as MachineTranslatedFields reports them.
const (
	MachineTranslatedOverview = "overview"
	MachineTranslatedTagline  = "tagline"
)

// applyItemLocalization merges a localization onto a clone of item. Only
// non-empty localized fields override the base, the title and artwork only when
// the row is in another language, and the overview and tagline as
// localizedTextApplies decides — localization rows are
// legitimately partial (an AI translation carries only overview/tagline; a
// provider row may lack a tagline or logo), and an empty field must fall back
// to the base value rather than blank it. Base artwork served from a cached
// copy of a local sidecar is language-neutral and outranks provider artwork,
// so a localized image never replaces it. A poster taken from the video
// (libraryPoster) is not library artwork and gives way.
func applyItemLocalization(item *models.MediaItem, loc *models.MediaItemLocalization) *models.MediaItem {
	localized := cloneMediaItem(item)
	if localized == nil || loc == nil {
		return localized
	}
	// The markers describe this localization only, never a previous one.
	localized.MachineTranslatedFields = nil
	inRowLanguage := sameMetadataLanguage(item.DefaultMetadataLanguage, loc.Language)
	// A locked title is the admin's, shown in every language as a season's or
	// an episode's is.
	if !inRowLanguage && !slices.Contains(item.LockedFields, fieldNameLocked) {
		if loc.Title != "" {
			localized.Title = loc.Title
		}
		if loc.SortTitle != "" {
			localized.SortTitle = loc.SortTitle
		}
	}
	if loc.Overview != "" && overviewApplies(item.LockedFields, loc.OverviewSource) &&
		localizedTextApplies(item.OverviewTextLanguage(), item.DefaultMetadataLanguage, loc.Language, loc.OverviewSource) {
		localized.Overview = loc.Overview
		if loc.OverviewSource == models.LocalizationSourceAI {
			localized.MachineTranslatedFields = append(localized.MachineTranslatedFields, MachineTranslatedOverview)
		}
	}
	// The overview's lock covers the tagline.
	if loc.Tagline != "" && overviewApplies(item.LockedFields, loc.TaglineSource) &&
		localizedTextApplies(item.TaglineTextLanguage(), item.DefaultMetadataLanguage, loc.Language, loc.TaglineSource) {
		localized.Tagline = loc.Tagline
		if loc.TaglineSource == models.LocalizationSourceAI {
			localized.MachineTranslatedFields = append(localized.MachineTranslatedFields, MachineTranslatedTagline)
		}
	}
	if inRowLanguage {
		return localized
	}
	// A locked slot shows the image the admin chose in every language.
	locked := func(slotField int) bool { return artworkSlotLocked(item.LockedFields, slotField) }
	if !locked(fieldPosterLocked) && loc.PosterPath != "" && !libraryPoster(item) {
		localized.PosterPath = loc.PosterPath
		localized.PosterSourcePath = loc.PosterSourcePath
		localized.PosterThumbhash = loc.PosterThumbhash
	}
	if !locked(fieldBackdropLocked) && loc.BackdropPath != "" && !artworkkey.IsLocal(item.BackdropPath) {
		localized.BackdropPath = loc.BackdropPath
		localized.BackdropSourcePath = loc.BackdropSourcePath
		localized.BackdropThumbhash = loc.BackdropThumbhash
	}
	if !locked(fieldLogoLocked) && loc.LogoPath != "" && !artworkkey.IsLocal(item.LogoPath) {
		localized.LogoPath = loc.LogoPath
		localized.LogoSourcePath = loc.LogoSourcePath
	}
	return localized
}

// libraryPoster reports whether item's poster is a cached copy of library
// artwork. A frame the extras frame task took from the movie's own video
// (StillSourceFramePrefix) is stored under the same local keys, but it only
// stands in for a missing poster.
func libraryPoster(item *models.MediaItem) bool {
	return artworkkey.IsLocal(item.PosterPath) && !strings.HasPrefix(item.PosterSourcePath, StillSourceFramePrefix)
}

// applySeasonLocalization merges a localization onto a clone of season; see
// applyItemLocalization for the empty-field semantics.
func applySeasonLocalization(season *models.Season, loc *models.SeasonLocalization, imagesLocked bool) *models.Season {
	localized := cloneSeason(season)
	if localized == nil || loc == nil {
		return localized
	}
	// The markers describe this localization only, never a previous one.
	localized.MachineTranslatedFields = nil
	inRowLanguage := sameMetadataLanguage(season.DefaultMetadataLanguage, loc.Language)
	if !inRowLanguage && loc.Title != "" && !slices.Contains(season.LockedFields, fieldNameLocked) {
		localized.Title = loc.Title
	}
	if loc.Overview != "" && overviewApplies(season.LockedFields, loc.OverviewSource) &&
		localizedTextApplies(season.OverviewTextLanguage(), season.DefaultMetadataLanguage, loc.Language, loc.OverviewSource) {
		localized.Overview = loc.Overview
		if loc.OverviewSource == models.LocalizationSourceAI {
			localized.MachineTranslatedFields = append(localized.MachineTranslatedFields, MachineTranslatedOverview)
		}
	}
	posterLocked := imagesLocked || slices.Contains(season.LockedFields, fieldPosterLocked)
	if !inRowLanguage && !posterLocked && loc.PosterPath != "" && !artworkkey.IsLocal(season.PosterPath) {
		localized.PosterPath = loc.PosterPath
		localized.PosterSourcePath = loc.PosterSourcePath
		localized.PosterThumbhash = loc.PosterThumbhash
	}
	return localized
}

// applyEpisodeLocalization merges a localization onto a clone of episode; see
// applyItemLocalization for the empty-field semantics.
func applyEpisodeLocalization(episode *models.Episode, loc *models.EpisodeLocalization) *models.Episode {
	localized := cloneEpisode(episode)
	if localized == nil || loc == nil {
		return localized
	}
	// The markers describe this localization only, never a previous one.
	localized.MachineTranslatedFields = nil
	if loc.Title != "" && !sameMetadataLanguage(episode.DefaultMetadataLanguage, loc.Language) && !slices.Contains(episode.LockedFields, fieldNameLocked) {
		localized.Title = loc.Title
	}
	if loc.Overview != "" && overviewApplies(episode.LockedFields, loc.OverviewSource) &&
		localizedTextApplies(episode.OverviewTextLanguage(), episode.DefaultMetadataLanguage, loc.Language, loc.OverviewSource) {
		localized.Overview = loc.Overview
		if loc.OverviewSource == models.LocalizationSourceAI {
			localized.MachineTranslatedFields = append(localized.MachineTranslatedFields, MachineTranslatedOverview)
		}
	}
	return localized
}

// baseItemReads reports whether the item's base row serves a reader of
// language with no localization: its title and artwork, and its overview and
// tagline, are all in it. baseSeasonReads and baseEpisodeReads do the same.
func baseItemReads(item *models.MediaItem, language string) bool {
	return sameMetadataLanguage(item.DefaultMetadataLanguage, language) &&
		sameMetadataLanguage(item.OverviewTextLanguage(), language) &&
		sameMetadataLanguage(item.TaglineTextLanguage(), language)
}

func baseSeasonReads(season *models.Season, language string) bool {
	return sameMetadataLanguage(season.DefaultMetadataLanguage, language) &&
		sameMetadataLanguage(season.OverviewTextLanguage(), language)
}

func baseEpisodeReads(episode *models.Episode, language string) bool {
	return sameMetadataLanguage(episode.DefaultMetadataLanguage, language) &&
		sameMetadataLanguage(episode.OverviewTextLanguage(), language)
}

// localizedTextApplies reports whether a localized overview or tagline shows
// over the base one, written in textLanguage. Over text already in the
// localization's language only another language's row takes it, and never a
// machine translation, which was made while the text was in another language.
func localizedTextApplies(textLanguage, rowLanguage, language, source string) bool {
	return !sameMetadataLanguage(textLanguage, language) ||
		(!sameMetadataLanguage(rowLanguage, language) && source != models.LocalizationSourceAI)
}
