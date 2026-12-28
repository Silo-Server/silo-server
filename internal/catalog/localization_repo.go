package catalog

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
)

// The localization tables carry per-field provenance (provider | ai | manual)
// on their AI-writable fields (overview, tagline) so writes from different
// origins can never regress quality: manual beats provider beats ai. The
// precedence is enforced here, in single-statement upserts, so concurrent
// writers (a metadata refresh racing an AI translation job) cannot interleave
// a read-modify-write.

type MediaItemLocalizationRepository struct {
	pool *pgxpool.Pool
}

func NewMediaItemLocalizationRepository(pool *pgxpool.Pool) *MediaItemLocalizationRepository {
	return &MediaItemLocalizationRepository{pool: pool}
}

// Upsert writes a provider localization. Title/sort-title/artwork fields are
// taken wholesale (provider data is authoritative for them); overview and
// tagline respect provenance — a manual value is never overwritten, and an
// empty incoming value never blanks an existing one (so a provider with no
// translated overview does not erase an AI or manual translation). The one
// exception is a provider value identical to the base item's: that is a copy
// of the base text, not a translation, so an empty incoming value clears it
// and the field falls back to the same base text, open to AI translation.
func (r *MediaItemLocalizationRepository) Upsert(ctx context.Context, loc *models.MediaItemLocalization) error {
	if loc == nil || loc.ContentID == "" || loc.Language == "" {
		return fmt.Errorf("invalid media item localization")
	}
	const query = itemLocalizationInsert + ` VALUES (
			$1, $2, $3, $4, $5, $6,
			$7, $8, $9, $10, $11, $12, $13, $14
		)` + itemLocalizationConflict
	_, err := r.pool.Exec(ctx, query, itemLocalizationUpsertArgs(loc)...)
	if err != nil {
		return fmt.Errorf("upserting media item localization: %w", err)
	}
	return nil
}

// ItemIdentity is the TMDB, TVDB and IMDb IDs a metadata write stored on an
// item, as its columns hold them.
type ItemIdentity struct{ Tmdb, Tvdb, Imdb string }

// UpsertForIdentity is Upsert for a write that fetched the localization under
// identity. It lands only while the item still holds that identity, and
// reports whether the item did, even when the row was already up to date and
// nothing was written. A correction that committed in between replaced the
// identity and cleared the rows; the old title's text and artwork stay out.
// The item row is share-locked first, as the correction's transaction locks
// it before its localization rows, so the check and the write see one
// identity: a correction still in flight is waited for and then re-checked.
func (r *MediaItemLocalizationRepository) UpsertForIdentity(ctx context.Context, loc *models.MediaItemLocalization, identity ItemIdentity) (bool, error) {
	if loc == nil || loc.ContentID == "" || loc.Language == "" {
		return false, errors.New("invalid media item localization")
	}
	args := append(itemLocalizationUpsertArgs(loc), identity.Tmdb, identity.Tvdb, identity.Imdb)
	// The image queue still needs a matching identity when the row is
	// unchanged. Check the locked input, since a skipped update writes no row.
	const query = `WITH matched AS (
		SELECT content_id FROM media_items
		WHERE content_id = $1 AND tmdb_id = $15 AND tvdb_id = $16 AND imdb_id = $17
		FOR SHARE
	), saved AS (` + itemLocalizationInsert + ` SELECT
			content_id, $2, $3, $4, $5, $6,
			$7, $8, $9, $10, $11, $12, $13, $14
		FROM matched` + itemLocalizationConflict + `
	)
	SELECT EXISTS (SELECT FROM matched)`
	var matched bool
	if err := r.pool.QueryRow(ctx, query, args...).Scan(&matched); err != nil {
		return false, fmt.Errorf("upserting media item localization: %w", err)
	}
	return matched, nil
}

func itemLocalizationUpsertArgs(loc *models.MediaItemLocalization) []any {
	return []any{loc.ContentID, loc.Language, loc.Title, loc.SortTitle, loc.Overview, loc.Tagline,
		loc.PosterPath, loc.PosterSourcePath, loc.PosterThumbhash,
		loc.BackdropPath, loc.BackdropSourcePath, loc.BackdropThumbhash,
		loc.LogoPath, loc.LogoSourcePath}
}

// Compare and write the same values after applying manual overrides,
// base-text fallback, and provider provenance.
const itemLocalizationValues = `(
			EXCLUDED.title, EXCLUDED.sort_title,
			CASE
				WHEN loc.overview_source = 'provider' AND EXCLUDED.overview = ''
					AND loc.overview = (SELECT mi.overview FROM media_items mi WHERE mi.content_id = EXCLUDED.content_id)
					THEN ''
				WHEN loc.overview_source = 'manual' OR EXCLUDED.overview = ''
					THEN loc.overview
				ELSE EXCLUDED.overview END,
			CASE
				WHEN loc.overview_source = 'manual' OR EXCLUDED.overview = ''
					THEN loc.overview_source
				ELSE 'provider' END,
			CASE
				WHEN loc.tagline_source = 'provider' AND EXCLUDED.tagline = ''
					AND loc.tagline = (SELECT mi.tagline FROM media_items mi WHERE mi.content_id = EXCLUDED.content_id)
					THEN ''
				WHEN loc.tagline_source = 'manual' OR EXCLUDED.tagline = ''
					THEN loc.tagline
				ELSE EXCLUDED.tagline END,
			CASE
				WHEN loc.tagline_source = 'manual' OR EXCLUDED.tagline = ''
					THEN loc.tagline_source
				ELSE 'provider' END,
			EXCLUDED.poster_path, EXCLUDED.poster_source_path, EXCLUDED.poster_thumbhash,
			EXCLUDED.backdrop_path, EXCLUDED.backdrop_source_path, EXCLUDED.backdrop_thumbhash,
			EXCLUDED.logo_path, EXCLUDED.logo_source_path
		)`

