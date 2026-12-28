package catalog

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/titleutil"
)

// columnTaglineLanguage is the item tagline's childColumnOverviewLanguage.
const columnTaglineLanguage = "tagline_language"

// The nullable columns an edit can clear. Each name is also the API member.
const (
	columnRatingIMDB       = "rating_imdb"
	columnRatingTMDB       = "rating_tmdb"
	columnRatingRTCritic   = "rating_rt_critic"
	columnRatingRTAudience = "rating_rt_audience"
	columnReleaseDate      = "release_date"
	columnFirstAirDate     = "first_air_date"
	columnLastAirDate      = "last_air_date"
	columnAirTime          = "air_time"
	columnAirTimezone      = "air_timezone"
	columnAirDate          = "air_date"
)

// The columns each table lets an edit clear.
var (
	itemClearableColumns = []string{
		columnRatingIMDB, columnRatingTMDB, columnRatingRTCritic, columnRatingRTAudience,
		columnReleaseDate, columnFirstAirDate, columnLastAirDate, columnAirTime, columnAirTimezone,
	}
	seasonClearableColumns  = []string{columnAirDate}
	episodeClearableColumns = []string{columnAirDate, columnRatingIMDB, columnRatingTMDB}
)

// ClearableMetadataFields names the fields an edit can clear through
// MetadataUpdate.Clear: every table's clearable columns. A table without the
// column ignores it, as it ignores a field it doesn't store.
var ClearableMetadataFields = func() []string {
	var fields []string
	for _, col := range slices.Concat(itemClearableColumns, seasonClearableColumns, episodeClearableColumns) {
		if !slices.Contains(fields, col) {
			fields = append(fields, col)
		}
	}
	return fields
}()

// ratingColumnSources pairs each rating column with the per-source row that
// reports the same rating. Clearing the column deletes that row too, since
// the title page falls back to it when the column is empty.
var ratingColumnSources = []struct{ column, source string }{
	{columnRatingIMDB, models.RatingSourceIMDB},
	{columnRatingTMDB, models.RatingSourceTMDB},
	{columnRatingRTCritic, models.RatingSourceRTCritic},
	{columnRatingRTAudience, models.RatingSourceRTAudience},
}

// MetadataUpdate contains the fields that can be updated on a media item,
// season, or episode. Nil pointer fields are skipped (not updated).
type MetadataUpdate struct {
	// Clear lists fields from ClearableMetadataFields to set to NULL. A
	// cleared field's pointer stays nil.
	Clear []string

	Title         *string
	SortTitle     *string
	OriginalTitle *string
	Overview      *string
	Tagline       *string
	ContentRating *string
	Year          *int
	Runtime       *int
	Genres        *[]string
	Studios       *[]string
	Networks      *[]string
	Countries     *[]string
	// CustomTags replaces a movie's or series' custom tags, already
	// normalized (access.NormalizeTags). No provider writes them.
	CustomTags         *[]string
	ReleaseDate        *string
	FirstAirDate       *string
	LastAirDate        *string
	AirTime            *string
	AirTimezone        *string
	AirDate            *string
	Status             *string
	ShowStatus         *string
	RatingIMDB         *float64
	RatingTMDB         *float64
	RatingRTCritic     *int
	RatingRTAudience   *int
	ImdbID             *string
	TmdbID             *string
	TvdbID             *string
	SeasonNumber       *int
	EpisodeNumber      *int
	LockedFields       *[]int
	PosterPath         *string
	PosterSourcePath   *string
	PosterThumbhash    *string
	BackdropPath       *string
	BackdropSourcePath *string
	BackdropThumbhash  *string
	LogoPath           *string
	LogoSourcePath     *string
	StillPath          *string
	StillSourcePath    *string
	StillThumbhash     *string

	// LockFields and UnlockFields add and remove single locks and leave the
	// others as stored, so two editors can't undo each other's locks.
	// LockedFields replaces the whole list; an update sets one form or the other.
	LockFields   []int
	UnlockFields []int
}

