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
// refresh's merge mode. The row is canonical from then on; a field the provider
// left empty keeps its lent text until a refresh brings that too.

// lendsBaseText reports whether a pass in language, which is not the series'
// canonical one, gives the seasons and episodes it creates its own text and
// artwork.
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
// sent it.
type childBaseText struct{ title, overview *string }

// yieldBaseText readies stored text for the merge with a provider's text in
// language, so text that is only standing in gives way under a fill-empty merge
// too. It returns the language the merged text is in.
func yieldBaseText(stored, provider childBaseText, storedLanguage, language string, standIn func(title string) bool) string {
	realTitle := strings.TrimSpace(*provider.title) != "" && !standIn(*provider.title)
	if storedLanguage == "" || strings.EqualFold(storedLanguage, language) {
		if realTitle && standIn(*stored.title) {
			*stored.title = ""
		}
		return language
	}
	if !realTitle && strings.TrimSpace(*provider.overview) == "" {
		// The provider has nothing in language yet: the lent text stays.
		*provider.title = ""
		return storedLanguage
	}
	if strings.TrimSpace(*provider.title) != "" {
		*stored.title = ""
	}
	if strings.TrimSpace(*provider.overview) != "" {
		*stored.overview = ""
	}
	return language
}

func yieldSeasonText(stored, provider *SeasonResult, storedLanguage, language string) string {
	return yieldBaseText(childBaseText{&stored.Title, &stored.Overview}, childBaseText{&provider.Title, &provider.Overview},
		storedLanguage, language, func(title string) bool {
			return strings.EqualFold(strings.TrimSpace(title), fallbackSeasonTitle(provider.SeasonNumber))
		})
}

func yieldEpisodeText(stored, provider *EpisodeResult, storedLanguage, language string) string {
	return yieldBaseText(childBaseText{&stored.Title, &stored.Overview}, childBaseText{&provider.Title, &provider.Overview},
		storedLanguage, language, func(title string) bool {
			return titleutil.IsNumberedEpisodeTitle(title, provider.EpisodeNumber)
		})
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
