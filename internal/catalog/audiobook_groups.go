package catalog

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
)

// AudiobookGroupBy enumerates the supported audiobook grouping axes.
type AudiobookGroupBy string

const (
	AudiobookGroupByAuthor   AudiobookGroupBy = "author"
	AudiobookGroupByNarrator AudiobookGroupBy = "narrator"
	AudiobookGroupBySeries   AudiobookGroupBy = "series"
)

const (
	audiobookGroupSortCount    = "count"
	audiobookGroupSortDuration = "duration"
)

// ParseAudiobookGroupBy validates a group_by request parameter.
func ParseAudiobookGroupBy(raw string) (AudiobookGroupBy, bool) {
	switch AudiobookGroupBy(strings.ToLower(strings.TrimSpace(raw))) {
	case AudiobookGroupByAuthor:
		return AudiobookGroupByAuthor, true
	case AudiobookGroupByNarrator:
		return AudiobookGroupByNarrator, true
	case AudiobookGroupBySeries:
		return AudiobookGroupBySeries, true
	default:
		return "", false
	}
}

// AudiobookGroupsQuery controls the grouped browse lookup of a library's books.
// The audiobook in these names predates books that also have ebooks.
type AudiobookGroupsQuery struct {
	LibraryID    int
	GroupBy      AudiobookGroupBy
	SearchPrefix string
	// Format keeps to books with an edition in it, audiobook or ebook, as the media
	// scope of that name does; "" groups every book.
	Format       string
	IncludeTotal bool
	// Sort is one of "name" (default), "count", "duration".
	Sort         string
	Limit        int
	Offset       int
	CursorPaging bool
	After        *AudiobookGroupCursor
}

// AudiobookGroupCursor is a live aggregate tuple. GroupKey is the exact SQL
// LOWER(BTRIM) identity, not a display name normalized in Go.
type AudiobookGroupCursor struct {
	GroupKey string `json:"group_key"`
	Value    int64  `json:"value"`
}

// AudiobookGroupsResult is the paged grouped browse response before API image
// URL resolution.
type AudiobookGroupsResult struct {
	Groups     []AudiobookGroup
	Next       *AudiobookGroupCursor
	Total      int
	HasMore    bool
	TotalExact bool
}

// AudiobookGroup is one grouped browse row: an author, narrator, or series
// with aggregate stats over the books visible to the viewer.
type AudiobookGroup struct {
	Name                 string
	GroupKey             string
	ItemCount            int
	TotalDurationSeconds int64
	InProgressCount      int
	FinishedCount        int
	// PosterPaths holds up to four raw poster paths for cover stacks; the
	// API layer presigns them.
	PosterPaths []string
}

type audiobookGroupsSQLPlan struct {
	SQL          string
	CountSQL     string
	CountArgs    []any
	Args         []any
	Limit        int
	FetchLimit   int
	Offset       int
	IncludeTotal bool
}

// audiobookGroupsPageCap bounds externally-requested pages.
const audiobookGroupsPageCap = 500

// ListAudiobookGroups returns grouped browse rows for a books library.
// Groups are aggregated per person name (authors/narrators) or per series
// name, matching the case-insensitive semantics of the corresponding catalog
// filters, so a group name can be fed straight back into an author/narrator/
// series filter rule. Progress counts are scoped to the requesting profile via
// filter.UserID / filter.ProfileID.
func ListAudiobookGroups(ctx context.Context, pool *pgxpool.Pool, q AudiobookGroupsQuery, filter AccessFilter) (AudiobookGroupsResult, error) {
	return listAudiobookGroupsWithLimit(ctx, pool, q, filter, audiobookGroupsPageCap)
}

