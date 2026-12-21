package metadata

import (
	"context"
	"log/slog"
	"slices"
	"strings"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/titleutil"
)

// A season's or episode's base row holds text in the series' canonical
// language, and default_metadata_language names the language the text is in. A
// provider can list a season or episode in another language first, or only
// there. The pass that finds it then creates the row, and either
//
//   - leaves a numbered stand-in title for the canonical pass to fill, when a
//     library holding the series fetches the canonical language, or
//   - lends the row its own text, stamped with its own language, when none
//     does or when it is the fallback language.
//
// Canonical text replaces both when a refresh brings it, whatever the
// refresh's merge mode. The whole row is canonical from then on: a field the
// provider left empty is emptied too, once the other language's localization row
// has that text. A stand-in no canonical pass will fill any more, since
// the last library in that language is gone, is lent text by the next pass that
// has some.

// lendsBaseText reports whether a pass in language, which is not the series'
// canonical one, gives the seasons and episodes it creates, and those that only
// have a stand-in, its own text and artwork.
func (s *MetadataService) lendsBaseText(ctx context.Context, seriesID, canonicalLanguage, language string) bool {
	if fallback := s.FallbackLanguage(); fallback != "" && baseMetadataLanguage(language) == fallback {
		return true
	}
	if s.libraryRepo == nil {
		return true
	}
	languages, err := s.libraryRepo.GetDistinctMetadataLanguagesForItem(ctx, seriesID)
	if err != nil {
		slog.WarnContext(ctx, "metadata: failed to look up library languages; leaving new seasons and episodes to the canonical language", "component", "metadata",
			"series_id", seriesID, "error", err)
		return false
	}
	return !slices.ContainsFunc(languages, func(l string) bool { return strings.EqualFold(strings.TrimSpace(l), canonicalLanguage) })
}

// ownsBaseText reports whether a stored row's text is in language. Readers of
// that language are served the base row rather than its localization, so a
// pass in it has to keep the base row current.
func ownsBaseText(storedLanguage, language string) bool {
	return storedLanguage != "" && strings.EqualFold(storedLanguage, language)
}

// replaceableArtworkSource reports whether a pass that owns the row's text, but
// is not the canonical one, may replace the image stored from sourcePath: only a
// provider's, or none. The canonical pass decides about local and uploaded art.
func replaceableArtworkSource(sourcePath string) bool {
	return sourcePath == "" || isRemoteImageSourcePath(sourcePath)
}

// childBaseText is the text of a season or episode, as stored or as a provider
// sent it. standIn tells a title that says no more than the row's number.
type childBaseText struct {
	title, overview *string
	standIn         func(title string) bool
}

func seasonBaseText(season *SeasonResult) childBaseText {
	return childBaseText{&season.Title, &season.Overview, func(title string) bool {
		return titleutil.IsNumberedSeasonTitle(title, season.SeasonNumber)
	}}
}

// storedSeasonBaseText is seasonBaseText for a stored season, whose "Specials"
// may be Silo's own. A provider's is the name of that season.
func storedSeasonBaseText(season *SeasonResult) childBaseText {
	text := seasonBaseText(season)
	numbered := text.standIn
	text.standIn = func(title string) bool {
		return title == fallbackSeasonTitle(season.SeasonNumber) || numbered(title)
	}
	return text
}

func episodeBaseText(episode *EpisodeResult) childBaseText {
	return childBaseText{&episode.Title, &episode.Overview, func(title string) bool {
		return realStoredText(title, episode.EpisodeNumber) == ""
	}}
}

func (t childBaseText) hasTitle() bool {
	title := strings.TrimSpace(*t.title)
	return title != "" && !t.standIn(title)
}

// hasText reports whether t says more than the row's number.
func (t childBaseText) hasText() bool {
	return t.hasTitle() || strings.TrimSpace(*t.overview) != ""
}