const itemLocalizationInsert = `
		INSERT INTO media_item_localizations AS loc (
			content_id, language, title, sort_title, overview, tagline,
			poster_path, poster_source_path, poster_thumbhash,
			backdrop_path, backdrop_source_path, backdrop_thumbhash,
			logo_path, logo_source_path
		)`

const itemLocalizationConflict = `
		ON CONFLICT (content_id, language) DO UPDATE SET
			(title, sort_title, overview, overview_source, tagline, tagline_source,
			 poster_path, poster_source_path, poster_thumbhash,
			 backdrop_path, backdrop_source_path, backdrop_thumbhash,
			 logo_path, logo_source_path) = ` + itemLocalizationValues + `,
			updated_at = NOW()
		WHERE (loc.title, loc.sort_title, loc.overview, loc.overview_source, loc.tagline, loc.tagline_source,
			   loc.poster_path, loc.poster_source_path, loc.poster_thumbhash,
			   loc.backdrop_path, loc.backdrop_source_path, loc.backdrop_thumbhash,
			   loc.logo_path, loc.logo_source_path) IS DISTINCT FROM ` + itemLocalizationValues

// LocalizedTitle is an item's title in one language. Replace overwrites a
// stored title; without it only an empty one is filled.
type LocalizedTitle struct {
	Language, Title, SortTitle string
	Replace                    bool
}

// UpsertTitlesForIdentity stores an item's titles in several languages,
// leaving each row's other fields alone. Like UpsertForIdentity it lands only
// while the item still holds identity, and it also stays out while the item's
// title is locked.
//
// A title equal to the item's own is not stored, and empties one that was: the
// row falls back to the item's title, and most languages share it.
func (r *MediaItemLocalizationRepository) UpsertTitlesForIdentity(ctx context.Context, contentID string, titles []LocalizedTitle, identity ItemIdentity) error {
	if len(titles) == 0 {
		return nil
	}
	languages := make([]string, len(titles))
	names := make([]string, len(titles))
	sortTitles := make([]string, len(titles))
	replace := make([]bool, len(titles))
	for i, title := range titles {
		languages[i], names[i], sortTitles[i], replace[i] = title.Language, title.Title, title.SortTitle, title.Replace
	}
	_, err := r.pool.Exec(ctx, `
		WITH item AS (
			SELECT content_id, title
			FROM media_items
			WHERE content_id = $1 AND tmdb_id = $6 AND tvdb_id = $7 AND imdb_id = $8
			  AND NOT `+itemFieldLockedSQL(fieldNameLocked)+`
			FOR SHARE
		), incoming AS (
			SELECT item.content_id, n.language,
			       CASE WHEN n.title = item.title THEN '' ELSE n.title END AS title,
			       CASE WHEN n.title = item.title THEN '' ELSE n.sort_title END AS sort_title,
			       n.replace
			FROM item, unnest($2::text[], $3::text[], $4::text[], $5::bool[]) AS n(language, title, sort_title, replace)
		)
		INSERT INTO media_item_localizations AS loc (
			content_id, language, title, sort_title, overview, tagline,
			poster_path, poster_source_path, poster_thumbhash,
			backdrop_path, backdrop_source_path, backdrop_thumbhash,
			logo_path, logo_source_path
		)
		SELECT i.content_id, i.language, i.title, i.sort_title, '', '', '', '', '', '', '', '', '', ''
		FROM incoming i
		LEFT JOIN media_item_localizations stored USING (content_id, language)
		-- Only rows that change, so an unchanged refresh writes nothing.
		WHERE COALESCE(stored.title, '') <> i.title
		  AND (i.replace OR COALESCE(stored.title, '') = '')
		ORDER BY i.language
		ON CONFLICT (content_id, language) DO UPDATE SET
			title = EXCLUDED.title,
			sort_title = EXCLUDED.sort_title,
			updated_at = NOW()
		WHERE COALESCE(loc.title, '') = ''
		   OR (SELECT i.replace FROM incoming i WHERE i.language = EXCLUDED.language)
	`, contentID, languages, names, sortTitles, replace, identity.Tmdb, identity.Tvdb, identity.Imdb)
	if err != nil {
		return fmt.Errorf("upserting media item localized titles: %w", err)
	}
	return nil
}

// LocalizedField is a provider's text for one field of a localization. Sent is
// false when the providers have none, which leaves the stored text alone. An
// empty text that was sent is one the item's own text covers. Replace
// overwrites stored provider text; without it only an empty field is filled.
type LocalizedField struct {
	Text          string
	Sent, Replace bool
}