func listAudiobookGroupsWithLimit(ctx context.Context, pool *pgxpool.Pool, q AudiobookGroupsQuery, filter AccessFilter, maxLimit int) (AudiobookGroupsResult, error) {
	if pool == nil {
		return AudiobookGroupsResult{}, fmt.Errorf("audiobook groups: no database pool")
	}
	if !q.CursorPaging {
		return listAudiobookGroupsLive(ctx, pool, q, filter, maxLimit)
	}
	// Everything a page is made of comes from one snapshot: which source answers
	// it, its groups, and their total.
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return AudiobookGroupsResult{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	result, served, err := listAudiobookGroupsFromStats(ctx, tx, q, filter, maxLimit)
	if err == nil && !served {
		result, err = listAudiobookGroupsLive(ctx, tx, q, filter, maxLimit)
	}
	if err != nil {
		return AudiobookGroupsResult{}, err
	}
	return result, tx.Commit(ctx)
}

func listAudiobookGroupsLive(ctx context.Context, db audiobookGroupsQuerier, q AudiobookGroupsQuery, filter AccessFilter, maxLimit int) (AudiobookGroupsResult, error) {
	plan, err := buildAudiobookGroupsSQLWithLimit(q, filter, maxLimit)
	if err != nil {
		return AudiobookGroupsResult{}, err
	}
	return runAudiobookGroupsPlan(ctx, db, q, plan)
}

// audiobookGroupsQuerier is a pool or a transaction.
type audiobookGroupsQuerier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

// runAudiobookGroupsPlan runs a page query of either source, live or
// precomputed; both select the same columns.
func runAudiobookGroupsPlan(ctx context.Context, db audiobookGroupsQuerier, q AudiobookGroupsQuery, plan audiobookGroupsSQLPlan) (AudiobookGroupsResult, error) {
	if plan.SQL == "" {
		return AudiobookGroupsResult{Groups: []AudiobookGroup{}, TotalExact: plan.IncludeTotal}, nil
	}

	rows, err := db.Query(ctx, plan.SQL, plan.Args...)
	if err != nil {
		return AudiobookGroupsResult{}, fmt.Errorf("querying audiobook groups: %w", err)
	}
	defer rows.Close()

	total := 0
	groups := make([]AudiobookGroup, 0, plan.Limit)
	for rows.Next() {
		var g AudiobookGroup
		var posterPaths []string
		dest := []any{&g.Name, &g.ItemCount, &g.TotalDurationSeconds, &g.InProgressCount, &g.FinishedCount, &posterPaths}
		if plan.IncludeTotal {
			dest = append(dest, &total)
		}
		if q.CursorPaging {
			dest = append(dest, &g.GroupKey)
		}
		if err := rows.Scan(dest...); err != nil {
			return AudiobookGroupsResult{}, fmt.Errorf("scanning audiobook group: %w", err)
		}

		if posterPaths == nil {
			posterPaths = []string{}
		}
		g.PosterPaths = posterPaths
		groups = append(groups, g)
	}
	if err := rows.Err(); err != nil {
		return AudiobookGroupsResult{}, fmt.Errorf("iterating audiobook groups: %w", err)
	}

	rows.Close()
	if q.CursorPaging && plan.IncludeTotal && len(groups) == 0 {
		if err := db.QueryRow(ctx, plan.CountSQL, plan.CountArgs...).Scan(&total); err != nil {
			return AudiobookGroupsResult{}, fmt.Errorf("counting empty audiobook group page: %w", err)
		}
	}
	hasMore := false
	var next *AudiobookGroupCursor
	if q.CursorPaging {
		hasMore = len(groups) > plan.Limit
		if hasMore {
			groups = groups[:plan.Limit]
			last := groups[len(groups)-1]
			next = &AudiobookGroupCursor{GroupKey: last.GroupKey}
			switch strings.ToLower(strings.TrimSpace(q.Sort)) {
			case audiobookGroupSortCount:
				next.Value = int64(last.ItemCount)
			case audiobookGroupSortDuration:
				next.Value = last.TotalDurationSeconds
			}
		}
		if !plan.IncludeTotal {
			total = len(groups)
			if hasMore {
				total++
			}
		}
	} else if plan.IncludeTotal {
		hasMore = plan.Offset+len(groups) < total
	} else if len(groups) > plan.Limit {
		hasMore = true
		groups = groups[:plan.Limit]
		total = plan.Offset + len(groups) + 1
	} else {
		total = plan.Offset + len(groups)
	}

	return AudiobookGroupsResult{
		Groups:     groups,
		Next:       next,
		Total:      total,
		HasMore:    hasMore,
		TotalExact: plan.IncludeTotal,
	}, nil
}

// audiobookGroupItemTypes are the item types that q groups: works, and the
// audiobooks and ebooks that belong to none.
func audiobookGroupItemTypes(q AudiobookGroupsQuery) []string {
	return MediaScopeItemTypes(cmp.Or(q.Format, bookItemType))
}

// appendAudiobookGroupAccess applies the viewer's access, and q's format, to the
// books mi of a query joined to their memberships in q's library.
func appendAudiobookGroupAccess(q AudiobookGroupsQuery, filter AccessFilter, conditions *[]string, args *[]any, argIdx *int) {
	read, viewer := ItemRead{Listed: true, OnePerBook: true, Types: audiobookGroupItemTypes(q)}.inLibrary(q.LibraryID, filter)
	ApplyItemAccess("mi", read, viewer, conditions, args, argIdx)
}

func buildAudiobookGroupsSQLWithLimit(q AudiobookGroupsQuery, filter AccessFilter, maxLimit int) (audiobookGroupsSQLPlan, error) {
	if q.LibraryID <= 0 {
		return audiobookGroupsSQLPlan{}, fmt.Errorf("audiobook groups: library id is required")
	}

	limit, fetchLimit, offset := audiobookGroupsPageSize(q, maxLimit)

	args := []any{q.LibraryID, audiobookGroupItemTypes(q)}
	argIdx := 3

	conditions := []string{
		"mi.type = ANY($2)",
		"mil.media_folder_id = $1",
		MangaChapterExclusionWhere("mi"),
	}
	// As in a list, a library the viewer may not use has nothing for them, also when
	// one of its books has an edition in a library that they may use.
	if _, none := filter.LibraryScope([]int{q.LibraryID}); none {
		return audiobookGroupsSQLPlan{
			Limit:        limit,
			FetchLimit:   fetchLimit,
			Offset:       offset,
			IncludeTotal: q.IncludeTotal,
		}, nil
	}
	appendAudiobookGroupAccess(q, filter, &conditions, &args, &argIdx)

	// nameColumn is the raw group name. Its LOWER(BTRIM) form is the group
	// identity that cursors and the author/narrator/series filters round-trip.
	var joinClause, nameColumn, memberColumns, posterOrder string
	switch q.GroupBy {
	case AudiobookGroupByAuthor, AudiobookGroupByNarrator:
		kind := models.PersonKindAuthor
		if q.GroupBy == AudiobookGroupByNarrator {
			kind = models.PersonKindNarrator
		}
		joinClause = fmt.Sprintf(`JOIN item_people ip ON ip.content_id = b.content_id AND ip.kind = $%d
			JOIN people p ON p.id = ip.person_id`, argIdx)
		args = append(args, int(kind))
		argIdx++
		nameColumn = "p.name"
		posterOrder = "m.sort_title, m.content_id"
	case AudiobookGroupBySeries:
		joinClause = "JOIN " + bookSeriesSQL("", true) + " s ON s.content_id = b.content_id"
		nameColumn = "s.series_name"
		memberColumns = ",\n\t\t\t\ts.series_index"
		posterOrder = "m.series_index NULLS LAST, m.sort_title, m.content_id"
	default:
		return audiobookGroupsSQLPlan{}, fmt.Errorf("audiobook groups: unsupported group_by %q", q.GroupBy)
	}
	groupExpr := "LOWER(BTRIM(" + nameColumn + "))"
	// Two credits of a book can be people whose names differ in case only.
	memberName, memberGroups := "BTRIM("+nameColumn+")", ""
	if q.GroupBy != AudiobookGroupBySeries {
		memberName = "MIN(" + memberName + ")"
		memberGroups = "GROUP BY 1, b.content_id, b.has_poster, b.sort_title"
	}

	memberWhereClause := ""
	if search := audiobookGroupSearchPattern(q.SearchPrefix); search != "" {
		memberWhereClause = fmt.Sprintf(`WHERE %s LIKE $%d ESCAPE '\'`, groupExpr, argIdx)
		args = append(args, search)
		argIdx++
	}

	byLength := false
	var orderClause string
	switch strings.ToLower(strings.TrimSpace(q.Sort)) {
	case "", "name":
		orderClause = "LOWER(name)"
	case audiobookGroupSortCount:
		orderClause = "item_count DESC, LOWER(name)"
	case audiobookGroupSortDuration:
		byLength = true
		orderClause = "total_duration_seconds DESC, LOWER(name)"
	default:
		return audiobookGroupsSQLPlan{}, fmt.Errorf("audiobook groups: unsupported sort %q", q.Sort)
	}

	// CountSQL reads only the members, so it takes only the arguments so far.
	countArgs := append([]any(nil), args...)

	// Only the sort by length needs the length of every book. For the others,
	// those of the page's books are enough.
	var everyLength, pageLengths, groupLength, groupLengthJoin string
	if byLength {
		everyLength = ",\n\t\tlengths AS (" + audiobookGroupLengthsSQL("members", q.LibraryID, filter, &args, &argIdx) + ")"
		groupLength = ",\n\t\t\t\tCOALESCE(SUM(lengths.duration_seconds), 0)::bigint AS total_duration_seconds"
		groupLengthJoin = "LEFT JOIN lengths USING (content_id)"
	} else {
		pageLengths = ",\n\t\tlengths AS (" + audiobookGroupLengthsSQL("page_books", q.LibraryID, filter, &args, &argIdx) + ")"
	}
	progress := audiobookGroupProgressSQL(filter, &args, &argIdx)
	covers := audiobookGroupCoversSQL("ps.cover_ids", filter, &args, &argIdx)

	seekClause := ""
	if q.CursorPaging {
		var seek string
		orderClause, seek = audiobookGroupSeek(q, &args, &argIdx)
		if seek != "" {
			seekClause = "WHERE " + seek
		}
	}
	totalSelect := ""
	totalColumn := ""
	if q.IncludeTotal {
		totalSelect = ", COUNT(*) OVER ()::int AS total_groups"
		totalColumn = ", pg.total_groups"
	}

	pageClause := fmt.Sprintf("LIMIT $%d OFFSET $%d", argIdx, argIdx+1)
	pageArgs := []any{fetchLimit, offset}
	keyColumn := ""
	if q.CursorPaging {
		pageClause = fmt.Sprintf("LIMIT $%d", argIdx)
		pageArgs = []any{fetchLimit}
		keyColumn = ", pg.group_key"
	}

	// members holds one row per (book, group) pair. The groups, and the
	// lengths, progress and cover stack of the page's groups, all read it, so
	// the group identity is computed once instead of once per page row.
	members := fmt.Sprintf(`
		WITH books AS (
			SELECT
				mi.content_id,
				NULLIF(mi.poster_path, '') IS NOT NULL AS has_poster,
				COALESCE(NULLIF(mi.sort_title, ''), mi.title) AS sort_title
			FROM media_items mi
			JOIN media_item_libraries mil ON mil.content_id = mi.content_id
			WHERE %s
		),
		members AS MATERIALIZED (
			SELECT
				%s AS group_key,
				%s AS name,
				b.content_id,
				b.has_poster,
				b.sort_title%s
			FROM books b
			%s
			%s
			%s
		)`, strings.Join(conditions, " AND "), groupExpr, memberName, memberColumns, joinClause, memberWhereClause, memberGroups)
	hasPoster := "m.has_poster"
	if filter.NarrowsCatalog() {
		// The book's own cover is its source edition's. Another edition can have one.
		hasPoster = "m.has_poster OR " + anyPosterSQL("m.content_id")
	}
	countSQL := members + " SELECT COUNT(DISTINCT group_key)::int FROM members"
	// No sort reads progress, so progress is counted for the page's groups
	// only. lengths and viewer_progress have at most one row per book, so the
	// joins cannot change a group's counts. Every page group has member rows
	// (names are NOT NULL), so page_stats has a row for each.
	query := members + fmt.Sprintf(`%s,
		grouped AS (
			SELECT
				group_key,
				MIN(name) AS name,
				COUNT(*)::int AS item_count%s
			FROM members
			%s
			GROUP BY group_key
		),
		counted_groups AS (SELECT grouped.*%s FROM grouped),
		paged_groups AS MATERIALIZED (
			SELECT *
			FROM counted_groups
			%s
			ORDER BY %s
			%s
		),
		page_books AS MATERIALIZED (
			SELECT DISTINCT content_id FROM members WHERE group_key IN (SELECT group_key FROM paged_groups)
		)%s,
		viewer_progress AS MATERIALIZED (%s),
		page_stats AS (
			SELECT
				m.group_key,
				COALESCE(SUM(lengths.duration_seconds), 0)::bigint AS total_duration_seconds,
				COUNT(*) FILTER (WHERE NOT vp.completed)::int AS in_progress_count,
				COUNT(*) FILTER (WHERE vp.completed)::int AS finished_count,
				(array_agg(m.content_id ORDER BY %s) FILTER (WHERE %s))[1:8] AS cover_ids
			FROM members m
			LEFT JOIN lengths ON lengths.content_id = m.content_id
			LEFT JOIN viewer_progress vp ON vp.content_id = m.content_id
			WHERE m.group_key IN (SELECT group_key FROM paged_groups)
			GROUP BY m.group_key
		)
		SELECT
			pg.name,
			pg.item_count,
			ps.total_duration_seconds,
			ps.in_progress_count,
			ps.finished_count,
			COALESCE(covers.poster_paths, '{}'::text[]) AS poster_paths%s%s
		FROM paged_groups pg
		JOIN page_stats ps USING (group_key)
		%s
		ORDER BY %s`,
		everyLength, groupLength, groupLengthJoin, totalSelect, seekClause, orderClause, pageClause,
		pageLengths, progress, posterOrder, hasPoster, totalColumn, keyColumn, covers, orderClause,
	)
	args = append(args, pageArgs...)

	return audiobookGroupsSQLPlan{
		SQL:          query,
		CountSQL:     countSQL,
		CountArgs:    countArgs,
		Args:         args,
		Limit:        limit,
		FetchLimit:   fetchLimit,
		Offset:       offset,
		IncludeTotal: q.IncludeTotal,
	}, nil
}

// audiobookGroupLengthsSQL selects the length of each of the books, a relation
// with content_id: that of the longest of its audiobooks the viewer sees in the
// library. An audiobook without a book stands for itself.
func audiobookGroupLengthsSQL(books string, libraryID int, filter AccessFilter, args *[]any, argIdx *int) string {
	_, inLibrary := ItemRead{}.inLibrary(libraryID, filter)
	return fmt.Sprintf(`
			SELECT edition.content_id, MAX(afs.duration_seconds) AS duration_seconds
			FROM (
				SELECT book.content_id, book.content_id AS edition_id
				FROM %[1]s book
				UNION ALL
				SELECT be.work_content_id, be.edition_content_id
				FROM %[1]s book
				JOIN book_editions be ON be.work_content_id = book.content_id
				LEFT JOIN media_items edition ON edition.content_id = be.edition_content_id
				WHERE %[2]s
			) edition
			JOIN audiobook_item_file_stats afs
			  ON afs.media_folder_id = $1 AND afs.content_id = edition.edition_id
			GROUP BY 1
		`, books, editionConditions(inLibrary, true, args, argIdx))
}

// audiobookGroupProgressSQL selects those of page_books the viewer started or
// finished, each with whether it is finished. A book is finished when one of its
// editions is, and started when one that the viewer may see is. An audiobook or
// ebook without a book stands for itself.
func audiobookGroupProgressSQL(filter AccessFilter, args *[]any, argIdx *int) string {
	userArg, profileArg := *argIdx, *argIdx+1
	*args = append(*args, filter.UserID, filter.ProfileID)
	*argIdx += 2
	return fmt.Sprintf(`
			SELECT edition.content_id, bool_or(used.completed) AS completed
			FROM (
				SELECT book.content_id, book.content_id AS edition_id, TRUE AS visible
				FROM page_books book
				UNION ALL
				SELECT be.work_content_id, be.edition_content_id, %[1]s
				FROM page_books book
				JOIN book_editions be ON be.work_content_id = book.content_id
				LEFT JOIN media_items edition ON edition.content_id = be.edition_content_id
			) edition
			JOIN (
				SELECT uwp.media_item_id AS edition_id, uwp.completed
				FROM user_watch_progress uwp
				WHERE uwp.user_id = $%[2]d AND uwp.profile_id = $%[3]d
				UNION ALL
				SELECT erp.content_id, erp.progress >= %[4]s
				FROM ebook_reader_progress erp
				WHERE erp.user_id = $%[2]d AND erp.profile_id = $%[3]d AND erp.progress > 0
				  AND %[5]s
			) used USING (edition_id)
			WHERE used.completed OR edition.visible
			GROUP BY 1
		`, editionConditions(filter, false, args, argIdx), userArg, profileArg,
		EbookFinishedProgressThresholdSQL, notHiddenProgressSQL("erp", "content_id"))
}

// audiobookGroupCoversSQL joins the cover stack of each group: the posters, as
// the viewer may see them, of the first four of the books ids that have one.
// ids holds eight, to leave room for books without.
func audiobookGroupCoversSQL(ids string, filter AccessFilter, args *[]any, argIdx *int) string {
	return `CROSS JOIN LATERAL (
			SELECT (array_agg(c.poster_path ORDER BY c.ord) FILTER (WHERE NULLIF(c.poster_path, '') IS NOT NULL))[1:4] AS poster_paths
			FROM (
				SELECT ` + shownPosterSQL("mi", filter, args, argIdx) + ` AS poster_path, m.ord
				FROM unnest(` + ids + `) WITH ORDINALITY AS m(content_id, ord)
				JOIN media_items mi ON mi.content_id = m.content_id
			) c
		) covers`
}

// audiobookGroupsPageSize returns the page size, the rows to fetch for it
// (one more when the next page's existence is read from the fetch), and the
// offset.
func audiobookGroupsPageSize(q AudiobookGroupsQuery, maxLimit int) (limit, fetchLimit, offset int) {
	limit = q.Limit
	if limit <= 0 {
		limit = 200
	}
	if maxLimit <= 0 {
		maxLimit = audiobookGroupsPageCap
	}
	limit = min(limit, maxLimit)
	fetchLimit = limit
	if !q.IncludeTotal || q.CursorPaging {
		fetchLimit++
	}
	return limit, fetchLimit, max(q.Offset, 0)
}

// audiobookGroupSeek returns the cursor order of q's sort, over a relation
// with group_key and the sorted aggregate column, and, after a cursor, the
// condition that resumes past it. The caller has validated the sort.
func audiobookGroupSeek(q AudiobookGroupsQuery, args *[]any, argIdx *int) (order, seek string) {
	sortColumn := ""
	switch strings.ToLower(strings.TrimSpace(q.Sort)) {
	case audiobookGroupSortCount:
		sortColumn = "item_count"
	case audiobookGroupSortDuration:
		sortColumn = "total_duration_seconds"
	}
	if sortColumn == "" {
		if q.After != nil {
			seek = fmt.Sprintf("group_key > $%d", *argIdx)
			*args = append(*args, q.After.GroupKey)
			*argIdx++
		}
		return "group_key", seek
	}
	if q.After != nil {
		// The leading bound lets an index on (column DESC, group_key) start
		// at the cursor instead of at the top of the list.
		seek = fmt.Sprintf("%[1]s <= $%[2]d AND (%[1]s < $%[2]d OR group_key > $%[3]d)", sortColumn, *argIdx, *argIdx+1)
		*args = append(*args, q.After.Value, q.After.GroupKey)
		*argIdx += 2
	}
	return sortColumn + " DESC, group_key", seek
}

func audiobookGroupSearchPattern(raw string) string {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "" {
		return ""
	}
	replacer := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return replacer.Replace(raw) + "%"
}