// fillsStandIn reports whether a pass brings text to a stored row that has
// none in any language, and that no edit is holding.
func fillsStandIn(stored, provider childBaseText, locks []int) bool {
	return !stored.hasText() && provider.hasText() &&
		!slices.Contains(locks, int(FieldName)) && !slices.Contains(locks, int(FieldOverview))
}

// writesBaseText reports whether a pass in language, which is not the series'
// canonical one, writes the base text of a stored row.
func writesBaseText(stored, provider childBaseText, storedLanguage, language string, locks []int, lendsBase func() bool) bool {
	return ownsBaseText(storedLanguage, language) || (fillsStandIn(stored, provider, locks) && lendsBase())
}

// keepsLentArtwork reports whether a canonical pass that left a row its lent
// text, now in baseLanguage, leaves the provider image lent with it too.
// Otherwise the two languages' passes would swap the image on every refresh.
func keepsLentArtwork(canonicalLanguage, baseLanguage, storedPath, storedSource, incomingSource string) bool {
	return !strings.EqualFold(canonicalLanguage, baseLanguage) && storedPath != "" &&
		replaceableArtworkSource(storedSource) && replaceableArtworkSource(incomingSource)
}

// yieldBaseText readies stored text for the merge with a provider's text in
// language, so text that is only standing in gives way under a fill-empty merge
// too. It returns the language the merged text is in. localized reads the title
// and overview of the stored language's localization row.
func yieldBaseText(stored, provider childBaseText, storedLanguage, language string, localized func() (title, overview string)) string {
	if storedLanguage == "" || strings.EqualFold(storedLanguage, language) {
		if provider.hasTitle() && !stored.hasTitle() {
			*stored.title = ""
		}
		return language
	}
	if stored.hasText() && !provider.hasText() {
		// The provider has nothing in language yet: the lent text stays.
		*provider.title = ""
		return storedLanguage
	}
	// The row holds one language, so later text finds nothing foreign to keep.
	// Text of a language that was the series' own until now has no other copy,
	// and stays until the provider replaces it.
	keepTitle := stored.hasTitle() && !provider.hasTitle()
	keepOverview := strings.TrimSpace(*stored.overview) != "" && strings.TrimSpace(*provider.overview) == ""
	if keepTitle || keepOverview {
		title, overview := localized()
		keepTitle = keepTitle && title == ""
		keepOverview = keepOverview && overview == ""
	}
	if keepTitle {
		*provider.title = ""
	} else {
		*stored.title = ""
	}
	if !keepOverview {
		*stored.overview = ""
	}
	return language
}

// localizedSeasonText reads a season's title and overview in language, empty
// when it has none or they can't be read.
func (s *MetadataService) localizedSeasonText(ctx context.Context, contentID, language string) (title, overview string) {
	if s.seasonLocalizationRepo == nil {
		return "", ""
	}
	loc, err := s.seasonLocalizationRepo.Get(ctx, contentID, language)
	if err != nil || loc == nil {
		return "", ""
	}
	return loc.Title, loc.Overview
}

// localizedEpisodeText is localizedSeasonText for an episode.
func (s *MetadataService) localizedEpisodeText(ctx context.Context, contentID, language string) (title, overview string) {
	if s.episodeLocalizationRepo == nil {
		return "", ""
	}
	loc, err := s.episodeLocalizationRepo.Get(ctx, contentID, language)
	if err != nil || loc == nil {
		return "", ""
	}
	return loc.Title, loc.Overview
}

// clearSeasonBase leaves a new season's text and poster to the canonical pass.
func clearSeasonBase(season *models.Season) {
	season.Title, season.Overview = "", ""
	season.PosterPath, season.PosterSourcePath, season.PosterThumbhash = "", "", ""
}

// clearEpisodeBase leaves a new episode's text and still to the canonical pass.
func clearEpisodeBase(episode *models.Episode) {
	episode.Title, episode.Overview = "", ""
	episode.StillPath, episode.StillSourcePath, episode.StillThumbhash = "", "", ""
}