// LocalizedDescription is an item's overview and tagline in one language.
type LocalizedDescription struct {
	Language          string
	Overview, Tagline LocalizedField
}

// UpsertDescriptionsForIdentity stores the providers' descriptions of an item,
// leaving each row's other fields alone. Provider text takes the place of an AI
// translation and never of a manual one. Like UpsertTitlesForIdentity it lands
// only while the item still holds identity, stays out while the item's
// description is locked, and stores no text equal to the item's own: providers
// often list the untranslated text under another language, and AI may still
// translate that.
func (r *MediaItemLocalizationRepository) UpsertDescriptionsForIdentity(ctx context.Context, contentID string, descriptions []LocalizedDescription, identity ItemIdentity) error {
	// takes holds when the row accepts the incoming text of a field.
	takes := func(field, sent, replace string) string {
		return strings.NewReplacer("{f}", field, "{sent}", sent, "{replace}", replace).Replace(`(
			{sent} AND CASE
				WHEN loc.{f}_source = 'manual' THEN FALSE
				WHEN EXCLUDED.{f} = '' THEN {replace} AND loc.{f}_source = 'provider' AND loc.{f} <> ''
				-- Even the same text, which is the provider's from now on.
				WHEN loc.{f}_source = 'ai' THEN TRUE
				ELSE loc.{f} <> EXCLUDED.{f} AND ({replace} OR loc.{f} = '') END)`)
	}
	takesOverview, takesTagline := takes("overview", "$4::boolean", "$5::boolean"), takes("tagline", "$7::boolean", "$8::boolean")
	sql := `
		INSERT INTO media_item_localizations AS loc (
			content_id, language, title, sort_title, overview, tagline,
			poster_path, poster_source_path, poster_thumbhash,
			backdrop_path, backdrop_source_path, backdrop_thumbhash,
			logo_path, logo_source_path
		)
		SELECT own.content_id, $2, '', '', own.overview, own.tagline, '', '', '', '', '', '', '', ''
		FROM (
			SELECT content_id,
			       COALESCE(NULLIF($3::text, media_items.overview), '') AS overview,
			       COALESCE(NULLIF($6::text, media_items.tagline), '') AS tagline
			FROM media_items
			WHERE content_id = $1 AND tmdb_id = $9 AND tvdb_id = $10 AND imdb_id = $11
			  AND NOT ` + itemFieldLockedSQL(fieldOverviewLocked) + `
			FOR SHARE
		) own
		-- A row is only created to hold text.
		WHERE own.overview <> '' OR own.tagline <> ''
		   OR EXISTS (SELECT 1 FROM media_item_localizations stored WHERE stored.content_id = $1 AND stored.language = $2)
		ON CONFLICT (content_id, language) DO UPDATE SET
			overview = CASE WHEN ` + takesOverview + ` THEN EXCLUDED.overview ELSE loc.overview END,
			overview_source = CASE WHEN ` + takesOverview + ` THEN 'provider' ELSE loc.overview_source END,
			tagline = CASE WHEN ` + takesTagline + ` THEN EXCLUDED.tagline ELSE loc.tagline END,
			tagline_source = CASE WHEN ` + takesTagline + ` THEN 'provider' ELSE loc.tagline_source END,
			updated_at = NOW()
		-- Only rows that change, so an unchanged refresh writes nothing.
		WHERE ` + takesOverview + ` OR ` + takesTagline
	if len(descriptions) == 0 {
		return nil
	}
	// One round trip, as an item can have text in dozens of languages.
	batch := &pgx.Batch{}
	for _, d := range descriptions {
		batch.Queue(sql, contentID, d.Language,
			d.Overview.Text, d.Overview.Sent, d.Overview.Replace, d.Tagline.Text, d.Tagline.Sent, d.Tagline.Replace,
			identity.Tmdb, identity.Tvdb, identity.Imdb)
	}
	if err := r.pool.SendBatch(ctx, batch).Close(); err != nil {
		return fmt.Errorf("upserting media item localized descriptions: %w", err)
	}
	return nil
}

// ClearMatchText empties an item's localized text and artwork in every
// language, and drops its search aliases, after a correction of its match: both describe the previous title.
// Upsert can't, since an empty value never blanks stored text, and a write
// rebuilds only the languages it fetched. keepText holds the overview and
// tagline an admin locked, and manual translations stay, as Upsert keeps them.
// Localized titles and artwork are always the provider's, and a locked title or
// slot never serves them, so all of them go. ClearLocalizedMatchTx does the same
// inside the identity write.
func (r *MediaItemLocalizationRepository) ClearMatchText(ctx context.Context, contentID string, keepText bool) error {
	return clearLocalizedMatch(ctx, r.pool, contentID, keepText)
}

// ClearLocalizedMatchTx is ClearMatchText in tx, so the clear commits or rolls
// back with the corrected identity.
func ClearLocalizedMatchTx(ctx context.Context, tx pgx.Tx, contentID string, keepText bool) error {
	return clearLocalizedMatch(ctx, tx, contentID, keepText)
}