// touchesSearchDocument reports whether the update changes anything but the
// artwork fields and the locked fields, which the search document never reads.
// It zeroes those fields on a copy and asks reflect whether any field is left,
// so a field added to MetadataUpdate later counts as touching the document until
// it is listed here. An empty Clear counts as no Clear; a Clear that names a
// rating column also deletes a rating source, which feeds popularity, so any
// entry in it counts.
func (u *MetadataUpdate) touchesSearchDocument() bool {
	rest := *u
	if len(rest.Clear) == 0 {
		rest.Clear = nil
	}
	rest.LockedFields, rest.LockFields, rest.UnlockFields = nil, nil, nil
	rest.PosterPath, rest.PosterSourcePath, rest.PosterThumbhash = nil, nil, nil
	rest.BackdropPath, rest.BackdropSourcePath, rest.BackdropThumbhash = nil, nil, nil
	rest.LogoPath, rest.LogoSourcePath = nil, nil
	rest.StillPath, rest.StillSourcePath, rest.StillThumbhash = nil, nil, nil
	return !reflect.ValueOf(rest).IsZero()
}

// changesLocks reports whether the update writes the lock list.
func (u *MetadataUpdate) changesLocks() bool {
	return u.LockedFields != nil || len(u.LockFields) > 0 || len(u.UnlockFields) > 0
}

// lockedFieldsClause returns the locked_fields assignment for the update and
// args with its parameters appended. keep drops the locks the row can't honor.
// Adding and removing locks reads the stored list in the UPDATE itself, so a
// write that waited for another editor's sees the locks that one set.
func (u *MetadataUpdate) lockedFieldsClause(args []any, keep func([]int) []int) (string, []any) {
	if u.LockedFields != nil {
		args = append(args, keep(*u.LockedFields))
		return fmt.Sprintf("locked_fields = $%d", len(args)), args
	}
	args = append(args, keep(u.LockFields), append([]int{}, u.UnlockFields...))
	return fmt.Sprintf(`locked_fields = ARRAY(
		SELECT DISTINCT f FROM unnest(COALESCE(locked_fields, '{}'::integer[]) || $%d::integer[]) AS f
		WHERE f <> ALL($%d::integer[]) ORDER BY f)`, len(args)-1, len(args)), args
}

// clears reports whether the update sets field to NULL.
func (u *MetadataUpdate) clears(field string) bool {
	return slices.Contains(u.Clear, field)
}

// nullClauses returns a "column = NULL" assignment for each of columns the
// update clears. Callers pass their own table's clearable columns, so only
// those names reach the SQL.
func (u *MetadataUpdate) nullClauses(columns ...string) []string {
	var clauses []string
	for _, col := range columns {
		if u.clears(col) {
			clauses = append(clauses, col+" = NULL")
		}
	}
	return clauses
}

// clearedRatingSources returns the per-source rows to delete for the rating
// columns the update clears.
func (u *MetadataUpdate) clearedRatingSources() []string {
	var sources []string
	for _, rating := range ratingColumnSources {
		if u.clears(rating.column) {
			sources = append(sources, rating.source)
		}
	}
	return sources
}

