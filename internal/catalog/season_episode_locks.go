package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/models"
)

const (
	seasonsTable  = "seasons"
	episodesTable = "episodes"

	childColumnTitle         = "title"
	childColumnOverview      = "overview"
	childColumnRuntime       = "runtime"
	childColumnSortTitle     = "sort_title"
	childColumnOriginalTitle = "original_title"
	childColumnTagline       = "tagline"
	childColumnImdbID        = "imdb_id"
	childColumnTmdbID        = "tmdb_id"
	childColumnTvdbID        = "tvdb_id"
	sqlEmptyText             = "''"
	sqlNull                  = "NULL"

	// The language of the overview when it is not the row's; it locks, clears
	// and resets with the overview.
	childColumnOverviewLanguage = "overview_language"

	// The title metadata's fallbackEpisodeTitle gives a row the provider has
	// no title for. A cleared row the new show doesn't have gets no refresh
	// write, and lists show its title as stored.
	sqlDefaultEpisodeTitle = "'Episode ' || episode_number"
)

// defaultSeasonTitleSQL is the title metadata's fallbackSeasonTitle gives a
// season numbered number, a column, that the provider has no title for.
func defaultSeasonTitleSQL(number string) string {
	return "CASE WHEN " + number + " = 0 THEN 'Specials' ELSE 'Season ' || " + number + " END"
}

// childLockedColumn pairs a lockable column with its lock and the value it
// takes when the edit it held is cleared.
type childLockedColumn struct {
	column string
	field  int
	empty  string
}

// Numbers can't lock because refreshes find these rows by them. Seasons have
// no runtime. Artwork locks per slot (seasonArtworkLocks, episodeArtworkLocks);
// FieldImages locks on the parent series instead.
var (
	seasonLockedColumns = []childLockedColumn{
		{childColumnTitle, fieldNameLocked, defaultSeasonTitleSQL("season_number")},
		{childColumnOverview, fieldOverviewLocked, sqlEmptyText},
		{childColumnOverviewLanguage, fieldOverviewLocked, sqlEmptyText},
		{columnAirDate, fieldReleaseDatesLocked, sqlNull},
	}
	episodeLockedColumns = []childLockedColumn{
		{childColumnTitle, fieldNameLocked, sqlDefaultEpisodeTitle},
		{childColumnOverview, fieldOverviewLocked, sqlEmptyText},
		{childColumnOverviewLanguage, fieldOverviewLocked, sqlEmptyText},
		{columnAirDate, fieldReleaseDatesLocked, sqlNull},
		{childColumnRuntime, fieldRuntimeLocked, sqlNull},
	}
)

// Each image slot has its own lock, checked by childSlotLockedSQL.
var (
	seasonArtworkLocks  = []int{fieldPosterLocked, fieldBackdropLocked}
	episodeArtworkLocks = []int{fieldStillLocked}
)

// The title details only an admin writes on a season or episode. No refresh
// writes them, so they need no lock, but they describe one show like a locked
// field does. An episode's provider IDs are not among them: refreshes write those.
// Seasons have no sort title, since they order by number.
var (
	childEditedTextColumns = []string{childColumnSortTitle, childColumnOriginalTitle, childColumnTagline}
	seasonEditedColumns    = []string{childColumnOriginalTitle, childColumnTagline, childColumnImdbID, childColumnTmdbID, childColumnTvdbID}
	episodeEditedColumns   = childEditedTextColumns
)

// A refresh reads a season or episode long before it writes. Its conflict
// update applies the row's current locks and compares those same expressions
// to the stored values, so unchanged fields never cause a timestamp-only write.
type childConflictAssignment struct{ column, expr string }

func renderChildConflictUpdate(table string, list []childConflictAssignment) string {
	sets := make([]string, len(list))
	stored := make([]string, len(list))
	written := make([]string, len(list))
	for i, a := range list {
		sets[i] = a.column + " = " + a.expr
		stored[i] = table + "." + a.column
		written[i] = a.expr
	}
	return "DO UPDATE SET\n\t\t\t" + strings.Join(sets, ",\n\t\t\t") + ",\n\t\t\tupdated_at = NOW()" +
		"\n\t\tWHERE (" + strings.Join(stored, ", ") + ")\n\t\t\tIS DISTINCT FROM (" + strings.Join(written, ", ") + ")"
}

// keepTextLanguageSQL is the assignment an edit setting text to argument arg
// gives its language column: a changed text is in the row's language.
func keepTextLanguageSQL(language, text string, arg int) string {
	return fmt.Sprintf("%[1]s = CASE WHEN %[2]s = $%[3]d THEN %[1]s ELSE '' END", language, text, arg)
}