func clearLocalizedMatch(ctx context.Context, db itemExecer, contentID string, keepText bool) error {
	_, err := db.Exec(ctx, `
		-- The search aliases name the previous title too, in every language it
		-- was fetched with. The write that corrects the match stores the new ones.
		WITH aliases AS (DELETE FROM media_item_aliases WHERE content_id = $1)
		UPDATE media_item_localizations SET
			title = '', sort_title = '',
			overview = CASE WHEN $2 OR overview_source = 'manual' THEN overview ELSE '' END,
			overview_source = CASE WHEN $2 OR overview_source = 'manual' THEN overview_source ELSE 'provider' END,
			tagline = CASE WHEN $2 OR tagline_source = 'manual' THEN tagline ELSE '' END,
			tagline_source = CASE WHEN $2 OR tagline_source = 'manual' THEN tagline_source ELSE 'provider' END,
			poster_path = '', poster_source_path = '', poster_thumbhash = '',
			backdrop_path = '', backdrop_source_path = '', backdrop_thumbhash = '',
			logo_path = '', logo_source_path = '',
			updated_at = NOW()
		WHERE content_id = $1
	`, contentID, keepText)
	if err != nil {
		return fmt.Errorf("clearing media item localization text and artwork: %w", err)
	}
	return nil
}

// UpsertAITranslation writes AI-translated overview/tagline values. A nil
// pointer leaves that field untouched. Per field, the write lands only when the
// existing value is empty, or, for a forced re-translation, already
// AI-sourced: provider and manual text is never overwritten, not even by a
// forced one. A plain job fills only fields that are still empty when it
// writes, so it can't undo a forced re-translation that finished after it
// read the source (#2472). fromOverview and fromTagline are the base texts
// the translations were made from: a translation lands only while the item's
// base text still equals it, so a job that translated text since edited
// writes nothing, forced or not (#4237). Rows created here carry empty
// titles/artwork — the serving layer falls back to the base item for empty
// localized fields.
func (r *MediaItemLocalizationRepository) UpsertAITranslation(ctx context.Context, contentID, language string, overview, tagline *string, fromOverview, fromTagline string, force bool) error {
	if contentID == "" || language == "" {
		return fmt.Errorf("invalid media item AI localization")
	}
	if overview == nil && tagline == nil {
		return nil
	}

	// A provider's text doesn't show over a locked one (overviewApplies), so the
	// translation takes its place.
	itemOverviewLocked := "EXISTS (SELECT 1 FROM media_items WHERE content_id = $1 AND " + itemFieldLockedSQL(fieldOverviewLocked) + ")"
	_, err := r.pool.Exec(ctx, `
		INSERT INTO media_item_localizations (
			content_id, language, title, sort_title, overview, tagline,
			poster_path, poster_source_path, poster_thumbhash,
			backdrop_path, backdrop_source_path, backdrop_thumbhash,
			logo_path, logo_source_path,
			overview_source, tagline_source
		)
		SELECT
			$1, $2, '', '', COALESCE($3, ''), COALESCE($4, ''),
			'', '', '', '', '', '', '', '',
			CASE WHEN $3::text IS NULL THEN 'provider' ELSE 'ai' END,
			CASE WHEN $4::text IS NULL THEN 'provider' ELSE 'ai' END
		FROM media_items mi
		WHERE mi.content_id = $1
		  AND ($3::text IS NULL OR COALESCE(mi.overview, '') = $6)
		  AND ($4::text IS NULL OR COALESCE(mi.tagline, '') = $7)
		-- Waits for an edit of the base text in flight, then checks the
		-- committed text.
		FOR SHARE OF mi
		ON CONFLICT (content_id, language) DO UPDATE SET
			overview = CASE
				WHEN $3::text IS NULL OR media_item_localizations.overview_source = 'manual'
					THEN media_item_localizations.overview
				WHEN ($5 AND media_item_localizations.overview_source = 'ai') OR media_item_localizations.overview = ''
					OR (media_item_localizations.overview_source = 'provider' AND `+itemOverviewLocked+`)
					THEN EXCLUDED.overview
				ELSE media_item_localizations.overview END,
			overview_source = CASE
				WHEN $3::text IS NULL OR media_item_localizations.overview_source = 'manual'
					THEN media_item_localizations.overview_source
				WHEN ($5 AND media_item_localizations.overview_source = 'ai') OR media_item_localizations.overview = ''
					OR (media_item_localizations.overview_source = 'provider' AND `+itemOverviewLocked+`)
					THEN 'ai'
				ELSE media_item_localizations.overview_source END,
			tagline = CASE
				WHEN $4::text IS NULL OR media_item_localizations.tagline_source = 'manual'
					THEN media_item_localizations.tagline
				WHEN ($5 AND media_item_localizations.tagline_source = 'ai') OR media_item_localizations.tagline = ''
					OR (media_item_localizations.tagline_source = 'provider' AND `+itemOverviewLocked+`)
					THEN EXCLUDED.tagline
				ELSE media_item_localizations.tagline END,
			tagline_source = CASE
				WHEN $4::text IS NULL OR media_item_localizations.tagline_source = 'manual'
					THEN media_item_localizations.tagline_source
				WHEN ($5 AND media_item_localizations.tagline_source = 'ai') OR media_item_localizations.tagline = ''
					OR (media_item_localizations.tagline_source = 'provider' AND `+itemOverviewLocked+`)
					THEN 'ai'
				ELSE media_item_localizations.tagline_source END,
			updated_at = NOW()
	`, contentID, language, overview, tagline, force, fromOverview, fromTagline)
	if err != nil {
		return fmt.Errorf("upserting media item AI localization: %w", err)
	}
	return nil
}