// UpdateMediaItemMetadata updates specific metadata fields on a media_items row.
func (s *DetailService) UpdateMediaItemMetadata(ctx context.Context, contentID string, upd *MetadataUpdate) error {
	relinkWork := false
	if s.workLinker != nil || upd.CustomTags != nil {
		item, err := s.itemRepo.GetByID(ctx, contentID)
		if errors.Is(err, ErrItemNotFound) && upd.CustomTags != nil {
			return s.customTagsTargetMissing(ctx, contentID)
		}
		if err != nil {
			return err
		}
		relinkWork = s.workLinker != nil && (item.Type == searchTypeEbook || item.Type == detailTypeAudiobook)
		if upd.CustomTags != nil && item.Type != AdminCatalogTypeMovie && item.Type != AdminCatalogTypeSeries {
			return ErrCustomTagsUnsupported
		}
	}
	if err := applyDefaultSortTitleOnAdminUpdate(ctx, s.itemRepo, contentID, upd); err != nil {
		return err
	}
	var expectLink func(pgx.Tx) error
	if relinkWork {
		expectLink = func(tx pgx.Tx) error { return ExpectBookLinkTx(ctx, tx, contentID) }
	}
	if err := s.itemRepo.updateMetadata(ctx, contentID, upd, expectLink); err != nil {
		return err
	}
	// Every save of an edition reaches its book: a new title can move it to
	// another one, and the book may show the edition's text.
	if relinkWork {
		if _, err := s.workLinker.EnsureWork(ctx, contentID); err != nil {
			slog.WarnContext(ctx, "catalog: linking the edition to its book after a metadata update failed", "content_id", contentID, "error", err)
		}
	}
	return nil
}

// UpdateSeasonMetadata updates specific metadata fields on a seasons row.
func (s *DetailService) UpdateSeasonMetadata(ctx context.Context, contentID string, upd *MetadataUpdate) error {
	return s.seasonRepo.UpdateMetadata(ctx, contentID, upd)
}

// UpdateEpisodeMetadata updates specific metadata fields on an episodes row.
func (s *DetailService) UpdateEpisodeMetadata(ctx context.Context, contentID string, upd *MetadataUpdate) error {
	return s.episodeRepo.UpdateMetadata(ctx, contentID, upd)
}

func applyDefaultSortTitleOnAdminUpdate(
	ctx context.Context,
	itemRepo *ItemRepository,
	contentID string,
	upd *MetadataUpdate,
) error {
	if upd.Title == nil || upd.SortTitle != nil {
		return nil
	}

	item, err := itemRepo.GetByID(ctx, contentID)
	if err != nil {
		return err
	}
	if item == nil {
		return nil
	}
	if titleLockedForAdminUpdate(item, upd) {
		return nil
	}
	if strings.TrimSpace(item.SortTitle) != "" {
		return nil
	}

	derived := titleutil.DeriveDefaultSortTitle(*upd.Title)
	if derived == "" {
		return nil
	}
	upd.SortTitle = &derived
	return nil
}

// fieldNameLocked matches metadata.FieldName and EditMetadataDialog FIELD_NAME.
const fieldNameLocked = 0

func titleLockedForAdminUpdate(item *models.MediaItem, upd *MetadataUpdate) bool {
	if upd.LockedFields != nil {
		return slices.Contains(*upd.LockedFields, fieldNameLocked)
	}
	if slices.Contains(upd.LockFields, fieldNameLocked) {
		return true
	}
	if slices.Contains(upd.UnlockFields, fieldNameLocked) {
		return false
	}
	return slices.Contains(item.LockedFields, fieldNameLocked)
}

// customTagsTargetMissing is the error for custom tags sent to an ID with no
// media_items row: ErrCustomTagsUnsupported for a season or episode, whose
// series' tags apply, and ErrItemNotFound for an ID that names nothing.
func (s *DetailService) customTagsTargetMissing(ctx context.Context, contentID string) error {
	_, err := s.seasonRepo.GetByID(ctx, contentID)
	if errors.Is(err, ErrSeasonNotFound) {
		_, err = s.episodeRepo.GetByID(ctx, contentID)
		if errors.Is(err, ErrEpisodeNotFound) {
			return ErrItemNotFound
		}
	}
	if err != nil {
		return err
	}
	return ErrCustomTagsUnsupported
}

// ErrCustomTagsUnsupported refuses custom tags on an item other than a movie
// or series: no access check or listing reads them there.
var ErrCustomTagsUnsupported = errors.New("custom tags belong to movies and series")