// lockedExpression is the value a refresh's conflict update gives c: the stored
// value while the row locks the field, the incoming one otherwise.
func lockedExpression(table string, c childLockedColumn) string {
	if c.column == childColumnOverviewLanguage || c.column == columnTaglineLanguage {
		// A locked text outlives a change of the row's language, so text that
		// had no language of its own takes the row's old one.
		return fmt.Sprintf(`CASE WHEN %[2]d <> ALL(%[3]s.locked_fields) THEN EXCLUDED.%[1]s
				WHEN %[3]s.%[1]s = '' AND EXCLUDED.default_metadata_language <> ''
					AND EXCLUDED.default_metadata_language <> %[3]s.default_metadata_language
				THEN %[3]s.default_metadata_language
				ELSE %[3]s.%[1]s END`, c.column, c.field, table)
	}
	return fmt.Sprintf("CASE WHEN %[2]d = ANY(%[3]s.locked_fields) THEN %[3]s.%[1]s ELSE EXCLUDED.%[1]s END",
		c.column, c.field, table)
}

func joinColumns(columns []childLockedColumn, sep string, render func(childLockedColumn) string) string {
	rendered := make([]string, 0, len(columns))
	for _, c := range columns {
		rendered = append(rendered, render(c))
	}
	return strings.Join(rendered, sep)
}

// lockableFields keeps the requested locks that columns or the row's image
// slots (artwork) can honor.
func lockableFields(fields []int, columns []childLockedColumn, artwork []int) []int {
	kept := []int{}
	for _, c := range columns {
		if slices.Contains(fields, c.field) && !slices.Contains(kept, c.field) {
			kept = append(kept, c.field)
		}
	}
	for _, field := range artwork {
		if slices.Contains(fields, field) {
			kept = append(kept, field)
		}
	}
	return kept
}

// overviewApplies reports whether a localized overview shows over an item's,
// season's or episode's own. Provider text doesn't cover a locked overview. A manual or
// AI translation does: it is a translation for that language, not a provider's
// competing text.
func overviewApplies(locks []int, source string) bool {
	return !slices.Contains(locks, fieldOverviewLocked) || source != models.LocalizationSourceProvider
}

// ClearSeriesChildEditsTx empties what the seasons and episodes of seriesID
// hold from the show the series named before, for a series that now names a
// different show: every lock, lockable value and title detail, an episode's
// provider IDs, ratings and place in the provider's order, provider artwork,
// and every localization, an admin's translations included. It all describes
// the old show, so it must not stay even when the new show's provider has
// nothing to replace it with. The refresh that follows writes the new show's
// values on the rows it lists; a row it doesn't list keeps its numbers and
// files and reads as a plain numbered season or episode. Artwork that comes
// from the files themselves (sidecars, NFO links, uploads, frame grabs) stays.
func ClearSeriesChildEditsTx(ctx context.Context, tx pgx.Tx, seriesID string) error {
	for _, target := range []struct {
		table   string
		columns []childLockedColumn
		edited  []string
		extra   []string
	}{
		{seasonsTable, seasonLockedColumns, seasonEditedColumns, []string{
			clearProviderArt(seasonsTable, "poster_path", "poster_source_path", "poster_thumbhash"),
			clearProviderArt(seasonsTable, "backdrop_path", "backdrop_source_path", "backdrop_thumbhash"),
		}},
		{episodesTable, episodeLockedColumns, episodeEditedColumns, []string{
			clearProviderArt(episodesTable, "still_path", "still_source_path", "still_thumbhash"),
			"tvdb_id = ''", "tmdb_id = ''", "imdb_id = ''", "rating_imdb = NULL", "rating_tmdb = NULL",
			"provider_numbering = NULL", "provider_season_number = NULL", "provider_episode_number = NULL",
		}},
	} {
		query := clearChildEditsSQL(target.table, target.columns, target.edited) +
			", " + strings.Join(target.extra, ", ") + ` WHERE series_id = $1`
		if _, err := tx.Exec(ctx, query, seriesID); err != nil {
			return fmt.Errorf("clearing %s of series %s: %w", target.table, seriesID, err)
		}
	}
	for _, target := range []struct{ table, column, parent string }{
		{"season_localizations", "season_content_id", seasonsTable},
		{"episode_localizations", "episode_content_id", episodesTable},
	} {
		if _, err := tx.Exec(ctx, fmt.Sprintf(`
			DELETE FROM %[1]s l USING %[3]s c
			WHERE l.%[2]s = c.content_id AND c.series_id = $1`,
			target.table, target.column, target.parent), seriesID); err != nil {
			return fmt.Errorf("clearing %s of series %s: %w", target.table, seriesID, err)
		}
	}
	// The cleared air dates may be what the series' own dates came from, and the
	// new show's provider may return no episode to recompute them.
	if err := refreshSeriesAirDates(ctx, tx, []string{seriesID}); err != nil {
		return fmt.Errorf("clearing edits of series %s: %w", seriesID, err)
	}
	return nil
}