func (r *MediaItemLocalizationRepository) Get(ctx context.Context, contentID, language string) (*models.MediaItemLocalization, error) {
	row := r.pool.QueryRow(ctx, `
		SELECT content_id, language, title, sort_title, overview, tagline,
		       poster_path, poster_source_path, poster_thumbhash,
		       backdrop_path, backdrop_source_path, backdrop_thumbhash,
		       logo_path, logo_source_path,
		       overview_source, tagline_source,
		       created_at, updated_at
		FROM media_item_localizations
		WHERE content_id = $1 AND language = $2
	`, contentID, language)
	return scanMediaItemLocalization(row)
}

func (r *MediaItemLocalizationRepository) GetByContentIDs(ctx context.Context, contentIDs []string, language string) (map[string]*models.MediaItemLocalization, error) {
	result := make(map[string]*models.MediaItemLocalization, len(contentIDs))
	if len(contentIDs) == 0 || language == "" {
		return result, nil
	}
	rows, err := r.pool.Query(ctx, `
		SELECT content_id, language, title, sort_title, overview, tagline,
		       poster_path, poster_source_path, poster_thumbhash,
		       backdrop_path, backdrop_source_path, backdrop_thumbhash,
		       logo_path, logo_source_path,
		       overview_source, tagline_source,
		       created_at, updated_at
		FROM media_item_localizations
		WHERE language = $1 AND content_id = ANY($2)
	`, language, contentIDs)
	if err != nil {
		return nil, fmt.Errorf("querying media item localizations: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		loc, scanErr := scanMediaItemLocalization(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		result[loc.ContentID] = loc
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating media item localizations: %w", err)
	}
	return result, nil
}

// ListByContentID returns every stored language's localization of one title,
// read by the table's primary key.
func (r *MediaItemLocalizationRepository) ListByContentID(ctx context.Context, contentID string) ([]*models.MediaItemLocalization, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT content_id, language, title, sort_title, overview, tagline,
		       poster_path, poster_source_path, poster_thumbhash,
		       backdrop_path, backdrop_source_path, backdrop_thumbhash,
		       logo_path, logo_source_path,
		       overview_source, tagline_source,
		       created_at, updated_at
		FROM media_item_localizations
		WHERE content_id = $1
		ORDER BY language
	`, contentID)
	if err != nil {
		return nil, fmt.Errorf("querying media item localizations: %w", err)
	}
	defer rows.Close()
	var result []*models.MediaItemLocalization
	for rows.Next() {
		loc, scanErr := scanMediaItemLocalization(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		result = append(result, loc)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating media item localizations: %w", err)
	}
	return result, nil
}

func (r *MediaItemLocalizationRepository) UpdateArtworkIfSourceMatches(ctx context.Context, contentID, language, imageType, sourcePath, cachedPath, thumbhash string) (bool, error) {
	if r == nil || r.pool == nil {
		return false, nil
	}

	var query string
	var args []any
	switch imageType {
	case "poster":
		query = `
			UPDATE media_item_localizations
			SET poster_path = $4,
				poster_source_path = $3,
				poster_thumbhash = NULLIF($5, ''),
				updated_at = NOW()
			WHERE content_id = $1
			  AND language = $2
			  AND poster_source_path = $3`
		args = []any{contentID, language, sourcePath, cachedPath, thumbhash}
	case "backdrop":
		query = `
			UPDATE media_item_localizations
			SET backdrop_path = $4,
				backdrop_source_path = $3,
				backdrop_thumbhash = NULLIF($5, ''),
				updated_at = NOW()
			WHERE content_id = $1
			  AND language = $2
			  AND backdrop_source_path = $3`
		args = []any{contentID, language, sourcePath, cachedPath, thumbhash}
	case "logo":
		query = `
			UPDATE media_item_localizations
			SET logo_path = $4,
				logo_source_path = $3,
				updated_at = NOW()
			WHERE content_id = $1
			  AND language = $2
			  AND logo_source_path = $3`
		args = []any{contentID, language, sourcePath, cachedPath}
	default:
		return false, fmt.Errorf("unsupported localized media item artwork type %q", imageType)
	}

	tag, err := r.pool.Exec(ctx, query, args...)
	if err != nil {
		return false, fmt.Errorf("updating localized media item cached artwork: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

type SeasonLocalizationRepository struct {
	pool *pgxpool.Pool
}

func NewSeasonLocalizationRepository(pool *pgxpool.Pool) *SeasonLocalizationRepository {
	return &SeasonLocalizationRepository{pool: pool}
}

// Upsert writes a provider localization; overview respects provenance (see
// MediaItemLocalizationRepository.Upsert).
func (r *SeasonLocalizationRepository) Upsert(ctx context.Context, loc *models.SeasonLocalization) error {
	if loc == nil || loc.SeasonContentID == "" || loc.Language == "" {
		return fmt.Errorf("invalid season localization")
	}
	_, err := r.pool.Exec(ctx, `
		INSERT INTO season_localizations (
			season_content_id, language, title, overview, poster_path, poster_source_path, poster_thumbhash
		) VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (season_content_id, language) DO UPDATE SET
			title = EXCLUDED.title,
			overview = CASE
				WHEN season_localizations.overview_source = 'manual' OR EXCLUDED.overview = ''
					THEN season_localizations.overview
				ELSE EXCLUDED.overview END,
			overview_source = CASE
				WHEN season_localizations.overview_source = 'manual' OR EXCLUDED.overview = ''
					THEN season_localizations.overview_source
				ELSE 'provider' END,
			poster_path = EXCLUDED.poster_path,
			poster_source_path = EXCLUDED.poster_source_path,
			poster_thumbhash = EXCLUDED.poster_thumbhash,
			updated_at = NOW()
	`, loc.SeasonContentID, loc.Language, loc.Title, loc.Overview, loc.PosterPath, loc.PosterSourcePath, loc.PosterThumbhash)
	if err != nil {
		return fmt.Errorf("upserting season localization: %w", err)
	}
	return nil
}

// BulkUpsert writes provider season localizations in one atomic statement.
// Overview provenance follows the same rules as Upsert.
func (r *SeasonLocalizationRepository) BulkUpsert(ctx context.Context, localizations []*models.SeasonLocalization) error {
	if len(localizations) == 0 {
		return nil
	}
	seasonContentIDs := make([]string, len(localizations))
	languages := make([]string, len(localizations))
	titles := make([]string, len(localizations))
	overviews := make([]string, len(localizations))
	posterPaths := make([]string, len(localizations))
	posterSourcePaths := make([]string, len(localizations))
	posterThumbhashes := make([]string, len(localizations))
	for i, loc := range localizations {
		if loc == nil || loc.SeasonContentID == "" || loc.Language == "" {
			return fmt.Errorf("invalid season localization at index %d", i)
		}
		seasonContentIDs[i] = loc.SeasonContentID
		languages[i] = loc.Language
		titles[i] = loc.Title
		overviews[i] = loc.Overview
		posterPaths[i] = loc.PosterPath
		posterSourcePaths[i] = loc.PosterSourcePath
		posterThumbhashes[i] = loc.PosterThumbhash
	}

	_, err := r.pool.Exec(ctx, `
		INSERT INTO season_localizations (
			season_content_id, language, title, overview, poster_path, poster_source_path, poster_thumbhash
		)
		SELECT * FROM unnest(
			$1::text[], $2::text[], $3::text[], $4::text[], $5::text[], $6::text[], $7::text[]
		)
		ON CONFLICT (season_content_id, language) DO UPDATE SET
			title = EXCLUDED.title,
			overview = CASE
				WHEN season_localizations.overview_source = 'manual' OR EXCLUDED.overview = ''
					THEN season_localizations.overview
				ELSE EXCLUDED.overview END,
			overview_source = CASE
				WHEN season_localizations.overview_source = 'manual' OR EXCLUDED.overview = ''
					THEN season_localizations.overview_source
				ELSE 'provider' END,
			poster_path = EXCLUDED.poster_path,
			poster_source_path = EXCLUDED.poster_source_path,
			poster_thumbhash = EXCLUDED.poster_thumbhash,
			updated_at = NOW()
	`, seasonContentIDs, languages, titles, overviews, posterPaths, posterSourcePaths, posterThumbhashes)
	if err != nil {
		return fmt.Errorf("bulk upserting season localizations: %w", err)
	}
	return nil
}

// UpsertAIOverview writes an AI-translated season overview (see
// MediaItemLocalizationRepository.UpsertAITranslation for the precedence).
func (r *SeasonLocalizationRepository) UpsertAIOverview(ctx context.Context, seasonContentID, language, overview, from string, force bool) error {
	if seasonContentID == "" || language == "" {
		return fmt.Errorf("invalid season AI localization")
	}
	_, err := r.pool.Exec(ctx, `
		INSERT INTO season_localizations (
			season_content_id, language, title, overview, poster_path, poster_source_path, poster_thumbhash, overview_source
		)
		SELECT $1, $2, '', $3, '', '', '', 'ai'
		FROM seasons b
		WHERE b.content_id = $1 AND COALESCE(b.overview, '') = $5
		FOR SHARE OF b
		ON CONFLICT (season_content_id, language) DO UPDATE SET
			overview = CASE
				WHEN season_localizations.overview_source = 'manual'
					THEN season_localizations.overview
				WHEN ($4 AND season_localizations.overview_source = 'ai') OR season_localizations.overview = ''
					THEN EXCLUDED.overview
				ELSE season_localizations.overview END,
			overview_source = CASE
				WHEN season_localizations.overview_source = 'manual'
					THEN season_localizations.overview_source
				WHEN ($4 AND season_localizations.overview_source = 'ai') OR season_localizations.overview = ''
					THEN 'ai'
				ELSE season_localizations.overview_source END,
			updated_at = NOW()
	`, seasonContentID, language, overview, force, from)
	if err != nil {
		return fmt.Errorf("upserting season AI localization: %w", err)
	}
	return nil
}

func (r *SeasonLocalizationRepository) Get(ctx context.Context, seasonContentID, language string) (*models.SeasonLocalization, error) {
	row := r.pool.QueryRow(ctx, `
			SELECT season_content_id, language, title, overview, poster_path, poster_source_path, poster_thumbhash,
		       overview_source, created_at, updated_at
		FROM season_localizations
		WHERE season_content_id = $1 AND language = $2
	`, seasonContentID, language)
	return scanSeasonLocalization(row)
}

func (r *SeasonLocalizationRepository) GetBySeasonIDs(ctx context.Context, seasonIDs []string, language string) (map[string]*models.SeasonLocalization, error) {
	result := make(map[string]*models.SeasonLocalization, len(seasonIDs))
	if len(seasonIDs) == 0 || language == "" {
		return result, nil
	}
	rows, err := r.pool.Query(ctx, `
			SELECT season_content_id, language, title, overview, poster_path, poster_source_path, poster_thumbhash,
		       overview_source, created_at, updated_at
		FROM season_localizations
		WHERE language = $1 AND season_content_id = ANY($2)
	`, language, seasonIDs)
	if err != nil {
		return nil, fmt.Errorf("querying season localizations: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		loc, scanErr := scanSeasonLocalization(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		result[loc.SeasonContentID] = loc
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating season localizations: %w", err)
	}
	return result, nil
}

// ListBySeasonID returns every stored language's localization of one season,
// read by the table's primary key.
func (r *SeasonLocalizationRepository) ListBySeasonID(ctx context.Context, seasonContentID string) ([]*models.SeasonLocalization, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT season_content_id, language, title, overview, poster_path, poster_source_path, poster_thumbhash,
		       overview_source, created_at, updated_at
		FROM season_localizations
		WHERE season_content_id = $1
		ORDER BY language
	`, seasonContentID)
	if err != nil {
		return nil, fmt.Errorf("querying season localizations: %w", err)
	}
	defer rows.Close()
	var result []*models.SeasonLocalization
	for rows.Next() {
		loc, scanErr := scanSeasonLocalization(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		result = append(result, loc)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating season localizations: %w", err)
	}
	return result, nil
}

func (r *SeasonLocalizationRepository) UpdateArtworkIfSourceMatches(ctx context.Context, seasonContentID, language, sourcePath, cachedPath, thumbhash string) (bool, error) {
	if r == nil || r.pool == nil {
		return false, nil
	}
	tag, err := r.pool.Exec(ctx, `
		UPDATE season_localizations
		SET poster_path = $4,
			poster_source_path = $3,
			poster_thumbhash = NULLIF($5, ''),
			updated_at = NOW()
		WHERE season_content_id = $1
		  AND language = $2
		  AND poster_source_path = $3
	`, seasonContentID, language, sourcePath, cachedPath, thumbhash)
	if err != nil {
		return false, fmt.Errorf("updating localized season cached artwork: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

type EpisodeLocalizationRepository struct {
	pool *pgxpool.Pool
}

func NewEpisodeLocalizationRepository(pool *pgxpool.Pool) *EpisodeLocalizationRepository {
	return &EpisodeLocalizationRepository{pool: pool}
}

// Upsert writes a provider localization; overview respects provenance (see
// MediaItemLocalizationRepository.Upsert).
func (r *EpisodeLocalizationRepository) Upsert(ctx context.Context, loc *models.EpisodeLocalization) error {
	if loc == nil || loc.EpisodeContentID == "" || loc.Language == "" {
		return fmt.Errorf("invalid episode localization")
	}
	_, err := r.pool.Exec(ctx, `
		INSERT INTO episode_localizations (episode_content_id, language, title, overview)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (episode_content_id, language) DO UPDATE SET
			title = EXCLUDED.title,
			overview = CASE
				WHEN episode_localizations.overview_source = 'manual' OR EXCLUDED.overview = ''
					THEN episode_localizations.overview
				ELSE EXCLUDED.overview END,
			overview_source = CASE
				WHEN episode_localizations.overview_source = 'manual' OR EXCLUDED.overview = ''
					THEN episode_localizations.overview_source
				ELSE 'provider' END,
			updated_at = NOW()
	`, loc.EpisodeContentID, loc.Language, loc.Title, loc.Overview)
	if err != nil {
		return fmt.Errorf("upserting episode localization: %w", err)
	}
	return nil
}

// BulkUpsert writes provider episode localizations in one atomic statement.
// Overview provenance follows the same rules as Upsert.
func (r *EpisodeLocalizationRepository) BulkUpsert(ctx context.Context, localizations []*models.EpisodeLocalization) error {
	if len(localizations) == 0 {
		return nil
	}
	episodeContentIDs := make([]string, len(localizations))
	languages := make([]string, len(localizations))
	titles := make([]string, len(localizations))
	overviews := make([]string, len(localizations))
	for i, loc := range localizations {
		if loc == nil || loc.EpisodeContentID == "" || loc.Language == "" {
			return fmt.Errorf("invalid episode localization at index %d", i)
		}
		episodeContentIDs[i] = loc.EpisodeContentID
		languages[i] = loc.Language
		titles[i] = loc.Title
		overviews[i] = loc.Overview
	}

	_, err := r.pool.Exec(ctx, `
		INSERT INTO episode_localizations (episode_content_id, language, title, overview)
		SELECT * FROM unnest($1::text[], $2::text[], $3::text[], $4::text[])
		ON CONFLICT (episode_content_id, language) DO UPDATE SET
			title = EXCLUDED.title,
			overview = CASE
				WHEN episode_localizations.overview_source = 'manual' OR EXCLUDED.overview = ''
					THEN episode_localizations.overview
				ELSE EXCLUDED.overview END,
			overview_source = CASE
				WHEN episode_localizations.overview_source = 'manual' OR EXCLUDED.overview = ''
					THEN episode_localizations.overview_source
				ELSE 'provider' END,
			updated_at = NOW()
	`, episodeContentIDs, languages, titles, overviews)
	if err != nil {
		return fmt.Errorf("bulk upserting episode localizations: %w", err)
	}
	return nil
}

// UpsertAIOverview writes an AI-translated episode overview (see
// MediaItemLocalizationRepository.UpsertAITranslation for the precedence).
func (r *EpisodeLocalizationRepository) UpsertAIOverview(ctx context.Context, episodeContentID, language, overview, from string, force bool) error {
	if episodeContentID == "" || language == "" {
		return fmt.Errorf("invalid episode AI localization")
	}
	_, err := r.pool.Exec(ctx, `
		INSERT INTO episode_localizations (episode_content_id, language, title, overview, overview_source)
		SELECT $1, $2, '', $3, 'ai'
		FROM episodes b
		WHERE b.content_id = $1 AND COALESCE(b.overview, '') = $5
		FOR SHARE OF b
		ON CONFLICT (episode_content_id, language) DO UPDATE SET
			overview = CASE
				WHEN episode_localizations.overview_source = 'manual'
					THEN episode_localizations.overview
				WHEN ($4 AND episode_localizations.overview_source = 'ai') OR episode_localizations.overview = ''
					THEN EXCLUDED.overview
				ELSE episode_localizations.overview END,
			overview_source = CASE
				WHEN episode_localizations.overview_source = 'manual'
					THEN episode_localizations.overview_source
				WHEN ($4 AND episode_localizations.overview_source = 'ai') OR episode_localizations.overview = ''
					THEN 'ai'
				ELSE episode_localizations.overview_source END,
			updated_at = NOW()
	`, episodeContentID, language, overview, force, from)
	if err != nil {
		return fmt.Errorf("upserting episode AI localization: %w", err)
	}
	return nil
}

func (r *EpisodeLocalizationRepository) Get(ctx context.Context, episodeContentID, language string) (*models.EpisodeLocalization, error) {
	row := r.pool.QueryRow(ctx, `
		SELECT episode_content_id, language, title, overview, overview_source, created_at, updated_at
		FROM episode_localizations
		WHERE episode_content_id = $1 AND language = $2
	`, episodeContentID, language)
	return scanEpisodeLocalization(row)
}

func (r *EpisodeLocalizationRepository) GetByEpisodeIDs(ctx context.Context, episodeIDs []string, language string) (map[string]*models.EpisodeLocalization, error) {
	result := make(map[string]*models.EpisodeLocalization, len(episodeIDs))
	if len(episodeIDs) == 0 || language == "" {
		return result, nil
	}
	rows, err := r.pool.Query(ctx, `
		SELECT episode_content_id, language, title, overview, overview_source, created_at, updated_at
		FROM episode_localizations
		WHERE language = $1 AND episode_content_id = ANY($2)
	`, language, episodeIDs)
	if err != nil {
		return nil, fmt.Errorf("querying episode localizations: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		loc, scanErr := scanEpisodeLocalization(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		result[loc.EpisodeContentID] = loc
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating episode localizations: %w", err)
	}
	return result, nil
}

func scanMediaItemLocalization(row pgx.Row) (*models.MediaItemLocalization, error) {
	var loc models.MediaItemLocalization
	if err := row.Scan(
		&loc.ContentID,
		&loc.Language,
		&loc.Title,
		&loc.SortTitle,
		&loc.Overview,
		&loc.Tagline,
		&loc.PosterPath,
		&loc.PosterSourcePath,
		&loc.PosterThumbhash,
		&loc.BackdropPath,
		&loc.BackdropSourcePath,
		&loc.BackdropThumbhash,
		&loc.LogoPath,
		&loc.LogoSourcePath,
		&loc.OverviewSource,
		&loc.TaglineSource,
		&loc.CreatedAt,
		&loc.UpdatedAt,
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("scanning media item localization: %w", err)
	}
	return &loc, nil
}

func scanSeasonLocalization(row pgx.Row) (*models.SeasonLocalization, error) {
	var loc models.SeasonLocalization
	if err := row.Scan(
		&loc.SeasonContentID,
		&loc.Language,
		&loc.Title,
		&loc.Overview,
		&loc.PosterPath,
		&loc.PosterSourcePath,
		&loc.PosterThumbhash,
		&loc.OverviewSource,
		&loc.CreatedAt,
		&loc.UpdatedAt,
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("scanning season localization: %w", err)
	}
	return &loc, nil
}

func scanEpisodeLocalization(row pgx.Row) (*models.EpisodeLocalization, error) {
	var loc models.EpisodeLocalization
	if err := row.Scan(
		&loc.EpisodeContentID,
		&loc.Language,
		&loc.Title,
		&loc.Overview,
		&loc.OverviewSource,
		&loc.CreatedAt,
		&loc.UpdatedAt,
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("scanning episode localization: %w", err)
	}
	return &loc, nil
}
