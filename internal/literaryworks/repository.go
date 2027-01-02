package literaryworks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

var ErrWorkNotFound = errors.New("literary work not found")

type Repository struct {
	pool *pgxpool.Pool
}

func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{pool: pool}
}

type CreateWorkParams struct {
	WorkID           string
	CanonicalTitle   string
	SortTitle        string
	NormalizedTitle  string
	PrimaryAuthorKey string
	Description      string
	Publisher        string
	Genres           []string
}

type LinkItemParams struct {
	ContentID  string
	FormatType string
	LinkSource string
	Confidence float64
}

type WorkItemDetail struct {
	ContentID  string
	FormatType string
	LibraryID  int
	Files      []WorkFile
	Progress   *ProgressResponse
}

type WorkFile struct {
	FileID          int
	MediaFolderID   int
	FilePath        string
	Size            int64
	DurationSeconds float64
	Resolution      string
}

type MatchItemWithWork struct {
	MatchItem
	WorkID string
}

func (r *Repository) CreateWork(ctx context.Context, p CreateWorkParams) (*Work, error) {
	if r == nil || r.pool == nil {
		return nil, fmt.Errorf("literary works repository requires a database pool")
	}
	if p.Genres == nil {
		p.Genres = []string{}
	}
	row := r.pool.QueryRow(ctx, `
		INSERT INTO literary_works (
			work_id, canonical_title, sort_title, normalized_title,
			primary_author_key, description, publisher, genres
		)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
		ON CONFLICT (work_id) DO UPDATE SET
			canonical_title = EXCLUDED.canonical_title,
			sort_title = EXCLUDED.sort_title,
			normalized_title = EXCLUDED.normalized_title,
			primary_author_key = EXCLUDED.primary_author_key,
			description = EXCLUDED.description,
			publisher = EXCLUDED.publisher,
			genres = EXCLUDED.genres,
			updated_at = NOW()
		RETURNING work_id, canonical_title, COALESCE(sort_title, ''), normalized_title,
			primary_author_key, COALESCE(primary_cover_content_id, ''),
			COALESCE(description, ''), published_date, COALESCE(publisher, ''),
			genres, created_at, updated_at
	`, p.WorkID, p.CanonicalTitle, p.SortTitle, p.NormalizedTitle, p.PrimaryAuthorKey, p.Description, p.Publisher, p.Genres)
	return scanWork(row)
}