// clearProviderArt is the assignments that empty a provider's image from a
// slot of table's rows: a URL whose scheme is none of the ones local artwork
// uses (see metadata's isNonProviderImageScheme). The source and the served
// path are judged apart: a local sidecar not yet cached serves a provider's
// image in its place (localArtworkFallbackPath), which goes while the sidecar
// stays. A series with FieldImages locked keeps every image, as the item's own
// locked slots do through a correction.
func clearProviderArt(table, path, source, thumbhash string) string {
	isProvider := func(column string) string {
		return fmt.Sprintf(`(NOT %[2]s AND lower(COALESCE(%[1]s, '')) LIKE '%%://%%' AND lower(COALESCE(%[1]s, '')) !~ '^((s3|file|local|upload|generated)://|nfo\+)')`, column, seriesImagesLockedSQL(table))
	}
	served := isProvider(source) + " OR " + isProvider(path)
	return fmt.Sprintf("%[1]s = CASE WHEN %[4]s THEN '' ELSE %[1]s END, %[3]s = CASE WHEN %[4]s THEN '' ELSE %[3]s END, %[2]s = CASE WHEN %[5]s THEN '' ELSE %[2]s END",
		path, source, thumbhash, served, isProvider(source))
}

// clearChildEditsSQL is the UPDATE, without its WHERE clause, that removes a
// season's or episode's locks and empties its lockable and edited columns.
func clearChildEditsSQL(table string, columns []childLockedColumn, edited []string) string {
	assignments := joinColumns(columns, ", ", func(c childLockedColumn) string {
		return fmt.Sprintf("%s = %s", c.column, c.empty)
	})
	parts := []string{assignments}
	for _, column := range edited {
		parts = append(parts, column+" = "+sqlEmptyText)
	}
	return fmt.Sprintf(`UPDATE %s SET %s, locked_fields = '{}', updated_at = NOW()`, table, strings.Join(parts, ", "))
}

// ResetEdits empties a season's lockable fields and title details and removes
// its locks, for Reset to Provider. The refresh that follows writes the
// provider's values over the empty ones, so a field the provider has no value
// for stays empty. With keepText the title, overview and text title details
// stay: a reset in a language that is neither the series' own nor the one the
// row's text is in keeps that text, as an item's reset does.
func (r *SeasonRepository) ResetEdits(ctx context.Context, contentID string, keepText bool) error {
	if _, err := r.pool.Exec(ctx, clearChildEditsSQL(seasonsTable, resetColumns(seasonLockedColumns, keepText), resetEditedColumns(seasonEditedColumns, keepText))+` WHERE content_id = $1`, contentID); err != nil {
		return fmt.Errorf("resetting season %s: %w", contentID, err)
	}
	return nil
}

// ResetEdits is SeasonRepository.ResetEdits for an episode. The series' air
// dates may come from the cleared date, so they are recomputed with it.
func (r *EpisodeRepository) ResetEdits(ctx context.Context, contentID string, keepText bool) error {
	err := pgx.BeginTxFunc(ctx, r.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		var seriesID string
		query := clearChildEditsSQL(episodesTable, resetColumns(episodeLockedColumns, keepText), resetEditedColumns(episodeEditedColumns, keepText)) + ` WHERE content_id = $1 RETURNING series_id`
		if err := tx.QueryRow(ctx, query, contentID).Scan(&seriesID); err != nil {
			return err
		}
		return refreshSeriesAirDates(ctx, tx, []string{seriesID})
	})
	if err != nil {
		return fmt.Errorf("resetting episode %s: %w", contentID, err)
	}
	return nil
}

// resetColumns is the lockable columns a reset empties: all of them, or all
// but the title and overview.
func resetColumns(columns []childLockedColumn, keepText bool) []childLockedColumn {
	if !keepText {
		return columns
	}
	return slices.DeleteFunc(slices.Clone(columns), func(c childLockedColumn) bool {
		return c.field == fieldNameLocked || c.field == fieldOverviewLocked
	})
}

// resetEditedColumns is the edited columns a reset empties: all of them, or
// all but the text ones.
func resetEditedColumns(columns []string, keepText bool) []string {
	if !keepText {
		return columns
	}
	return slices.DeleteFunc(slices.Clone(columns), func(c string) bool {
		return slices.Contains(childEditedTextColumns, c)
	})
}
