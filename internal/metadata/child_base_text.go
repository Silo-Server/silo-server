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
// provider left empty is emptied too, and the other language's localization row
// keeps that text. A stand-in no canonical pass will fill any more, since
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

// inOtherLanguage reports whether a stored row's text is in another language
// than language.
func inOtherLanguage(storedLanguage, language string) bool {
	return storedLanguage != "" && !strings.EqualFold(storedLanguage, language)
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
	// originalLanguage is SeasonResult.originalLanguage.
	originalLanguage string
	// overviewLanguage is SeasonResult.OverviewLanguage.
	overviewLanguage string
}

func seasonBaseText(season *SeasonResult) childBaseText {
	return childBaseText{&season.Title, &season.Overview, func(title string) bool {
		return titleutil.IsNumberedSeasonTitle(title, season.SeasonNumber)
	}, season.originalLanguage, season.OverviewLanguage}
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
	}, episode.originalLanguage, episode.OverviewLanguage}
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
// too. It returns the language the merged text is in. keep saves stored text the
// provider has no answer for to the stored language's localization row, and
// reports whether that worked. Until it does, the row stays as it is. Fallback
// text that stays keeps its own overviewLanguage. A field in locks isn't written,
// so text for it is no answer and it keeps its value.
func yieldBaseText(stored, provider childBaseText, storedLanguage, language string, locks []int, keep func(title, overview string) bool) string {
	if !inOtherLanguage(storedLanguage, language) {
		if provider.hasTitle() && !stored.hasTitle() {
			*stored.title = ""
		}
		return language
	}
	titleLocked, overviewLocked := slices.Contains(locks, int(FieldName)), slices.Contains(locks, int(FieldOverview))
	if titleLocked {
		*provider.title = ""
	}
	if overviewLocked {
		*provider.overview = ""
	}
	if original := baseMetadataLanguage(provider.originalLanguage); original != "" && original == baseMetadataLanguage(storedLanguage) {
		// The row's own language has news while language has nothing yet.
		if stored.hasTitle() && !provider.hasTitle() {
			*provider.title = ""
		}
		return storedLanguage
	}
	// Fallback text is not the stored language's to save.
	ownOverview := !isForeignText(*stored.overview, stored.overviewLanguage, storedLanguage)
	if stored.hasText() {
		// The provider may have nothing in language yet, or only a part. A
		// locked value stays on the row, so it needs no saving.
		var title, overview string
		if stored.hasTitle() && !titleLocked {
			// Saved, a stand-in would hide the new title from the old
			// language's viewers and block that language's own.
			title = *stored.title
		}
		if !overviewLocked && ownOverview {
			overview = strings.TrimSpace(*stored.overview)
		}
		unanswered := (title != "" && !provider.hasTitle()) || (overview != "" && strings.TrimSpace(*provider.overview) == "")
		if !provider.hasText() || provider.originalLanguage != "" || (unanswered && !keep(title, overview)) {
			*provider.title, *provider.overview = "", ""
			return storedLanguage
		}
	}
	// The stored language's own text gives way. Fallback text stays until the
	// provider has a description.
	if !titleLocked {
		*stored.title = ""
	}
	if !overviewLocked && (ownOverview || strings.TrimSpace(*provider.overview) != "") {
		*stored.overview = ""
	}
	return language
}

// markOriginalText sets originalLanguage on the seasons and episodes that have
// no text in requested or in the fallback language, only in the show's original
// one. With the fallback off the original language is wanted, so none is set.
func (s *MetadataService) markOriginalText(seasons []SeasonResult, episodes []EpisodeResult, requested string) {
	fallback := s.FallbackLanguage()
	if fallback == "" {
		return
	}
	for i := range seasons {
		if season := &seasons[i]; !seasonAnswered(*season, requested) && !seasonAnswered(*season, fallback) {
			season.originalLanguage = originalTextLanguage(season.Title, season.TitleLanguage, season.OverviewLanguage, requested)
		}
	}
	for i := range episodes {
		if episode := &episodes[i]; !episodeAnswered(*episode, requested) && !episodeAnswered(*episode, fallback) {
			episode.originalLanguage = originalTextLanguage(episode.Title, episode.TitleLanguage, episode.OverviewLanguage, requested)
		}
	}
}

// originalTextLanguage is the title's language, or the overview's when the
// title is empty or only a stand-in, which providers don't mark.
func originalTextLanguage(title, titleLanguage, overviewLanguage, requested string) string {
	if isForeignText(title, titleLanguage, requested) {
		return titleLanguage
	}
	return overviewLanguage
}

// keepSeasonText stores a season's text in language in its localization row,
// for a base row that is changing language. It reports whether that worked.
func (s *MetadataService) keepSeasonText(ctx context.Context, contentID, language, title, overview string) bool {
	if s.seasonLocalizationRepo == nil {
		return true
	}
	loc, err := s.seasonLocalizationRepo.Get(ctx, contentID, language)
	if err == nil {
		loc = buildSeasonLocalizationRecord(loc, contentID, language, SeasonResult{Title: title, Overview: overview}, MergeReplaceUnlocked, true)
		err = s.seasonLocalizationRepo.Upsert(ctx, loc)
	}
	if err != nil {
		slog.WarnContext(ctx, "metadata: failed to keep the season's text in its former language", "component", "metadata",
			"season_id", contentID, "language", language, "error", err)
	}
	return err == nil
}

// keepEpisodeText is keepSeasonText for an episode.
func (s *MetadataService) keepEpisodeText(ctx context.Context, contentID, language, title, overview string) bool {
	if s.episodeLocalizationRepo == nil {
		return true
	}
	loc, err := s.episodeLocalizationRepo.Get(ctx, contentID, language)
	if err == nil {
		loc = buildEpisodeLocalizationRecord(loc, contentID, language, EpisodeResult{Title: title, Overview: overview}, MergeReplaceUnlocked)
		err = s.episodeLocalizationRepo.Upsert(ctx, loc)
	}
	if err != nil {
		slog.WarnContext(ctx, "metadata: failed to keep the episode's text in its former language", "component", "metadata",
			"episode_id", contentID, "language", language, "error", err)
	}
	return err == nil
}

// clearSeasonBase leaves a new season's text and poster to the canonical pass.
func clearSeasonBase(season *models.Season) {
	season.Title, season.Overview, season.OverviewLanguage = "", "", ""
	season.PosterPath, season.PosterSourcePath, season.PosterThumbhash = "", "", ""
}

// clearEpisodeBase leaves a new episode's text and still to the canonical pass.
func clearEpisodeBase(episode *models.Episode) {
	episode.Title, episode.Overview, episode.OverviewLanguage = "", "", ""
	episode.StillPath, episode.StillSourcePath, episode.StillThumbhash = "", "", ""
}