// createAutomaticWork preserves existing work metadata and uses a separate ID
// only when either anchor cannot join the normal title/author-derived work.
func (r *Repository) createAutomaticWork(ctx context.Context, p CreateWorkParams, anchors []string) (string, error) {
	if r == nil || r.pool == nil {
		return "", fmt.Errorf("literary works repository requires a database pool")
	}
	var ignored bool
	if err := r.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM literary_work_items member
			JOIN literary_work_match_decisions d ON d.decision='ignored' AND (
				(d.source_content_id=ANY($2) AND d.target_content_id=member.content_id)
				OR (d.target_content_id=ANY($2) AND d.source_content_id=member.content_id)
			)
			WHERE member.work_id=$1
		)
	`, p.WorkID, anchors).Scan(&ignored); err != nil {
		return "", err
	}
	if ignored {
		// A deterministic fallback could itself contain an ignored edition
		// from an earlier link. The guarded linking transaction still owns
		// membership assignment if another event links either anchor first.
		p.WorkID = "work-" + uuid.NewString()
	}
	if p.Genres == nil {
		p.Genres = []string{}
	}
	_, err := r.pool.Exec(ctx, `
		INSERT INTO literary_works (
			work_id, canonical_title, sort_title, normalized_title,
			primary_author_key, description, publisher, genres
		)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
		ON CONFLICT (work_id) DO NOTHING
	`, p.WorkID, p.CanonicalTitle, p.SortTitle, p.NormalizedTitle, p.PrimaryAuthorKey, p.Description, p.Publisher, p.Genres)
	return p.WorkID, err
}

func (r *Repository) GetWork(ctx context.Context, workID string) (*Work, error) {
	if r == nil || r.pool == nil {
		return nil, fmt.Errorf("literary works repository requires a database pool")
	}
	row := r.pool.QueryRow(ctx, `
		SELECT work_id, canonical_title, COALESCE(sort_title, ''), normalized_title,
			primary_author_key, COALESCE(primary_cover_content_id, ''),
			COALESCE(description, ''), published_date, COALESCE(publisher, ''),
			genres, created_at, updated_at
		FROM literary_works
		WHERE work_id = $1
	`, workID)
	work, err := scanWork(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrWorkNotFound
	}
	return work, err
}

func (r *Repository) GetFirstWorkIDForContentIDs(ctx context.Context, contentIDs []string) (string, error) {
	if r == nil || r.pool == nil {
		return "", fmt.Errorf("literary works repository requires a database pool")
	}
	if len(contentIDs) == 0 {
		return "", nil
	}
	var workID string
	err := r.pool.QueryRow(ctx, `
		SELECT work_id
		FROM literary_work_items
		WHERE content_id = ANY($1)
		ORDER BY updated_at DESC
		LIMIT 1
	`, contentIDs).Scan(&workID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return workID, err
}

func (r *Repository) GetMatchItem(ctx context.Context, contentID string) (MatchItemWithWork, error) {
	items, err := r.listMatchItems(ctx, `
		WHERE mi.content_id = $1
		  AND mi.type IN ('ebook', 'audiobook')
	`, contentID)
	if err != nil {
		return MatchItemWithWork{}, err
	}
	if len(items) == 0 {
		return MatchItemWithWork{}, ErrWorkNotFound
	}
	return items[0], nil
}

// inSomeLibrary reports whether the item is a member of any library. An
// edition in none (one the file removal grace holds, or a fresh row not yet
// published) is not offered as a match and does not start one; its existing
// work link stays, so it is grouped again when its file returns.
func (r *Repository) inSomeLibrary(ctx context.Context, contentID string) (bool, error) {
	if r == nil || r.pool == nil {
		return false, errors.New("literary works repository requires a database pool")
	}
	var in bool
	err := r.pool.QueryRow(ctx, `SELECT `+catalog.InSomeLibraryWhere("$1::text"), contentID).Scan(&in)
	return in, err
}

func (r *Repository) ListMatchCandidates(ctx context.Context, source MatchItem, limit int) ([]MatchItemWithWork, error) {
	items, _, err := r.listMatchCandidatesPage(ctx, source, limit, nil, nil)
	return items, err
}

type matchCandidateCursor struct {
	title     string
	contentID string
}

func (r *Repository) listMatchCandidatesPage(ctx context.Context, source MatchItem, limit int, after *matchCandidateCursor, autoWorkID *string) ([]MatchItemWithWork, *matchCandidateCursor, error) {
	if limit <= 0 {
		limit = 20
	}
	// Two phases: pick candidate IDs with indexable base-table predicates, then
	// hydrate only those rows. This keeps the per-row lateral aggregates in
	// listMatchItems off every opposite-format book and on the LIMIT rows we keep.
	contentIDs, next, err := r.listMatchCandidateIDs(ctx, source, limit, after, autoWorkID)
	if err != nil {
		return nil, nil, err
	}
	if len(contentIDs) == 0 {
		return nil, nil, nil
	}
	items, err := r.listMatchItems(ctx, `
		WHERE mi.content_id = ANY($1)
		ORDER BY mi.title ASC, mi.content_id ASC
	`, contentIDs)
	if err != nil {
		return nil, nil, err
	}
	return items, next, nil
}

// listMatchCandidateIDs selects opposite-format candidate content IDs using only
// predicates that can ride base-table indexes (title on media_items, provider IDs
// on media_item_provider_ids, series on the format-specific series table) instead
// of filtering on lateral aggregate output. The opposite format is fixed by the
// source type, so the series lookup targets a single concrete table.
func (r *Repository) listMatchCandidateIDs(ctx context.Context, source MatchItem, limit int, after *matchCandidateCursor, autoWorkID *string) ([]string, *matchCandidateCursor, error) {
	if r == nil || r.pool == nil {
		return nil, nil, fmt.Errorf("literary works repository requires a database pool")
	}
	query, args := buildMatchCandidateQuery(source, limit, after, autoWorkID)
	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var ids []string
	var last matchCandidateCursor
	for rows.Next() {
		if err := rows.Scan(&last.contentID, &last.title); err != nil {
			return nil, nil, err
		}
		ids = append(ids, last.contentID)
	}
	if len(ids) == limit {
		return ids, &last, rows.Err()
	}
	return ids, nil, rows.Err()
}

// buildMatchCandidateQuery assembles the candidate-selection SQL and its args.
//
// Each match predicate (title, provider id, series) is emitted as its own
// UNION branch so that every branch can ride a base-table index. Joining the
// predicates with OR instead forces the planner to scan the whole ebook/
// audiobook partition and filter row by row, which on a large library is
// ~1000x slower and defeats idx_media_items_books_title_lower.
//
// The expensive, low-selectivity predicates that must apply to every candidate
// (the ignored-decision NOT EXISTS on the source, the optional autoWorkID
// exclusions, and the keyset pagination bound) are applied once in the outer
// wrapper over the small UNION-ed id set, together with ORDER BY / LIMIT, so
// they cannot silently drop from a branch and resurrect ignored pairs.
func buildMatchCandidateQuery(source MatchItem, limit int, after *matchCandidateCursor, autoWorkID *string) (string, []any) {
	// Candidates are the opposite format of the source; match their own series table.
	seriesTable := "ebook_series"
	if source.Type == "ebook" {
		seriesTable = "audiobook_series"
	}
	args := []any{source.ContentID, source.Type}
	matchFilters := make([]string, 0, 3)
	if strings.TrimSpace(source.Title) != "" {
		args = append(args, source.Title)
		matchFilters = append(matchFilters, fmt.Sprintf("LOWER(mi.title) = LOWER($%d)", len(args)))
	}
	for provider, providerID := range source.ExternalIDs {
		if provider == "" || provider == "asin" || providerID == "" {
			continue
		}
		args = append(args, provider, providerID)
		matchFilters = append(matchFilters, fmt.Sprintf(
			"EXISTS (SELECT 1 FROM media_item_provider_ids mip WHERE mip.content_id = mi.content_id AND mip.provider = $%d AND mip.provider_id = $%d)",
			len(args)-1,
			len(args),
		))
	}
	// Every edition of a book may claim its work, so these branches ride
	// idx_media_item_work_ids_provider_id instead of a unique key.
	for _, provider := range slices.Sorted(maps.Keys(source.WorkIDs)) {
		workID := source.WorkIDs[provider].ID
		if provider == "" || workID == "" {
			continue
		}
		args = append(args, provider, workID)
		matchFilters = append(matchFilters, fmt.Sprintf(
			"EXISTS (SELECT 1 FROM media_item_work_ids w WHERE w.content_id = mi.content_id AND w.provider = $%d AND w.provider_id = $%d)",
			len(args)-1,
			len(args),
		))
	}
	if strings.TrimSpace(source.SeriesName) != "" && source.SeriesIndex != nil {
		args = append(args, source.SeriesName, *source.SeriesIndex)
		matchFilters = append(matchFilters, fmt.Sprintf(
			"EXISTS (SELECT 1 FROM %s bs WHERE bs.content_id = mi.content_id AND LOWER(bs.series_name) = LOWER($%d) AND bs.series_index = $%d)",
			seriesTable,
			len(args)-1,
			len(args),
		))
	}

	// Cheap predicates that can ride the index in every branch.
	const branchBase = `		SELECT mi.content_id, mi.title
		FROM media_items mi
		WHERE mi.content_id <> $1
		  AND mi.type IN ('ebook', 'audiobook')
		  AND mi.type <> $2`
	branches := make([]string, 0, len(matchFilters))
	if len(matchFilters) == 0 {
		// No match predicates: every opposite-format item is a candidate, same
		// as the pre-UNION query with an empty disjunction.
		branches = append(branches, branchBase)
	} else {
		for _, filter := range matchFilters {
			branches = append(branches, branchBase+"\n\t\t  AND "+filter)
		}
	}
	candidates := strings.Join(branches, "\n\t\tUNION\n")

	// Outer predicates applied once to the UNION-ed candidate ids. The
	// library membership and ignored-decision checks are always present: an
	// edition in no library (held by the file removal grace) is not offered.
	outerWhere := catalog.InSomeLibraryWhere("mi.content_id") + `
		AND NOT EXISTS (
			SELECT 1 FROM literary_work_match_decisions d
			WHERE d.decision = 'ignored'
			  AND (
				(d.source_content_id = $1 AND d.target_content_id = mi.content_id)
				OR (d.source_content_id = mi.content_id AND d.target_content_id = $1)
			  )
		)`
	if autoWorkID != nil {
		// Reject ineligible anchors before scoring, so an ignored relationship
		// with a work member cannot hide another valid match on this page.
		// A nil work filter keeps public candidate suggestions pairwise.
		args = append(args, *autoWorkID)
		outerWhere += fmt.Sprintf(`
		AND NOT EXISTS (
			SELECT 1 FROM literary_work_items member
			JOIN literary_work_match_decisions d ON d.decision='ignored' AND (
				(d.source_content_id=mi.content_id AND d.target_content_id=member.content_id)
				OR (d.target_content_id=mi.content_id AND d.source_content_id=member.content_id)
			)
			WHERE member.work_id=$%d
		)
		AND NOT EXISTS (
			SELECT 1 FROM literary_work_items candidate
			JOIN literary_work_items member ON member.work_id=candidate.work_id
			JOIN literary_work_match_decisions d ON d.decision='ignored' AND (
				(d.source_content_id=$1 AND d.target_content_id=member.content_id)
				OR (d.target_content_id=$1 AND d.source_content_id=member.content_id)
			)
			WHERE candidate.content_id=mi.content_id
		)`, len(args))
	}
	if after != nil {
		args = append(args, after.title, after.contentID)
		outerWhere += fmt.Sprintf("\n\t\tAND (mi.title, mi.content_id) > ($%d, $%d)", len(args)-1, len(args))
	}
	args = append(args, limit)
	query := `
	WITH candidates AS (
` + candidates + `
	)
	SELECT mi.content_id, mi.title
	FROM candidates mi
	WHERE ` + outerWhere + `
	ORDER BY mi.title ASC, mi.content_id ASC
	LIMIT $` + fmt.Sprint(len(args)) + `
	`
	return query, args
}

// listMatchItems returns the match projection of the media items selected by
// suffix, a WHERE clause with optional ORDER BY bound to args.
func (r *Repository) listMatchItems(ctx context.Context, suffix string, args ...any) ([]MatchItemWithWork, error) {
	if r == nil || r.pool == nil {
		return nil, fmt.Errorf("literary works repository requires a database pool")
	}
	rows, err := r.pool.Query(ctx, `
		SELECT mi.content_id,
		       mi.type,
		       mi.title,
		       COALESCE(mi.year, 0),
		       COALESCE(mi.studios[1], '') AS publisher,
		       COALESCE(people.authors, '{}'::text[]) AS authors,
		       COALESCE(people.narrators, '{}'::text[]) AS narrators,
		       COALESCE(book_series.series_name, '') AS series_name,
		       book_series.series_index,
		       COALESCE(provider_ids.external_ids, '{}'::jsonb) AS external_ids,
		       COALESCE(work_ids.work_ids, '{}'::jsonb) AS work_ids,
		       COALESCE(lwi.work_id, '') AS work_id
		FROM media_items mi
		LEFT JOIN literary_work_items lwi ON lwi.content_id = mi.content_id
		LEFT JOIN LATERAL (
			SELECT
				array_agg(p.name ORDER BY ip.sort_order, p.name) FILTER (WHERE ip.kind = 7) AS authors,
				array_agg(p.name ORDER BY ip.sort_order, p.name) FILTER (WHERE ip.kind = 8) AS narrators
			FROM item_people ip
			JOIN people p ON p.id = ip.person_id
			WHERE ip.content_id = mi.content_id
		) people ON TRUE
		LEFT JOIN LATERAL (
			SELECT s.series_name, s.series_index
			FROM (
				SELECT content_id, series_name, series_index FROM ebook_series WHERE mi.type = 'ebook'
				UNION ALL
				SELECT content_id, series_name, series_index FROM audiobook_series WHERE mi.type = 'audiobook'
			) s
			WHERE s.content_id = mi.content_id
			LIMIT 1
		) book_series ON TRUE
		LEFT JOIN LATERAL (
			SELECT jsonb_object_agg(provider, provider_id) AS external_ids
			FROM media_item_provider_ids mip
			WHERE mip.content_id = mi.content_id
		) provider_ids ON TRUE
		LEFT JOIN LATERAL (
			SELECT jsonb_object_agg(w.provider, jsonb_build_object('id', w.provider_id, 'evidence', w.evidence)) AS work_ids
			FROM media_item_work_ids w
			WHERE w.content_id = mi.content_id
		) work_ids ON TRUE
		`+suffix, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []MatchItemWithWork
	for rows.Next() {
		item, err := scanMatchItem(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (r *Repository) GetWorkWithItems(ctx context.Context, workID string, filter catalog.AccessFilter) (*Work, []WorkItemDetail, error) {
	work, err := r.GetWork(ctx, workID)
	if err != nil {
		return nil, nil, err
	}
	where, args := workItemsAccessWhere(workID, filter)
	rows, err := r.pool.Query(ctx, `
		SELECT lwi.content_id, lwi.format_type, COALESCE(MIN(mil.media_folder_id), 0)::int
		FROM literary_work_items lwi
		JOIN media_items mi ON mi.content_id = lwi.content_id
		LEFT JOIN media_item_libraries mil ON mil.content_id = lwi.content_id
		WHERE `+where+`
		GROUP BY lwi.content_id, lwi.format_type
		ORDER BY lwi.format_type, lwi.content_id
	`, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var items []WorkItemDetail
	for rows.Next() {
		var item WorkItemDetail
		if err := rows.Scan(&item.ContentID, &item.FormatType, &item.LibraryID); err != nil {
			return nil, nil, err
		}
		item.Files, err = r.ListFiles(ctx, item.ContentID, filter)
		if err != nil {
			return nil, nil, err
		}
		item.Progress, err = r.GetProgress(ctx, item.ContentID, item.FormatType, filter)
		if err != nil {
			return nil, nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	if len(items) == 0 {
		return nil, nil, ErrWorkNotFound
	}
	return work, items, nil
}

func workItemsAccessWhere(workID string, filter catalog.AccessFilter) (string, []any) {
	conditions := []string{"lwi.work_id = $1"}
	args := []any{workID}
	argIdx := 2
	appendWorkItemsAccessFilters(&conditions, &args, &argIdx, filter)
	return strings.Join(conditions, " AND "), args
}

func workItemsAccessWhereForWorkIDs(workIDs []string, filter catalog.AccessFilter) (string, []any) {
	conditions := []string{"lwi.work_id = ANY($1)"}
	args := []any{workIDs}
	argIdx := 2
	appendWorkItemsAccessFilters(&conditions, &args, &argIdx, filter)
	return strings.Join(conditions, " AND "), args
}

func appendWorkItemsAccessFilters(conditions *[]string, args *[]any, argIdx *int, filter catalog.AccessFilter) {
	if filter.AllowedContentIDs != nil {
		if len(filter.AllowedContentIDs) == 0 {
			*conditions = append(*conditions, "FALSE")
		} else {
			*conditions = append(*conditions, fmt.Sprintf("lwi.content_id = ANY($%d)", *argIdx))
			*args = append(*args, filter.AllowedContentIDs)
			*argIdx = *argIdx + 1
		}
	}
	if filter.AllowedLibraryIDs != nil {
		if len(filter.AllowedLibraryIDs) == 0 {
			*conditions = append(*conditions, "FALSE")
		} else {
			*conditions = append(*conditions, fmt.Sprintf(`
					EXISTS (
					SELECT 1 FROM media_item_libraries mil_allowed
					WHERE mil_allowed.content_id = lwi.content_id
					  AND mil_allowed.media_folder_id = ANY($%d)
					)`, *argIdx))
			*args = append(*args, filter.AllowedLibraryIDs)
			*argIdx = *argIdx + 1
		}
	} else {
		*conditions = append(*conditions, catalog.InSomeLibraryWhere("lwi.content_id"))
		if len(filter.DisabledLibraryIDs) > 0 {
			*conditions = append(*conditions, fmt.Sprintf(`
				NOT EXISTS (
					SELECT 1 FROM media_item_libraries mil_disabled
					WHERE mil_disabled.content_id = lwi.content_id
					  AND mil_disabled.media_folder_id = ANY($%d)
				)`, *argIdx))
			*args = append(*args, filter.DisabledLibraryIDs)
			*argIdx = *argIdx + 1
		}
	}
	catalog.ApplySectionAccessFilter("mi", catalog.AccessFilter{MaturityLimits: filter.MaturityLimits}, conditions, args, argIdx)
}

func (r *Repository) ListFiles(ctx context.Context, contentID string, filter catalog.AccessFilter) ([]WorkFile, error) {
	if r == nil || r.pool == nil {
		return nil, fmt.Errorf("literary works repository requires a database pool")
	}
	rows, err := r.pool.Query(ctx, `
			SELECT id, media_folder_id, shared_library_ids, file_path, COALESCE(file_size, 0),
				COALESCE(duration, 0)::double precision, COALESCE(resolution, '')
			FROM media_files
			WHERE content_id = $1 AND missing_since IS NULL
			ORDER BY file_path ASC
	`, contentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var files []WorkFile
	for rows.Next() {
		var file WorkFile
		var shared []int
		if err := rows.Scan(&file.FileID, &file.MediaFolderID, &shared, &file.FilePath, &file.Size, &file.DurationSeconds, &file.Resolution); err != nil {
			return nil, err
		}
		if !catalog.FileAllowedByAccess(&models.MediaFile{
			MediaFolderID:    file.MediaFolderID,
			SharedLibraryIDs: shared,
			Resolution:       file.Resolution,
		}, filter) {
			continue
		}
		files = append(files, file)
	}
	return files, rows.Err()
}

func (r *Repository) GetProgress(ctx context.Context, contentID, formatType string, filter catalog.AccessFilter) (*ProgressResponse, error) {
	if r == nil || r.pool == nil {
		return nil, fmt.Errorf("literary works repository requires a database pool")
	}
	if filter.UserID == 0 || strings.TrimSpace(filter.ProfileID) == "" {
		return nil, nil
	}
	switch formatType {
	case FormatEbook:
		return r.getEbookProgress(ctx, contentID, filter)
	case FormatAudiobook:
		return r.getAudiobookProgress(ctx, contentID, filter)
	default:
		return nil, nil
	}
}

func (r *Repository) getEbookProgress(ctx context.Context, contentID string, filter catalog.AccessFilter) (*ProgressResponse, error) {
	var progress float64
	var updatedAt time.Time
	err := r.pool.QueryRow(ctx, `
		SELECT progress, updated_at
		FROM ebook_reader_progress
		WHERE user_id = $1 AND profile_id = $2 AND content_id = $3
	`, filter.UserID, filter.ProfileID, contentID).Scan(&progress, &updatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &ProgressResponse{
		Kind:      "reading",
		Progress:  &progress,
		UpdatedAt: updatedAt.UTC().Format(time.RFC3339),
	}, nil
}

func (r *Repository) getAudiobookProgress(ctx context.Context, contentID string, filter catalog.AccessFilter) (*ProgressResponse, error) {
	var positionSeconds, durationSeconds float64
	var updatedAt time.Time
	err := r.pool.QueryRow(ctx, `
		SELECT position_seconds, duration_seconds, updated_at
		FROM user_watch_progress
		WHERE user_id = $1 AND profile_id = $2 AND media_item_id = $3
	`, filter.UserID, filter.ProfileID, contentID).Scan(&positionSeconds, &durationSeconds, &updatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &ProgressResponse{
		Kind:            "listening",
		PositionSeconds: &positionSeconds,
		DurationSeconds: &durationSeconds,
		UpdatedAt:       updatedAt.UTC().Format(time.RFC3339),
	}, nil
}

func (r *Repository) LinkItems(ctx context.Context, workID string, items []LinkItemParams) error {
	if r == nil || r.pool == nil {
		return fmt.Errorf("literary works repository requires a database pool")
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	for _, item := range items {
		if item.Confidence == 0 {
			item.Confidence = 1
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO literary_work_items (work_id, content_id, format_type, link_source, confidence, confirmed_at)
			VALUES ($1,$2,$3,$4,$5, CASE WHEN $4 = 'manual' THEN NOW() ELSE NULL END)
			ON CONFLICT (content_id) DO UPDATE SET
				work_id = EXCLUDED.work_id,
				format_type = EXCLUDED.format_type,
				link_source = EXCLUDED.link_source,
				confidence = EXCLUDED.confidence,
				confirmed_at = EXCLUDED.confirmed_at,
				ignored_at = NULL,
				updated_at = NOW()
		`, workID, item.ContentID, item.FormatType, item.LinkSource, item.Confidence)
		if err != nil {
			return fmt.Errorf("linking %s to work %s: %w", item.ContentID, workID, err)
		}
	}
	return tx.Commit(ctx)
}

func (r *Repository) UnlinkItem(ctx context.Context, workID, contentID string) error {
	if r == nil || r.pool == nil {
		return fmt.Errorf("literary works repository requires a database pool")
	}
	_, err := r.pool.Exec(ctx, `
		DELETE FROM literary_work_items
		WHERE work_id = $1 AND content_id = $2
	`, workID, contentID)
	return err
}

// autoLinkItems adds editions without overriding manual links or ignored pairs.
// The first two items are the source and chosen match; both must belong to the
// selected work, and be in a library, before adding the remaining candidates.
// An edition that left every library since it was selected is not linked.
func (r *Repository) autoLinkItems(ctx context.Context, workID string, items []LinkItemParams) (bool, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Serialize automatic additions to this work so each ignored-pair check
	// sees the editions accepted by earlier events and earlier loop iterations.
	if _, err := tx.Exec(ctx, `SELECT work_id FROM literary_works WHERE work_id=$1 FOR UPDATE`, workID); err != nil {
		return false, err
	}
	linked := false
	for i, item := range items {
		tag, err := tx.Exec(ctx, `
			INSERT INTO literary_work_items (work_id, content_id, format_type, link_source, confidence)
			SELECT $1, $2, $3, $4, $5
			WHERE NOT EXISTS (
				SELECT 1 FROM literary_work_match_decisions d
				JOIN literary_work_items wi ON wi.work_id=$1
				WHERE d.decision='ignored' AND (
					(d.source_content_id=$2 AND d.target_content_id=wi.content_id)
					OR (d.target_content_id=$2 AND d.source_content_id=wi.content_id)
				)
			)
			AND `+catalog.InSomeLibraryWhere("$2::text")+`
			ON CONFLICT (content_id) DO NOTHING
		`, workID, item.ContentID, item.FormatType, item.LinkSource, item.Confidence)
		if err != nil {
			return false, fmt.Errorf("auto-linking %s to work %s: %w", item.ContentID, workID, err)
		}
		if tag.RowsAffected() > 0 {
			linked = true
		} else if i < 2 {
			var belongs bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM literary_work_items WHERE work_id=$1 AND content_id=$2) AND `+catalog.InSomeLibraryWhere("$2::text"), workID, item.ContentID).Scan(&belongs); err != nil {
				return false, err
			}
			if !belongs {
				return false, nil
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return linked, nil
}

func (r *Repository) RecordDecision(ctx context.Context, sourceContentID, targetContentID, decision string, userID int) error {
	if r == nil || r.pool == nil {
		return fmt.Errorf("literary works repository requires a database pool")
	}
	_, err := r.pool.Exec(ctx, `
		INSERT INTO literary_work_match_decisions (source_content_id, target_content_id, decision, created_by)
		VALUES ($1, $2, $3, NULLIF($4, 0))
		ON CONFLICT (source_content_id, target_content_id) DO UPDATE SET
			decision = EXCLUDED.decision,
			created_by = EXCLUDED.created_by,
			updated_at = NOW()
	`, sourceContentID, targetContentID, decision, userID)
	return err
}

func (r *Repository) GetSummaryForContentID(ctx context.Context, contentID string, filter catalog.AccessFilter) (*catalog.WorkSummary, error) {
	if r == nil || r.pool == nil {
		return nil, fmt.Errorf("literary works repository requires a database pool")
	}
	var summary catalog.WorkSummary
	err := r.pool.QueryRow(ctx, `
		SELECT lw.work_id, lw.canonical_title
		FROM literary_work_items anchor
		JOIN literary_works lw ON lw.work_id = anchor.work_id
		WHERE anchor.content_id = $1
	`, contentID).Scan(&summary.WorkID, &summary.Title)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	where, args := workItemsAccessWhere(summary.WorkID, filter)
	rows, err := r.pool.Query(ctx, `
		SELECT lwi.format_type, lwi.content_id, COALESCE(MIN(mil.media_folder_id), 0)::int
		FROM literary_work_items lwi
		JOIN media_items mi ON mi.content_id = lwi.content_id
		LEFT JOIN media_item_libraries mil ON mil.content_id = lwi.content_id
		WHERE `+where+`
		GROUP BY lwi.format_type, lwi.content_id
		ORDER BY lwi.format_type, lwi.content_id
	`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var format catalog.WorkFormatSummary
		if err := rows.Scan(&format.Type, &format.ContentID, &format.LibraryID); err != nil {
			return nil, err
		}
		summary.Formats = append(summary.Formats, format)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(summary.Formats) == 0 {
		return nil, nil
	}
	return &summary, nil
}

func (r *Repository) ListSummariesForContentIDs(ctx context.Context, contentIDs []string, filter catalog.AccessFilter) (map[string]*catalog.WorkSummary, error) {
	summariesByContentID := make(map[string]*catalog.WorkSummary, len(contentIDs))
	if r == nil || r.pool == nil || len(contentIDs) == 0 {
		return summariesByContentID, nil
	}

	rows, err := r.pool.Query(ctx, `
		SELECT anchor.content_id, lw.work_id, lw.canonical_title
		FROM literary_work_items anchor
		JOIN literary_works lw ON lw.work_id = anchor.work_id
		WHERE anchor.content_id = ANY($1)
	`, contentIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	anchorWorkIDs := make(map[string]string, len(contentIDs))
	summariesByWorkID := map[string]*catalog.WorkSummary{}
	for rows.Next() {
		var contentID, workID, title string
		if err := rows.Scan(&contentID, &workID, &title); err != nil {
			return nil, err
		}
		anchorWorkIDs[contentID] = workID
		if _, ok := summariesByWorkID[workID]; !ok {
			summariesByWorkID[workID] = &catalog.WorkSummary{
				WorkID: workID,
				Title:  title,
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(summariesByWorkID) == 0 {
		return summariesByContentID, nil
	}

	workIDs := make([]string, 0, len(summariesByWorkID))
	for workID := range summariesByWorkID {
		workIDs = append(workIDs, workID)
	}
	where, args := workItemsAccessWhereForWorkIDs(workIDs, filter)
	rows, err = r.pool.Query(ctx, `
		SELECT lwi.work_id, lwi.format_type, lwi.content_id, COALESCE(MIN(mil.media_folder_id), 0)::int
		FROM literary_work_items lwi
		JOIN media_items mi ON mi.content_id = lwi.content_id
		LEFT JOIN media_item_libraries mil ON mil.content_id = lwi.content_id
		WHERE `+where+`
		GROUP BY lwi.work_id, lwi.format_type, lwi.content_id
		ORDER BY lwi.work_id, lwi.format_type, lwi.content_id
	`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var workID string
		var format catalog.WorkFormatSummary
		if err := rows.Scan(&workID, &format.Type, &format.ContentID, &format.LibraryID); err != nil {
			return nil, err
		}
		if summary := summariesByWorkID[workID]; summary != nil {
			summary.Formats = append(summary.Formats, format)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	for contentID, workID := range anchorWorkIDs {
		summary := summariesByWorkID[workID]
		if summary == nil || len(summary.Formats) == 0 {
			continue
		}
		summariesByContentID[contentID] = summary
	}
	return summariesByContentID, nil
}

func scanWork(row pgx.Row) (*Work, error) {
	var w Work
	if err := row.Scan(
		&w.WorkID,
		&w.CanonicalTitle,
		&w.SortTitle,
		&w.NormalizedTitle,
		&w.PrimaryAuthorKey,
		&w.PrimaryCoverContentID,
		&w.Description,
		&w.PublishedDate,
		&w.Publisher,
		&w.Genres,
		&w.CreatedAt,
		&w.UpdatedAt,
	); err != nil {
		return nil, err
	}
	return &w, nil
}

func scanMatchItem(row pgx.Row) (MatchItemWithWork, error) {
	var item MatchItemWithWork
	var providerIDs, workIDs []byte
	if err := row.Scan(
		&item.ContentID,
		&item.Type,
		&item.Title,
		&item.Year,
		&item.Publisher,
		&item.Authors,
		&item.Narrators,
		&item.SeriesName,
		&item.SeriesIndex,
		&providerIDs,
		&workIDs,
		&item.WorkID,
	); err != nil {
		return MatchItemWithWork{}, err
	}
	item.ExternalIDs = map[string]string{}
	if len(providerIDs) > 0 {
		if err := json.Unmarshal(providerIDs, &item.ExternalIDs); err != nil {
			return MatchItemWithWork{}, err
		}
	}
	item.WorkIDs = map[string]WorkID{}
	if len(workIDs) > 0 {
		if err := json.Unmarshal(workIDs, &item.WorkIDs); err != nil {
			return MatchItemWithWork{}, err
		}
	}
	return item, nil
}
