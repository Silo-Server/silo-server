package audiobooks

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/singleflight"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/database/pglock"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

// ABSMediaStore implements abs.MediaStore using silo's catalog.ItemRepository,
// scanner.FileRepository, and a direct pgxpool.Pool for media_folders queries.
type ABSMediaStore struct {
	Items *catalog.ItemRepository
	Files *scanner.FileRepository
	Pool  *pgxpool.Pool

	// countCache memoizes the per-(library, filter, access) COUNT(*) that
	// ListAudiobooks would otherwise recompute on every page. A full client
	// library sync pages through thousands of requests reading the same total;
	// the count only shifts when the library changes, so a short TTL is safe.
	countMu    sync.Mutex
	countCache map[string]absCountEntry

	// filterDataCache memoizes LibraryFilterData per library and access; see
	// absFilterDataTTL.
	filterDataMu     sync.Mutex
	filterDataCache  map[string]absFilterDataEntry
	filterDataFlight singleflight.Group
}

type absCountEntry struct {
	n   int
	exp time.Time
}

// absCountCacheTTL bounds how stale the paginated total may be. During an active
// scan the count can lag by up to this window; clients re-sync, so that is fine.
const absCountCacheTTL = 60 * time.Second

// cachedAudiobookCount returns a memoized COUNT(*) for the given (countSQL, args)
// pair, running the query on a miss/expiry. The key is derived from the fully
// rendered SQL plus its bound args, so it automatically covers every input the
// count WHERE depends on (library, pushed-down filter, and all access
// predicates) — it can't drift as access logic evolves. The DB query runs
// outside the lock so concurrent syncs don't serialize on it.
func (s *ABSMediaStore) cachedAudiobookCount(ctx context.Context, countSQL string, args []any) (int, error) {
	key := countSQL + "\x1f" + fmt.Sprintf("%v", args)
	now := time.Now()
	s.countMu.Lock()
	if e, ok := s.countCache[key]; ok && now.Before(e.exp) {
		s.countMu.Unlock()
		return e.n, nil
	}
	s.countMu.Unlock()

	var n int
	if err := s.Pool.QueryRow(ctx, countSQL, args...).Scan(&n); err != nil {
		return 0, err
	}

	if n == 0 {
		// A library mid-scan reads zero until its first books land; caching
		// that would hide them for the whole TTL.
		return 0, nil
	}
	s.countMu.Lock()
	if s.countCache == nil {
		s.countCache = make(map[string]absCountEntry)
	}
	// Sweep expired entries on write so per-filter keys (e.g. one per author
	// during a sync) don't accumulate for the process lifetime.
	for k, e := range s.countCache {
		if now.After(e.exp) {
			delete(s.countCache, k)
		}
	}
	s.countCache[key] = absCountEntry{n: n, exp: now.Add(absCountCacheTTL)}
	s.countMu.Unlock()
	return n, nil
}

var _ abs.MediaStore = (*ABSMediaStore)(nil)

// GetAudiobookByID returns the media_item with the given content_id, provided
// it is of type 'audiobook'. Returns nil and a wrapped error for any other
// outcome; the caller interprets a nil result as not-found.
func (s *ABSMediaStore) GetAudiobookByID(ctx context.Context, contentID string, access catalog.AccessFilter) (*models.MediaItem, error) {
	items, err := s.Items.GetByIDsWithAccess(ctx, []string{contentID}, access)
	if err != nil {
		return nil, fmt.Errorf("abs_media_store: get audiobook %q: %w", contentID, err)
	}
	if len(items) == 0 {
		return nil, nil
	}
	item := items[0]
	if item == nil || item.Type != "audiobook" {
		return nil, nil
	}
	// Hydrate authors + narrators so the ABS metadata mapper can fill
	// authorName / narratorName on the response.
	s.hydrateListing(ctx, []*models.MediaItem{item}, access, 0)
	return item, nil
}

// GetAudiobooksByIDs batch-fetches audiobooks by content_id, hydrating people
// and series once for the whole set. List/shelf handlers (continue-listening,
// similar, my-progress) previously called GetAudiobookByID per row, issuing a
// handful of queries per item — up to ~500 single fetches on app open. Returns
// a map keyed by content_id; missing or non-audiobook ids are omitted.
func (s *ABSMediaStore) GetAudiobooksByIDs(ctx context.Context, contentIDs []string, access catalog.AccessFilter) (map[string]*models.MediaItem, error) {
	contentIDs, err := s.idsInALibrary(ctx, contentIDs)
	if err != nil {
		return nil, fmt.Errorf("abs_media_store: get audiobooks: %w", err)
	}
	if len(contentIDs) == 0 {
		return map[string]*models.MediaItem{}, nil
	}
	items, err := s.Items.GetByIDsWithAccess(ctx, contentIDs, access)
	if err != nil {
		return nil, fmt.Errorf("abs_media_store: get audiobooks: %w", err)
	}
	books := make([]*models.MediaItem, 0, len(items))
	for _, item := range items {
		if item != nil && item.Type == "audiobook" {
			books = append(books, item)
		}
	}
	if len(books) == 0 {
		return map[string]*models.MediaItem{}, nil
	}
	// Hydrate the whole set in a few queries rather than per item.
	s.hydrateListing(ctx, books, access, 0)
	out := make(map[string]*models.MediaItem, len(books))
	for _, b := range books {
		out[b.ContentID] = b
	}
	return out, nil
}

// idsInALibrary returns the contentIDs that belong to at least one library.
// GetAudiobooksByIDs hydrates listings, and progress keeps the IDs of books in
// no library (held through the file removal grace), which an unrestricted
// viewer's by-ID read would otherwise return. See catalog.InSomeLibraryWhere.
func (s *ABSMediaStore) idsInALibrary(ctx context.Context, contentIDs []string) ([]string, error) {
	if len(contentIDs) == 0 || s.Pool == nil {
		return contentIDs, nil
	}
	rows, err := s.Pool.Query(ctx, `
		SELECT cid FROM unnest($1::text[]) AS cid WHERE `+catalog.InSomeLibraryWhere("cid"), contentIDs)
	if err != nil {
		return nil, fmt.Errorf("load library memberships: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// ListAudiobooks returns a page of media_items with type='audiobook'.
// When libraryID is non-zero, results are filtered to items in that
// media_folder (via the media_item_libraries junction); 0 means all libraries.
// q.Filter and q.Sort are applied in SQL, so a filtered or sorted page never
// loads the rest of the library. limit <= 0 returns every match.
//
// We can't reuse ItemRepository.Search because Search is a text-search
// path that bails out when the query string is empty. We page content_ids
// here via SQL, then load full rows via GetByIDs so the scan logic stays
// in the catalog package.
func (s *ABSMediaStore) ListAudiobooks(ctx context.Context, libraryID int64, limit, offset int, access catalog.AccessFilter, q abs.ItemsQuery) ([]*models.MediaItem, int, error) {
	items, _, total, err := s.listAudiobooks(ctx, libraryID, limit, offset, access, q, false, nil)
	return items, total, err
}

// absStreamBatch is how many books StreamAudiobooks loads and hands on at a
// time.
const absStreamBatch = 1000

// StreamAudiobooks is ListAudiobooks with no limit, handing the books to emit
// in order, absStreamBatch at a time, so a whole-library response never holds
// every hydrated book at once. It returns the total before the first emit
// through onTotal.
func (s *ABSMediaStore) StreamAudiobooks(ctx context.Context, libraryID int64, access catalog.AccessFilter, q abs.ItemsQuery, onTotal func(int) error, emit func([]*models.MediaItem) error) error {
	_, _, _, err := s.listAudiobooks(ctx, libraryID, 0, 0, access, q, false, &absStream{onTotal: onTotal, emit: emit})
	return err
}

// absStream receives a whole-library listing in batches.
type absStream struct {
	onTotal func(int) error
	emit    func([]*models.MediaItem) error
}

// ListAudiobooksCollapsed is ListAudiobooks with each series folded into one
// entry, as ABS collapseseries=1 asks (getCollapseSeriesBooksToExclude): the
// series' matching book with the lowest sequence stands for it, carrying the
// IDs of every matching book in the series. Books without a series pass
// through, and a title sort places the entry by the series name. The folding
// and paging run in SQL, so a page loads only its own entries.
func (s *ABSMediaStore) ListAudiobooksCollapsed(ctx context.Context, libraryID int64, limit, offset int, access catalog.AccessFilter, q abs.ItemsQuery) ([]abs.CollapsedAudiobook, int, error) {
	items, members, total, err := s.listAudiobooks(ctx, libraryID, limit, offset, access, q, true, nil)
	if err != nil {
		return nil, 0, err
	}
	out := make([]abs.CollapsedAudiobook, len(items))
	for i, item := range items {
		out[i] = abs.CollapsedAudiobook{Item: item}
		if m, ok := members[item.ContentID]; ok {
			out[i].Series = &abs.CollapsedSeriesInfo{ID: m.key, Name: m.name, Sequence: m.sequence, NumBooks: m.numBooks, BookIDs: m.books}
		}
	}
	return out, total, nil
}

// collapsedSeries is one folded series on a collapsed page.
type collapsedSeries struct {
	key, name, sequence string
	numBooks            int
	books               []string
}

func (s *ABSMediaStore) listAudiobooks(ctx context.Context, libraryID int64, limit, offset int, access catalog.AccessFilter, q abs.ItemsQuery, collapse bool, stream *absStream) ([]*models.MediaItem, map[string]collapsedSeries, int, error) {
	if s.Pool == nil {
		return nil, nil, 0, errors.New("abs_media_store: no pgx pool")
	}
	if offset < 0 {
		offset = 0
	}

	conditions := []string{"mi.type = 'audiobook'"}
	args := []any{}
	argIdx := 1
	if libraryID != 0 {
		conditions = append(conditions, fmt.Sprintf(`EXISTS (
			SELECT 1 FROM media_item_libraries mil
			WHERE mil.content_id = mi.content_id AND mil.media_folder_id = $%d
		)`, argIdx))
		args = append(args, int(libraryID))
		argIdx++
	}
	appendAudiobookAccessConditions("mi", access, &conditions, &args, &argIdx)
	// scope limits only the library and access; its arguments are a prefix of
	// args, so a query may use it next to where.
	scope := strings.Join(conditions, " AND ")
	viewer := newABSViewer(q.UserID, q.ProfileID)
	appendAudiobookFilterConditions(q, viewer, libraryID, access, &conditions, &args, &argIdx)
	where := strings.Join(conditions, " AND ")

	countSQL := `SELECT COUNT(*) FROM media_items mi WHERE ` + where
	if collapse {
		countSQL = `SELECT COUNT(*) FILTER (WHERE asx.content_id IS NULL) + COUNT(DISTINCT LOWER(asx.series_name))
			FROM media_items mi LEFT JOIN audiobook_series asx ON asx.content_id = mi.content_id WHERE ` + where
	}
	var total int
	var err error
	if q.Filter.Kind == abs.FilterProgress || q.Filter.Kind == abs.FilterFeedOpen || q.Filter.Kind == abs.FilterShareOpen {
		// Progress, open feeds and shares change with every listen or share; a cached
		// total would disagree with the page for up to the cache TTL.
		err = s.Pool.QueryRow(ctx, countSQL, args...).Scan(&total)
	} else {
		total, err = s.cachedAudiobookCount(ctx, countSQL, args)
	}
	if err != nil {
		return nil, nil, 0, fmt.Errorf("abs_media_store: count audiobooks: %w", err)
	}
	if total == 0 {
		return []*models.MediaItem{}, nil, 0, nil
	}

	dataArgs := append([]any(nil), args...)
	argIdx = len(dataArgs) + 1
	join, orderBy := audiobookItemsOrder(q, collapse, libraryID, viewer, access, &dataArgs, &argIdx)
	dataSQL := `SELECT mi.content_id FROM media_items mi` + join + ` WHERE ` + where + ` ORDER BY ` + orderBy
	if collapse {
		// Each series' matching book with the lowest sequence stands for it;
		// sort and page over those and the books in no series.
		dataSQL = `WITH reps AS MATERIALIZED (
				SELECT DISTINCT ON (LOWER(asx.series_name)) mi.content_id
				FROM audiobook_series asx JOIN media_items mi ON mi.content_id = asx.content_id
				WHERE ` + where + `
				ORDER BY LOWER(asx.series_name), asx.series_index ASC NULLS LAST, ` + audiobookTitleKey + `, mi.content_id
			)
			SELECT mi.content_id FROM media_items mi` + collapsedSeriesJoin + join + `
			WHERE ` + where + ` AND (cs_title.content_id IS NULL OR mi.content_id IN (SELECT content_id FROM reps))
			ORDER BY ` + orderBy
	}
	if limit > 0 {
		dataSQL += fmt.Sprintf(` LIMIT $%d OFFSET $%d`, argIdx, argIdx+1)
		dataArgs = append(dataArgs, limit, offset)
	}

	rows, err := s.Pool.Query(ctx, dataSQL, dataArgs...)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("abs_media_store: list audiobooks: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, nil, 0, fmt.Errorf("abs_media_store: list audiobook ids: %w", err)
	}
	if len(ids) == 0 {
		return []*models.MediaItem{}, nil, total, nil
	}

	if stream != nil {
		return nil, nil, total, s.streamListing(ctx, stream, total, ids, access, libraryID)
	}

	ordered, err := s.loadListing(ctx, ids, access, libraryID)
	if err != nil {
		return nil, nil, 0, err
	}
	if !collapse {
		return ordered, nil, total, nil
	}
	members, err := s.collapsedSeriesMembers(ctx, ids, scope, where, args)
	if err != nil {
		return nil, nil, 0, err
	}
	return ordered, members, total, nil
}

// streamListing reports total, then loads and emits ids a batch at a time.
func (s *ABSMediaStore) streamListing(ctx context.Context, stream *absStream, total int, ids []string, access catalog.AccessFilter, libraryID int64) error {
	if err := stream.onTotal(total); err != nil {
		return err
	}
	for start := 0; start < len(ids); start += absStreamBatch {
		batch, err := s.loadListing(ctx, ids[start:min(start+absStreamBatch, len(ids))], access, libraryID)
		if err != nil {
			return err
		}
		if err := stream.emit(batch); err != nil {
			return err
		}
	}
	return nil
}

// loadListing loads and hydrates the books ids names, in that order.
// Each query reads at most absStreamBatch IDs, so a whole-library listing
// never sends one unbounded ID array.
func (s *ABSMediaStore) loadListing(ctx context.Context, ids []string, access catalog.AccessFilter, libraryID int64) ([]*models.MediaItem, error) {
	ordered := make([]*models.MediaItem, 0, len(ids))
	for start := 0; start < len(ids); start += absStreamBatch {
		batch := ids[start:min(start+absStreamBatch, len(ids))]
		items, err := s.Items.GetByIDs(ctx, batch)
		if err != nil {
			return nil, fmt.Errorf("abs_media_store: load audiobooks: %w", err)
		}
		// GetByIDs sorts by content_id ASC; preserve the requested order.
		byID := make(map[string]*models.MediaItem, len(items))
		for _, it := range items {
			byID[it.ContentID] = it
		}
		loaded := make([]*models.MediaItem, 0, len(batch))
		for _, id := range batch {
			if it, ok := byID[id]; ok {
				loaded = append(loaded, it)
			}
		}
		s.hydrateListing(ctx, loaded, access, libraryID)
		ordered = append(ordered, loaded...)
	}
	return ordered, nil
}

// collapsedSeriesMembers returns, for each page entry that stands for a
// series, the series' key, its list name (the lowest spelling), the entry's
// sequence, how many of the series' books the viewer may see in the library
// (scope; ABS counts them whatever the filter), and the IDs of those that
// match where, in sequence order.
func (s *ABSMediaStore) collapsedSeriesMembers(ctx context.Context, ids []string, scope, where string, args []any) (map[string]collapsedSeries, error) {
	memberArgs := append(append([]any(nil), args...), ids)
	rows, err := s.Pool.Query(ctx, `
		WITH page AS (
			SELECT LOWER(series_name) AS skey, content_id AS rep, series_index AS sequence
			FROM audiobook_series WHERE content_id = ANY($`+strconv.Itoa(len(memberArgs))+`)
		)
		SELECT page.rep, page.skey, COALESCE(page.sequence::text, ''), MIN(b.series_name), COUNT(*)::int,
			COALESCE(array_agg(b.content_id ORDER BY b.series_index ASC NULLS LAST, b.title_key, b.content_id) FILTER (WHERE b.matches), '{}')
		FROM page
		JOIN LATERAL (
			SELECT asx.content_id, asx.series_name, asx.series_index, `+audiobookTitleKey+` AS title_key, (`+where+`) AS matches
			FROM audiobook_series asx JOIN media_items mi ON mi.content_id = asx.content_id
			WHERE LOWER(asx.series_name) = page.skey AND `+scope+`
		) b ON TRUE
		GROUP BY page.rep, page.skey, page.sequence`, memberArgs...)
	if err != nil {
		return nil, fmt.Errorf("abs_media_store: load collapsed series: %w", err)
	}
	defer rows.Close()
	members := make(map[string]collapsedSeries, len(ids))
	for rows.Next() {
		var rep, sequence string
		var m collapsedSeries
		if err := rows.Scan(&rep, &m.key, &sequence, &m.name, &m.numBooks, &m.books); err != nil {
			return nil, fmt.Errorf("abs_media_store: scan collapsed series: %w", err)
		}
		m.sequence = absSequence(sequence)
		members[rep] = m
	}
	return members, rows.Err()
}

// absSequence renders a stored series index the way ABS stores a sequence:
// "2" rather than "2.0", "" for none.
func absSequence(raw string) string {
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return ""
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}

// absViewer is the profile whose listening progress a progress filter or
// sort reads. A user ID that is not an integer matches no progress row.
type absViewer struct {
	userID    int
	profileID string
}

func newABSViewer(userID, profileID string) absViewer {
	uid, err := strconv.Atoi(userID)
	if err != nil {
		uid = -1
	}
	return absViewer{userID: uid, profileID: profileID}
}

// absSortAddedAt is the ABS added-date sort key the author list also takes.
const absSortAddedAt = abs.SortAddedAt

func sqlDirection(desc bool) string {
	if desc {
		return "DESC"
	}
	return "ASC"
}

// collapsedSeriesJoin joins a collapsed page's books to their series: the
// series an entry stands for, whose name is the entry's title key.
const collapsedSeriesJoin = ` LEFT JOIN audiobook_series cs_title ON cs_title.content_id = mi.content_id`

// audiobookTitleKey is ABS's title order (`title` COLLATE NOCASE; Silo
// reports sortingIgnorePrefix false, so leading articles count), served by
// idx_media_items_books_title_lower.
const audiobookTitleKey = `lower(mi.title)`

// sqlArgAdder appends a bind argument and returns its placeholder.
func sqlArgAdder(args *[]any, argIdx *int) func(any) string {
	return func(v any) string {
		*args = append(*args, v)
		ph := "$" + strconv.Itoa(*argIdx)
		*argIdx = *argIdx + 1
		return ph
	}
}

// showsAudiobooksSQL is false for a media_folder_id column naming a library
// that hides audiobooks: its files are not among a book's files.
func showsAudiobooksSQL(col string) string {
	return `NOT (` + col + ` = ANY (ARRAY(SELECT hiding.id FROM media_folders hiding WHERE ` + catalog.HidesFormatSQL("hiding", "'audiobook'") + `)))`
}

// absFolderScope limits a media_folder_id column to the route library or,
// without one, to the libraries that show audiobooks and the viewer may see,
// as hydrateListing scopes the added date and duration it reports.
func absFolderScope(col string, libraryID int64, access catalog.AccessFilter, nextArg func(any) string) string {
	if libraryID != 0 {
		return col + ` = ` + nextArg(int(libraryID))
	}
	return `(` + nextArg(access.AllowedLibraryIDs) + `::int[] IS NULL OR ` + col + ` = ANY(` + nextArg(access.AllowedLibraryIDs) + `))` +
		` AND NOT (` + col + ` = ANY(COALESCE(` + nextArg(access.DisabledLibraryIDs) + `::int[], '{}'))) AND ` + showsAudiobooksSQL(col)
}

// audiobookItemsOrder renders the ORDER BY (and any join it needs) for an ABS
// sort key, following libraryItemsBookFilters.getOrder. Keys ABS runs on
// SQLite sort NULL first ascending and last descending, as SQLite does. A
// series filter sorts by sequence after the requested key, and "sequence"
// outside one is a title sort. Collapsed pages sort a series entry by the
// series name where ABS sorts by title. ABS leaves ties and an unknown key
// unordered; every order here ends on title and content_id so pages never
// skip or repeat rows.
//
// birthtimeMs and mtimeMs sort by the added date, which is what Silo reports
// for both. Silo keeps no progress creation or finish time, so
// progress.createdAt sorts by the last update and progress.finishedAt by the
// last update of finished books.
func audiobookItemsOrder(q abs.ItemsQuery, collapse bool, libraryID int64, viewer absViewer, access catalog.AccessFilter, args *[]any, argIdx *int) (join, orderBy string) {
	nextArg := sqlArgAdder(args, argIdx)
	dir := sqlDirection(q.Desc)
	nulls := "NULLS FIRST"
	if q.Desc {
		nulls = "NULLS LAST"
	}
	titleKey := audiobookTitleKey
	if collapse {
		// The caller joins collapsedSeriesJoin.
		titleKey = `lower(COALESCE(cs_title.series_name, mi.title))`
	}
	inSeries := q.Filter.Kind == abs.FilterSeries && q.Filter.Value != abs.SentinelNoSeries
	sequence := `(SELECT asx_seq.series_index FROM audiobook_series asx_seq WHERE asx_seq.content_id = mi.content_id)`
	sortBy := q.Sort
	if sortBy == abs.SortSequence && !inSeries {
		sortBy = abs.SortTitle
	}

	var keys []string
	switch sortBy {
	case abs.SortBirthtime, abs.SortMtime:
		// The oldest or newest file modification time, which items report as
		// birthtimeMs and mtimeMs (Audiobookshelf's are the folder's).
		agg := "MAX"
		if sortBy == abs.SortBirthtime {
			agg = "MIN"
		}
		join += ` LEFT JOIN (SELECT mf_time.content_id, ` + agg + `(mf_time.file_modified_at) AS file_time FROM media_files mf_time
			WHERE mf_time.missing_since IS NULL AND ` + absFolderScope("mf_time.media_folder_id", libraryID, access, nextArg) + `
			GROUP BY mf_time.content_id) time_sort ON time_sort.content_id = mi.content_id`
		keys = append(keys, `time_sort.file_time `+dir+` `+nulls)
	case abs.SortAddedAt:
		if libraryID == 0 {
			keys = append(keys, `(SELECT MIN(mil_sort.first_seen_at) FROM media_item_libraries mil_sort WHERE mil_sort.content_id = mi.content_id AND `+
				absFolderScope("mil_sort.media_folder_id", 0, access, nextArg)+`) `+dir+` `+nulls)
			break
		}
		// The library's own first_seen_at, joined so
		// idx_item_libraries_folder_seen_content can serve the order.
		join += ` JOIN media_item_libraries mil_sort ON mil_sort.content_id = mi.content_id AND mil_sort.media_folder_id = ` + nextArg(int(libraryID))
		keys = append(keys, `mil_sort.first_seen_at `+dir)
	case abs.SortSize:
		// Every book's active file sizes, summed once and hash-joined.
		join += ` LEFT JOIN (SELECT mf_sort.content_id, SUM(mf_sort.file_size) AS size FROM media_files mf_sort
			WHERE mf_sort.missing_since IS NULL AND ` + absFolderScope("mf_sort.media_folder_id", libraryID, access, nextArg) + `
			GROUP BY mf_sort.content_id) sz_sort ON sz_sort.content_id = mi.content_id`
		keys = append(keys, `COALESCE(sz_sort.size, 0) `+dir)
	case abs.SortDuration:
		// The per-folder file total. It can differ from the duration shown
		// (one presentation, see hydrateAudiobookRuntime) only for a book
		// with two versions in one folder; computing that rule for every row
		// would cost a media_files scan per page.
		join += ` LEFT JOIN (SELECT fs_sort.content_id, MAX(fs_sort.duration_seconds) AS duration FROM audiobook_item_file_stats fs_sort
			WHERE ` + absFolderScope("fs_sort.media_folder_id", libraryID, access, nextArg) + `
			GROUP BY fs_sort.content_id) dur_sort ON dur_sort.content_id = mi.content_id`
		keys = append(keys, `COALESCE(dur_sort.duration, 0) `+dir)
	case abs.SortPublishedYear:
		keys = append(keys, `NULLIF(mi.year, 0) `+dir+` `+nulls)
	case abs.SortAuthorName, abs.SortAuthorNameLF:
		name := `p_sort.name`
		if sortBy == abs.SortAuthorNameLF {
			// Same rule as lastFirst: the last space-separated word moves first.
			name = `regexp_replace(btrim(p_sort.name), '^(.+) ([^ ]+)$', '\2, \1')`
		}
		// Every book's joined author names, aggregated once and hash-joined:
		// about a third of the cost of a per-book subquery on a large library.
		join += ` LEFT JOIN (SELECT ip_sort.content_id, string_agg(` + name + `, ', ' ORDER BY ip_sort.sort_order, p_sort.name) AS names
			FROM item_people ip_sort JOIN people p_sort ON p_sort.id = ip_sort.person_id
			WHERE ip_sort.kind = ` + strconv.Itoa(int(models.PersonKindAuthor)) + `
			GROUP BY ip_sort.content_id) an_sort ON an_sort.content_id = mi.content_id`
		// ABS breaks author ties by title in the same direction.
		keys = append(keys, `lower(COALESCE(an_sort.names, '')) `+dir, titleKey+` `+dir)
	case abs.SortTitle:
		keys = append(keys, titleKey+` `+dir)
	case abs.SortSequence:
		seqNulls := "NULLS LAST"
		if q.Desc {
			seqNulls = "NULLS FIRST"
		}
		keys = append(keys, sequence+` `+dir+` `+seqNulls)
	case abs.SortProgress, abs.SortProgressCreatedAt, abs.SortProgressFinished:
		join += ` LEFT JOIN user_watch_progress wp_sort ON wp_sort.media_item_id = mi.content_id AND wp_sort.user_id = ` +
			nextArg(viewer.userID) + ` AND wp_sort.profile_id = ` + nextArg(viewer.profileID)
		at := `wp_sort.updated_at`
		if sortBy == abs.SortProgressFinished {
			at = `CASE WHEN wp_sort.completed THEN wp_sort.updated_at END`
		}
		keys = append(keys, at+` `+dir+` NULLS LAST`)
	case abs.SortRandom:
		keys = append(keys, `random()`)
	}
	if inSeries && sortBy != abs.SortSequence {
		keys = append(keys, sequence+` ASC NULLS LAST`)
	}
	keys = append(keys, titleKey+` ASC`, `mi.content_id ASC`)
	return join, strings.Join(keys, ", ")
}

// hydrateListing fills what the ABS mapper reads beyond the media_items row:
// people, series, duration, the added date, and admin chapter lists. Each is one batched query.
// Failures are non-fatal: the item still renders, without that field.
func (s *ABSMediaStore) hydrateListing(ctx context.Context, items []*models.MediaItem, access catalog.AccessFilter, libraryID int64) {
	for _, err := range []error{
		s.hydratePeople(ctx, items),
		s.hydrateAudiobookSeries(ctx, items),
		s.hydrateAudiobookRuntime(ctx, items, access, libraryID),
		s.hydrateAudiobookAddedAt(ctx, items, access, libraryID),
		s.hydrateAudiobookChapters(ctx, items),
	} {
		if err != nil {
			slog.WarnContext(ctx, "abs listing hydration failed", "component", "audiobooks", "err", err)
		}
	}
}

// hydrateAudiobookChapters sets AudiobookChapters on the books an admin gave
// a chapter list.
func (s *ABSMediaStore) hydrateAudiobookChapters(ctx context.Context, items []*models.MediaItem) error {
	if len(items) == 0 || s.Pool == nil {
		return nil
	}
	ids := make([]string, 0, len(items))
	for _, it := range items {
		ids = append(ids, it.ContentID)
	}
	overrides, err := catalog.AudiobookChapterOverrides(ctx, s.Pool, ids)
	if err != nil {
		return err
	}
	for _, it := range items {
		if chapters, ok := overrides[it.ContentID]; ok {
			it.AudiobookChapters = chapters
		}
	}
	return nil
}

// hydrateAudiobookAddedAt sets AddedAt to when the book first appeared in a
// library the viewer may see (the route library when libraryID is non-zero),
// the date the addedAt sort orders by.
func (s *ABSMediaStore) hydrateAudiobookAddedAt(ctx context.Context, items []*models.MediaItem, access catalog.AccessFilter, libraryID int64) error {
	if len(items) == 0 || s.Pool == nil {
		return nil
	}
	ids := make([]string, 0, len(items))
	for _, item := range items {
		if item != nil {
			ids = append(ids, item.ContentID)
		}
	}
	allowed := access.AllowedLibraryIDs
	if libraryID != 0 {
		allowed = []int{int(libraryID)}
	}
	rows, err := s.Pool.Query(ctx, `
		SELECT content_id, MIN(first_seen_at)
		FROM media_item_libraries
		WHERE content_id = ANY($1)
		  AND ($2::int[] IS NULL OR media_folder_id = ANY($2))
		  AND (COALESCE(cardinality($3::int[]), 0) = 0 OR NOT (media_folder_id = ANY($3)))
		GROUP BY content_id`, ids, allowed, access.DisabledLibraryIDs)
	if err != nil {
		return fmt.Errorf("abs_media_store: load audiobook added dates: %w", err)
	}
	defer rows.Close()
	added := make(map[string]time.Time, len(ids))
	for rows.Next() {
		var id string
		var at time.Time
		if err := rows.Scan(&id, &at); err != nil {
			return fmt.Errorf("abs_media_store: scan audiobook added date: %w", err)
		}
		added[id] = at
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("abs_media_store: iterate audiobook added dates: %w", err)
	}
	for _, item := range items {
		if at, ok := added[item.ContentID]; ok {
			item.AddedAt = &at
		}
	}
	return nil
}

// hydrateAudiobookRuntime overlays the canonical duration and the file
// summary (models.AudiobookFileStats) from the active file rows. MediaItem.Runtime
// is a video-era integer measured in minutes; ABS exposes audiobook durations
// in seconds, so AudiobookDurationSeconds carries the exact sum, read from
// each file's fractional length where the probe recorded one. Keeping the
// catalog unit intact avoids changing the native API contract while ensuring
// library listings have a useful duration even when a scan did not populate
// Runtime.
//
// The rollup is scoped to the folders the caller may serve: one content ID can
// be linked to copies in several libraries, and an unrestricted MAX would let
// an inaccessible copy's duration decide what the viewer sees. A non-zero
// route library pins the rollup to that folder; otherwise the access
// allowlist applies, with disabled libraries excluded either way.
//
// A book with no active file in reach gets a zero summary, which the ABS
// mapper reports as missing.
func (s *ABSMediaStore) hydrateAudiobookRuntime(ctx context.Context, items []*models.MediaItem, access catalog.AccessFilter, libraryID int64) error {
	if len(items) == 0 || s.Pool == nil {
		return nil
	}
	ids := make([]string, 0, len(items))
	for _, item := range items {
		if item != nil {
			ids = append(ids, item.ContentID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	allowed := access.AllowedLibraryIDs
	if libraryID != 0 {
		allowed = []int{int(libraryID)}
	}
	// A file's chapters all come from one source; the first one's says
	// whether the file carries embedded chapters, which decide the book's
	// chapter count the way the ABS item mapper builds the list.
	rows, err := s.Pool.Query(ctx, `
		WITH parts AS (
			SELECT content_id, media_folder_id, observed_root_path, file_path, file_size,
			       file_modified_at, COALESCE(probe_updated_at, updated_at) AS scanned_at,
			       COALESCE(presentation_group_key, '') AS presentation_key,
			       COALESCE(precise_duration, duration, 0) AS duration_seconds,
			       CASE WHEN chapters->0->>'source' = 'embedded'
			            THEN jsonb_array_length(chapters) ELSE 0 END AS embedded_chapters,
			       COALESCE(presentation_part_index, 2147483647) AS part_order
			FROM media_files
			WHERE content_id = ANY($1) AND missing_since IS NULL
			  AND ($2::int[] IS NULL OR media_folder_id = ANY($2))
			  AND (COALESCE(cardinality($3::int[]), 0) = 0 OR NOT (media_folder_id = ANY($3)))
			  AND `+showsAudiobooksSQL("media_folder_id")+`
		), presentations AS (
			SELECT content_id, media_folder_id, presentation_key,
			       SUM(duration_seconds) AS duration_seconds,
			       COUNT(*) AS num_files,
			       SUM(COALESCE(file_size, 0)) AS size,
			       MIN(observed_root_path) AS root_path,
			       bool_and(observed_root_path = file_path) AS root_is_file,
			       (array_agg(embedded_chapters ORDER BY part_order, file_path))[1] AS first_embedded,
			       SUM(embedded_chapters) AS embedded,
			       MAX(file_modified_at) AS newest, MIN(file_modified_at) AS oldest,
			       MAX(scanned_at) AS scanned_at
			FROM parts
			GROUP BY content_id, media_folder_id, presentation_key
		), chosen AS (
			SELECT *, ROW_NUMBER() OVER (PARTITION BY content_id ORDER BY media_folder_id, presentation_key) AS rn
			FROM presentations
		)
		SELECT content_id, media_folder_id, duration_seconds, num_files, size,
		       COALESCE(root_path, ''), COALESCE(root_is_file, false), first_embedded, embedded, newest, oldest, scanned_at
		FROM chosen WHERE rn = 1`, ids, allowed, access.DisabledLibraryIDs)
	if err != nil {
		return fmt.Errorf("abs_media_store: load audiobook durations: %w", err)
	}
	defer rows.Close()
	type rollup struct {
		seconds float64
		stats   models.AudiobookFileStats
	}
	rollups := make(map[string]rollup, len(ids))
	for rows.Next() {
		var id string
		var r rollup
		var firstEmbedded, embedded int
		var newest, oldest, scanned *time.Time
		if err := rows.Scan(&id, &r.stats.MediaFolderID, &r.seconds, &r.stats.NumFiles, &r.stats.Size,
			&r.stats.RootPath, &r.stats.RootIsFile, &firstEmbedded, &embedded, &newest, &oldest, &scanned); err != nil {
			return fmt.Errorf("abs_media_store: scan audiobook duration: %w", err)
		}
		switch {
		case firstEmbedded > 0:
			r.stats.NumChapters = embedded
		case r.stats.NumFiles > 1:
			r.stats.NumChapters = r.stats.NumFiles
		}
		if newest != nil {
			r.stats.NewestModifiedAt = *newest
		}
		if oldest != nil {
			r.stats.OldestModifiedAt = *oldest
		}
		if scanned != nil {
			r.stats.ScannedAt = *scanned
		}
		rollups[id] = r
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("abs_media_store: iterate audiobook durations: %w", err)
	}
	for _, item := range items {
		if item == nil {
			continue
		}
		r, ok := rollups[item.ContentID]
		if !ok {
			item.AudiobookFiles = &models.AudiobookFileStats{}
			continue
		}
		stats := r.stats
		item.AudiobookFiles = &stats
		if r.seconds > 0 {
			item.AudiobookDurationSeconds = r.seconds
			item.Runtime = int(math.Round(r.seconds / 60))
		}
	}
	return nil
}

// Wire values in SQL, matching what the ABS mapper reports: publisher is the
// first studio, language the item's source language with the metadata
// language as fallback (audiobookLanguage).
const (
	audiobookPublisherSQL = `btrim(mi.studios[1])`
	audiobookLanguageSQL  = `COALESCE(NULLIF(btrim(mi.original_language), ''), btrim(mi.default_metadata_language), '')`
)

// appendAudiobookFilterConditions renders an ABS filter as SQL predicates on
// media_items mi, following libraryItemsBookFilters.getMediaGroupQuery.
// Author values are the numeric person_id (as returned by the /authors
// endpoint), with a name fallback for non-numeric values; narrator values are
// names. A series value is a series ID or name, compared case-insensitively
// (see abs.SeriesID). Progress filters read only the viewer's own profile.
//
// Silo audiobooks carry no tags, ASIN, ISBN, subtitle, abridged or explicit
// flag, ebook file or share, so those filters match what ABS would for books
// without them. A group ABS does not filter on, or an unknown progress or
// missing value, leaves every book in, as in ABS.
func appendAudiobookFilterConditions(q abs.ItemsQuery, viewer absViewer, libraryID int64, access catalog.AccessFilter, conditions *[]string, args *[]any, argIdx *int) {
	filter := q.Filter
	if filter.Kind == "" {
		return
	}
	nextArg := sqlArgAdder(args, argIdx)
	add := func(cond string) {
		if cond != "" {
			*conditions = append(*conditions, cond)
		}
	}
	switch filter.Kind {
	case abs.FilterAuthors:
		if id, err := strconv.ParseInt(filter.Value, 10, 64); err == nil {
			add(fmt.Sprintf(
				`EXISTS (SELECT 1 FROM item_people ip WHERE ip.content_id = mi.content_id AND ip.kind = %d AND ip.person_id = %s)`,
				models.PersonKindAuthor, nextArg(id)))
		} else {
			add(fmt.Sprintf(
				`EXISTS (SELECT 1 FROM item_people ip JOIN people p ON p.id = ip.person_id WHERE ip.content_id = mi.content_id AND ip.kind = %d AND p.name = %s)`,
				models.PersonKindAuthor, nextArg(filter.Value)))
		}
	case abs.FilterNarrators:
		add(fmt.Sprintf(
			`EXISTS (SELECT 1 FROM item_people ip JOIN people p ON p.id = ip.person_id WHERE ip.content_id = mi.content_id AND ip.kind = %d AND p.name = %s)`,
			models.PersonKindNarrator, nextArg(filter.Value)))
	case abs.FilterSeries:
		if filter.Value == abs.SentinelNoSeries {
			add(`NOT ` + audiobookInSeriesSQL)
		} else {
			add(`EXISTS (SELECT 1 FROM audiobook_series asx_f WHERE asx_f.content_id = mi.content_id AND LOWER(asx_f.series_name) = LOWER(` + nextArg(filter.Value) + `))`)
		}
	case abs.FilterGenres:
		// @> lets idx_media_items_genres serve the match.
		add(`mi.genres @> ARRAY[` + nextArg(filter.Value) + `::text]`)
	case abs.FilterPublishers:
		add(audiobookPublisherSQL + ` = ` + nextArg(filter.Value))
	case abs.FilterLanguages:
		add(audiobookLanguageSQL + ` = ` + nextArg(filter.Value))
	case abs.FilterPublishedDecades:
		start, ok := leadingInt(filter.Value)
		if !ok || start < 0 || start > 9990 {
			add(`FALSE`)
			break
		}
		add(`NULLIF(mi.year, 0) BETWEEN ` + nextArg(start) + `::int AND ` + nextArg(start+9) + `::int`)
	case abs.FilterTags, abs.FilterAbridged, abs.FilterExplicit:
		add(`FALSE`)
	case abs.FilterShareOpen:
		add(`EXISTS (SELECT 1 FROM abs_media_item_shares share WHERE share.media_item_id = mi.content_id AND (share.expires_at IS NULL OR share.expires_at > now()))`)
	case abs.FilterProgress:
		add(audiobookProgressCondition(filter.Value, q.SkipHiddenProgress, viewer, nextArg))
	case abs.FilterMissing:
		add(audiobookMissingCondition(filter.Value, libraryID, access, nextArg))
	case abs.FilterTracks:
		files := audiobookAudioFilesSQL(libraryID, access, nextArg)
		switch filter.Value {
		case "none":
			add(files + ` = 0`)
		case "multi":
			add(files + ` > 1`)
		default:
			add(files + ` = 1`)
		}
	case abs.FilterEbooks:
		if filter.Value == "ebook" || filter.Value == "supplementary" {
			add(`FALSE`)
		}
	case abs.FilterIssues:
		// ABS lists books whose files are missing or that have none. Silo
		// keeps a book's file stats only while it has an active file.
		add(`NOT EXISTS (SELECT 1 FROM audiobook_item_file_stats fs_issue WHERE fs_issue.content_id = mi.content_id AND ` +
			absFolderScope("fs_issue.media_folder_id", libraryID, access, nextArg) + `)`)
	case abs.FilterFeedOpen:
		add(`EXISTS (SELECT 1 FROM abs_rss_feeds feed WHERE feed.library_item_id = mi.content_id)`)
	case abs.FilterRecent:
		// Added in the last 60 days, as the Recently Added shelf asks.
		if libraryID != 0 {
			add(`mi.content_id IN (SELECT mil_recent.content_id FROM media_item_libraries mil_recent WHERE mil_recent.media_folder_id = ` +
				nextArg(int(libraryID)) + ` AND mil_recent.first_seen_at >= now() - interval '60 days')`)
			break
		}
		add(`(SELECT MIN(mil_recent.first_seen_at) FROM media_item_libraries mil_recent WHERE mil_recent.content_id = mi.content_id AND ` +
			absFolderScope("mil_recent.media_folder_id", 0, access, nextArg) + `) >= now() - interval '60 days'`)
	}
}

// audiobookInSeriesSQL holds for a book in a series.
const audiobookInSeriesSQL = `EXISTS (SELECT 1 FROM audiobook_series asx_f WHERE asx_f.content_id = mi.content_id)`

// audiobookCreditedSQL holds for a book crediting someone in the given role.
func audiobookCreditedSQL(kind models.PersonKind) string {
	return `EXISTS (SELECT 1 FROM item_people ip WHERE ip.content_id = mi.content_id AND ip.kind = ` + strconv.Itoa(int(kind)) + `)`
}

// audiobookAudioFilesSQL counts a book's active files in the library.
func audiobookAudioFilesSQL(libraryID int64, access catalog.AccessFilter, nextArg func(any) string) string {
	return `COALESCE((SELECT SUM(fs_tracks.active_file_count) FROM audiobook_item_file_stats fs_tracks WHERE fs_tracks.content_id = mi.content_id AND ` +
		absFolderScope("fs_tracks.media_folder_id", libraryID, access, nextArg) + `), 0)`
}

// audiobookProgressCondition renders a progress filter value against the
// viewer's own progress rows, leaving out those hidden from Continue
// Listening when skipHidden is set. An unknown value filters nothing.
func audiobookProgressCondition(value string, skipHidden bool, viewer absViewer, nextArg func(any) string) string {
	progress := func(cond string) string {
		hidden := ""
		if skipHidden {
			hidden = ` AND NOT wp.hide_from_continue`
		}
		return `EXISTS (SELECT 1 FROM user_watch_progress wp WHERE wp.user_id = ` + nextArg(viewer.userID) +
			` AND wp.profile_id = ` + nextArg(viewer.profileID) + ` AND wp.media_item_id = mi.content_id` + hidden + ` AND ` + cond + `)`
	}
	switch value {
	case abs.ProgressInProgress, abs.ProgressAudioInProgress:
		return progress(`wp.position_seconds > 0 AND NOT wp.completed`)
	case abs.ProgressFinished:
		return progress(`wp.completed`)
	case abs.ProgressNotFinished:
		return `NOT ` + progress(`wp.completed`)
	case abs.ProgressNotStarted:
		return `NOT ` + progress(`(wp.position_seconds > 0 OR wp.completed)`)
	case abs.ProgressEbookInProgress, abs.ProgressEbookFinished:
		return `FALSE`
	}
	return ""
}

// audiobookMissingCondition renders a missing filter value. asin, isbn,
// and tags filter nothing: every Silo audiobook lacks them. An unknown value
// filters nothing either.
func audiobookMissingCondition(value string, libraryID int64, access catalog.AccessFilter, nextArg func(any) string) string {
	switch value {
	case "publishedYear":
		return `COALESCE(mi.year, 0) <= 0`
	case "subtitle":
		return `COALESCE(mi.tagline, '') = ''`
	case "description":
		return `COALESCE(mi.overview, '') = ''`
	case "publisher":
		return `COALESCE(` + audiobookPublisherSQL + `, '') = ''`
	case "language":
		return audiobookLanguageSQL + ` = ''`
	case "cover":
		return `COALESCE(mi.poster_path, '') = ''`
	case "genres":
		return `COALESCE(cardinality(mi.genres), 0) = 0`
	case "authors":
		return `NOT ` + audiobookCreditedSQL(models.PersonKindAuthor)
	case "narrators":
		return `NOT ` + audiobookCreditedSQL(models.PersonKindNarrator)
	case "series":
		return `NOT ` + audiobookInSeriesSQL
	case "chapters":
		// ABS gives a multi-file book a chapter per file, so only a book of at
		// most one file without embedded chapters or chapter overrides has none.
		return audiobookAudioFilesSQL(libraryID, access, nextArg) + ` <= 1 AND NOT EXISTS (SELECT 1 FROM media_files mf_ch
			WHERE mf_ch.content_id = mi.content_id AND mf_ch.missing_since IS NULL AND ` +
			absFolderScope("mf_ch.media_folder_id", libraryID, access, nextArg) +
			` AND jsonb_typeof(mf_ch.chapters) = 'array' AND jsonb_array_length(mf_ch.chapters) > 0)
			AND NOT EXISTS (SELECT 1 FROM audiobook_chapter_overrides aco
			WHERE aco.content_id = mi.content_id AND jsonb_typeof(aco.chapters) = 'array' AND jsonb_array_length(aco.chapters) > 0)`
	}
	return ""
}

// leadingInt reads the integer a string starts with, as JavaScript parseInt
// does for a decade filter value.
func leadingInt(s string) (int, bool) {
	s = strings.TrimSpace(s)
	end := 0
	if end < len(s) && (s[end] == '-' || s[end] == '+') {
		end++
	}
	digits := end
	for end < len(s) && s[end] >= '0' && s[end] <= '9' {
		end++
	}
	if end == digits {
		return 0, false
	}
	n, err := strconv.Atoi(s[:end])
	return n, err == nil
}

func appendAudiobookAccessConditions(alias string, filter catalog.AccessFilter, conditions *[]string, args *[]any, argIdx *int) {
	if filter.AllowedLibraryIDs != nil {
		if len(filter.AllowedLibraryIDs) == 0 {
			*conditions = append(*conditions, "1 = 0")
		} else {
			*conditions = append(*conditions, fmt.Sprintf(`EXISTS (
				SELECT 1 FROM media_item_libraries mil_access
				WHERE mil_access.content_id = %s.content_id
				  AND mil_access.media_folder_id = ANY($%d)
			)`, alias, *argIdx))
			*args = append(*args, filter.AllowedLibraryIDs)
			*argIdx = *argIdx + 1
		}
	} else {
		*conditions = append(*conditions, catalog.InSomeLibraryWhere(alias+".content_id"))
	}
	if len(filter.DisabledLibraryIDs) > 0 {
		*conditions = append(*conditions, fmt.Sprintf(`NOT EXISTS (
			SELECT 1 FROM media_item_libraries mil_disabled
			WHERE mil_disabled.content_id = %s.content_id
			  AND mil_disabled.media_folder_id = ANY($%d)
		)`, alias, *argIdx))
		*args = append(*args, filter.DisabledLibraryIDs)
		*argIdx = *argIdx + 1
	}
	catalog.ApplySectionAccessFilter(alias, filter, conditions, args, argIdx)
}

func appendLibraryAccessConditions(alias string, filter catalog.AccessFilter, conditions *[]string, args *[]any, argIdx *int) {
	if filter.AllowedLibraryIDs != nil {
		if len(filter.AllowedLibraryIDs) == 0 {
			*conditions = append(*conditions, "1 = 0")
		} else {
			*conditions = append(*conditions, fmt.Sprintf("%s.id = ANY($%d)", alias, *argIdx))
			*args = append(*args, filter.AllowedLibraryIDs)
			*argIdx = *argIdx + 1
		}
	}
	if len(filter.DisabledLibraryIDs) > 0 {
		*conditions = append(*conditions, fmt.Sprintf("NOT (%s.id = ANY($%d))", alias, *argIdx))
		*args = append(*args, filter.DisabledLibraryIDs)
		*argIdx = *argIdx + 1
	}
}

// hydratePeople loads item_people rows for the given items and assigns the
// resulting slices to each item.People. Single SQL roundtrip regardless of
// page size.
func (s *ABSMediaStore) hydratePeople(ctx context.Context, items []*models.MediaItem) error {
	if len(items) == 0 || s.Pool == nil {
		return nil
	}
	ids := make([]string, 0, len(items))
	for _, it := range items {
		ids = append(ids, it.ContentID)
	}
	rows, err := s.Pool.Query(ctx, `
		SELECT ip.content_id, p.id, COALESCE(p.name, ''), ip.kind, COALESCE(ip.character, ''), ip.sort_order
		FROM item_people ip
		JOIN people p ON p.id = ip.person_id
		WHERE ip.content_id = ANY($1)
		ORDER BY ip.content_id, ip.kind, ip.sort_order, p.name
	`, ids)
	if err != nil {
		return fmt.Errorf("abs_media_store: load item_people: %w", err)
	}
	defer rows.Close()
	grouped := make(map[string][]models.ItemPerson, len(items))
	for rows.Next() {
		var (
			contentID string
			personID  int64
			name      string
			kind      models.PersonKind
			character string
			sortOrder int
		)
		if err := rows.Scan(&contentID, &personID, &name, &kind, &character, &sortOrder); err != nil {
			return fmt.Errorf("abs_media_store: scan item_people: %w", err)
		}
		grouped[contentID] = append(grouped[contentID], models.ItemPerson{
			Person:    models.Person{ID: personID, Name: name},
			Kind:      kind,
			Character: character,
			SortOrder: sortOrder,
		})
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("abs_media_store: iterate item_people: %w", err)
	}
	for _, it := range items {
		if people, ok := grouped[it.ContentID]; ok {
			it.People = people
		}
	}
	return nil
}

func (s *ABSMediaStore) hydrateAudiobookSeries(ctx context.Context, items []*models.MediaItem) error {
	if len(items) == 0 || s.Pool == nil {
		return nil
	}
	ids := make([]string, 0, len(items))
	for _, it := range items {
		ids = append(ids, it.ContentID)
	}
	rows, err := s.Pool.Query(ctx, `
		SELECT content_id, series_name, LOWER(series_name), COALESCE(series_index::text, '')
		FROM audiobook_series
		WHERE content_id = ANY($1)
		ORDER BY content_id, series_index NULLS LAST, series_name
	`, ids)
	if err != nil {
		return fmt.Errorf("abs_media_store: load audiobook_series: %w", err)
	}
	defer rows.Close()
	grouped := make(map[string][]models.AudiobookSeriesMembership, len(items))
	for rows.Next() {
		var contentID, name, key, indexRaw string
		if err := rows.Scan(&contentID, &name, &key, &indexRaw); err != nil {
			return fmt.Errorf("abs_media_store: scan audiobook_series: %w", err)
		}
		membership := models.AudiobookSeriesMembership{Name: name, Key: key}
		if indexRaw != "" {
			if f, err := strconv.ParseFloat(indexRaw, 64); err == nil {
				membership.Index = &f
			}
		}
		grouped[contentID] = append(grouped[contentID], membership)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("abs_media_store: iterate audiobook_series: %w", err)
	}
	for _, it := range items {
		it.AudiobookSeries = grouped[it.ContentID]
	}
	return nil
}

// GetMediaFiles returns all media_files for the given content_id, ordered by
// file_path so ABS clients receive a stable chapter ordering. Like
// GetAudiobookByID it serves audiobooks only: any other item, such as a movie
// the profile can see, has no files here, so the file routes cannot stream it.
func (s *ABSMediaStore) GetMediaFiles(ctx context.Context, contentID string, access catalog.AccessFilter) ([]*models.MediaFile, error) {
	items, err := s.Items.GetByIDsWithAccess(ctx, []string{contentID}, access)
	if err != nil {
		return nil, fmt.Errorf("abs_media_store: check media file access for %q: %w", contentID, err)
	}
	if len(items) == 0 || items[0] == nil || items[0].Type != "audiobook" {
		return []*models.MediaFile{}, nil
	}
	files, err := s.Files.GetByContentIDPresentation(ctx, contentID)
	if err != nil {
		return nil, fmt.Errorf("abs_media_store: get media files for %q: %w", contentID, err)
	}
	return catalog.FilterMediaFilesByAccess(files, access), nil
}

// holdsAudiobooksSQL matches the media_folders rows Audiobookshelf clients see
// as libraries: books libraries that hold audiobooks. One that holds only
// ebooks stays hidden from them.
const holdsAudiobooksSQL = `(media_folders.type = 'books' AND 'audiobook' = ANY (media_folders.book_formats))`

// ListAudiobookLibraries returns the enabled books libraries that hold
// audiobooks.
func (s *ABSMediaStore) ListAudiobookLibraries(ctx context.Context, access catalog.AccessFilter) ([]abs.AudiobookLibrary, error) {
	if s.Pool == nil {
		return nil, nil
	}
	conditions := []string{holdsAudiobooksSQL, "enabled = TRUE"}
	args := []any{}
	argIdx := 1
	appendLibraryAccessConditions("media_folders", access, &conditions, &args, &argIdx)
	// The folder paths and first-seen date come along so every ABS library
	// object and item path is built without another query. The MIN reads
	// one entry of idx_item_libraries_folder.
	rows, err := s.Pool.Query(ctx, `
		SELECT id, name, type, last_scanned_at, realtime_monitoring,
		       COALESCE((SELECT array_agg(p.id ORDER BY p.id) FROM media_folder_paths p
		                 WHERE p.media_folder_id = media_folders.id), '{}'),
		       COALESCE((SELECT array_agg(p.path ORDER BY p.id) FROM media_folder_paths p
		                 WHERE p.media_folder_id = media_folders.id), '{}'),
		       (SELECT MIN(first_seen_at) FROM media_item_libraries mil
		         WHERE mil.media_folder_id = media_folders.id)
		FROM media_folders
		WHERE `+strings.Join(conditions, " AND ")+`
		ORDER BY sort_order, id`, args...)
	if err != nil {
		return nil, fmt.Errorf("abs_media_store: list audiobook libraries: %w", err)
	}
	defer rows.Close()

	var libs []abs.AudiobookLibrary
	for rows.Next() {
		var lib abs.AudiobookLibrary
		var folderIDs []int64
		var folderPaths []string
		if err := rows.Scan(&lib.ID, &lib.Name, &lib.Type, &lib.LastScannedAt, &lib.WatcherEnabled,
			&folderIDs, &folderPaths, &lib.CreatedAt); err != nil {
			return nil, fmt.Errorf("abs_media_store: scan library: %w", err)
		}
		for i := range min(len(folderIDs), len(folderPaths)) {
			lib.Folders = append(lib.Folders, abs.AudiobookLibraryFolder{ID: folderIDs[i], Path: folderPaths[i]})
		}
		lib.DisplayOrder = len(libs) + 1
		libs = append(libs, lib)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("abs_media_store: iterate libraries: %w", err)
	}
	return libs, nil
}

// listAudiobookIDs is the shared helper used by Search/ContinueListening/
// RecentlyAdded/Discover. It runs a parameterized SQL fragment that yields
// a list of audiobook content_ids; the caller composes the WHERE/ORDER
// portions. Returned items have People hydrated.
func (s *ABSMediaStore) listAudiobookIDs(ctx context.Context, sql string, args []any, access catalog.AccessFilter, libraryID int64) ([]*models.MediaItem, error) {
	if s.Pool == nil {
		return nil, fmt.Errorf("abs_media_store: no pgx pool")
	}
	rows, err := s.Pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("abs_media_store: query audiobook ids: %w", err)
	}
	defer rows.Close()
	ids := make([]string, 0, 16)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("abs_media_store: scan audiobook id: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("abs_media_store: iterate audiobook ids: %w", err)
	}
	if len(ids) == 0 {
		return []*models.MediaItem{}, nil
	}
	return s.loadListing(ctx, ids, access, libraryID)
}

// SearchAudiobooks matches the query against the book title and subtitle
// (tagline), as Audiobookshelf's library search matches title and subtitle
// (Silo audiobooks carry no ISBN or ASIN). Author and narrator names are not
// matched: those hits are the search's author and narrator lists. Capped by
// limit; title-prefix matches first, then alphabetical.
//
// The match runs on media_items.title_normalized
// (idx_media_items_title_normalized_trgm) and normalize_search_text(tagline)
// with the same normalize_search_text() the rest of catalog search uses, so it
// is case- and accent-insensitive. normalize_search_text($1) <> ” guards a
// punctuation-only query from degenerating into ILIKE '%%' over everything.
func (s *ABSMediaStore) SearchAudiobooks(ctx context.Context, libraryID int64, query string, limit int, access catalog.AccessFilter) ([]*models.MediaItem, error) {
	if limit <= 0 {
		limit = 12
	}
	args := []any{query}
	argIdx := 2
	scope := audiobookScope(libraryID, access, &args, &argIdx)
	args = append(args, limit)
	sql := `
		SELECT mi.content_id
		FROM media_items mi
		WHERE normalize_search_text($1) <> ''
		  AND (mi.title_normalized ILIKE '%' || normalize_search_text($1) || '%'
		       OR normalize_search_text(COALESCE(mi.tagline, '')) ILIKE '%' || normalize_search_text($1) || '%')
		  AND ` + scope + `
		ORDER BY (mi.title_normalized LIKE normalize_search_text($1) || '%') DESC,
		         LOWER(mi.sort_title), LOWER(mi.title), mi.content_id
		LIMIT $` + strconv.Itoa(argIdx)
	return s.listAudiobookIDs(ctx, sql, args, access, libraryID)
}

// authorCountsRefreshLock serializes RefreshAuthorCounts across API nodes.
const authorCountsRefreshLock int64 = 0x4142_5341_5554_4831 // "ABSAUTH1"

// RefreshAuthorCounts rebuilds the abs_audiobook_author_counts materialized
// view that ListLibraryAuthors reads, unless some node already did within
// minInterval. Every API node calls it on a ticker; the advisory lock and the
// abs_author_counts_refresh row make the cluster refresh once per interval.
// CONCURRENTLY keeps the view readable during the refresh (requires the
// unique index). Every statement runs on the connection that holds the lock,
// so a pool of one connection does not wait on itself.
func (s *ABSMediaStore) RefreshAuthorCounts(ctx context.Context, minInterval time.Duration) error {
	if s.Pool == nil {
		return nil
	}
	lock, acquired, err := pglock.TryAcquire(ctx, s.Pool, authorCountsRefreshLock)
	if err != nil {
		return fmt.Errorf("abs_media_store: lock author counts refresh: %w", err)
	}
	if !acquired {
		return nil // another node is refreshing
	}
	defer func() { _ = lock.Release(ctx) }()
	conn := lock.Conn()
	// Record when this refresh started, not when it finished: a refresh that
	// takes minutes must not make the next tick look early and skip.
	var fresh bool
	var startedAt time.Time
	if err := conn.QueryRow(ctx, `
		SELECT now(), EXISTS (SELECT 1 FROM abs_author_counts_refresh WHERE refreshed_at > now() - $1::interval)`,
		minInterval).Scan(&startedAt, &fresh); err != nil {
		return fmt.Errorf("abs_media_store: read author counts refresh: %w", err)
	}
	if fresh {
		return nil
	}
	if _, err := conn.Exec(ctx, `REFRESH MATERIALIZED VIEW CONCURRENTLY abs_audiobook_author_counts`); err != nil {
		return fmt.Errorf("abs_media_store: refresh author counts: %w", err)
	}
	if _, err := conn.Exec(ctx, `
		INSERT INTO abs_author_counts_refresh (singleton, refreshed_at) VALUES (true, $1)
		ON CONFLICT (singleton) DO UPDATE SET refreshed_at = EXCLUDED.refreshed_at`, startedAt); err != nil {
		return fmt.Errorf("abs_media_store: record author counts refresh: %w", err)
	}
	return nil
}

// libraryOverlapsDisabled reports whether a book in the library is also in
// one of the profile's disabled libraries. The author view counts such a book
// but the profile must not see it. It is an access answer, so it is read on
// every request rather than cached. The disabled libraries' memberships drive
// it (idx_item_libraries_folder_seen_content), each probing this library
// through the primary key, and it stops at the first overlap.
func (s *ABSMediaStore) libraryOverlapsDisabled(ctx context.Context, libraryID int64, disabled []int) (bool, error) {
	if len(disabled) == 0 {
		return false, nil
	}
	var overlap bool
	err := s.Pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM media_item_libraries hidden
			WHERE hidden.media_folder_id = ANY($2)
			  AND EXISTS (
				SELECT 1 FROM media_item_libraries here
				WHERE here.content_id = hidden.content_id AND here.media_folder_id = $1
			  )
		)`, int(libraryID), disabled).Scan(&overlap)
	if err != nil {
		return false, fmt.Errorf("abs_media_store: check disabled library overlap: %w", err)
	}
	return overlap, nil
}

// authorCountsViewAllows reports whether abs_audiobook_author_counts can serve
// libraryID for access (subject to libraryOverlapsDisabled for disabled
// libraries). The view is keyed by library_id only and carries no per-item
// predicate, so any library mismatch or any condition ApplySectionAccessFilter
// emits — content-rating ceilings, advisory-age limits (with or without
// RequireAdvisoryAge), excluded media types, or any future item-level rule —
// sends the read to listLibraryAuthorsLive instead of drifting behind a
// hand-maintained field list.
func authorCountsViewAllows(libraryID int64, access catalog.AccessFilter) bool {
	if libraryID <= 0 {
		return false
	}
	if access.AllowedLibraryIDs != nil && !slices.Contains(access.AllowedLibraryIDs, int(libraryID)) {
		return false
	}
	if slices.Contains(access.DisabledLibraryIDs, int(libraryID)) {
		return false
	}
	var conditions []string
	var args []any
	argIdx := 1
	catalog.ApplySectionAccessFilter("mi", access, &conditions, &args, &argIdx)
	return len(conditions) == 0
}

// ListLibraryAuthors returns one page of distinct audiobook authors plus the
// total author count for the library. It reads the precomputed
// abs_audiobook_author_counts materialized view keyed by media_folder_id when
// authorCountsViewAllows holds and no book in the library overlaps a disabled
// library.
//
// The MV is keyed by library_id only and carries no per-item access predicate,
// so any restriction audiobookScope enforces beyond libraryID — maturity
// ceilings, advisory-age limits (including RequireAdvisoryAge, which hides
// unadvised books), excluded media types, disallowed or disabled library scope,
// or a book shared with a disabled library — takes the access-aware live path
// instead so authors and book counts of hidden titles are never leaked.
//
// When the MV read returns zero rows (stale, empty, or not-yet-refreshed view)
// we also fall back to the live GROUP BY so /authors never blanks out.
func (s *ABSMediaStore) ListLibraryAuthors(ctx context.Context, libraryID int64, limit, offset int, sortBy string, sortDesc bool, access catalog.AccessFilter) ([]abs.AuthorSummary, int, error) {
	if s.Pool == nil {
		return nil, 0, nil
	}
	if offset < 0 {
		offset = 0
	}
	if !authorCountsViewAllows(libraryID, access) {
		return s.listLibraryAuthorsLive(ctx, libraryID, limit, offset, sortBy, sortDesc, access)
	}
	if overlap, err := s.libraryOverlapsDisabled(ctx, libraryID, access.DisabledLibraryIDs); err != nil {
		return nil, 0, err
	} else if overlap {
		return s.listLibraryAuthorsLive(ctx, libraryID, limit, offset, sortBy, sortDesc, access)
	}
	var total int
	if err := s.Pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM abs_audiobook_author_counts WHERE library_id = $1`, int(libraryID),
	).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("abs_media_store: count authors: %w", err)
	}
	if total == 0 {
		// Stale/empty/unrefreshed MV: fall back to the live query so a fresh
		// deploy (before the first REFRESH) still serves authors.
		return s.listLibraryAuthorsLive(ctx, libraryID, limit, offset, sortBy, sortDesc, access)
	}

	// The MV carries only names and counts; join people at read time so the
	// photo, description and update time are always current instead of
	// stale until the next REFRESH.
	dataSQL := `SELECT c.person_id, c.name, c.num_books, COALESCE(p.photo_path, '') <> '',
			COALESCE(p.bio, ''), c.added_at, COALESCE(p.updated_at, c.added_at)
		FROM abs_audiobook_author_counts c
		LEFT JOIN people p ON p.id = c.person_id
		WHERE c.library_id = $1 ORDER BY ` + authorListOrder(sortBy, sortDesc, "c.person_id", "c.name", "c.num_books", "c.added_at", "p.updated_at")
	args := []any{int(libraryID)}
	if limit > 0 {
		dataSQL += ` LIMIT $2 OFFSET $3`
		args = append(args, limit, offset)
	}
	out, err := s.queryAuthorSummaries(ctx, dataSQL, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("abs_media_store: list authors: %w", err)
	}
	return out, total, nil
}

// absSortName is the name sort key of the ABS author and series lists.
const absSortName = "name"

// authorListOrder renders the ORDER BY for Audiobookshelf's author list sort
// keys over the given columns. Every order ends on the person ID so pages
// never skip or repeat rows on ties. Without a known key the list keeps the
// order authors were added, as Audiobookshelf's unordered query returns them.
func authorListOrder(sortBy string, desc bool, id, name, numBooks, addedAt, updatedAt string) string {
	dir := sqlDirection(desc)
	switch sortBy {
	case absSortName:
		return "LOWER(" + name + ") " + dir + ", " + id + " " + dir
	case "lastFirst":
		// The same rule as lastFirst: the last space-separated word moves first.
		return `LOWER(regexp_replace(btrim(` + name + `), '^(.+) ([^ ]+)$', '\2, \1')) ` + dir + ", " + id + " " + dir
	case absSortAddedAt:
		return addedAt + " " + dir + ", " + id + " " + dir
	case "updatedAt":
		return updatedAt + " " + dir + " NULLS LAST, " + id + " " + dir
	case "numBooks":
		return numBooks + " " + dir + ", LOWER(" + name + "), " + id
	default:
		return addedAt + ", " + id
	}
}

func (s *ABSMediaStore) queryAuthorSummaries(ctx context.Context, sql string, args ...any) ([]abs.AuthorSummary, error) {
	rows, err := s.Pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]abs.AuthorSummary, 0, 64)
	for rows.Next() {
		var (
			id int64
			a  abs.AuthorSummary
		)
		if err := rows.Scan(&id, &a.Name, &a.NumBooks, &a.HasPhoto, &a.Description, &a.AddedAt, &a.UpdatedAt); err != nil {
			return nil, err
		}
		a.ID = strconv.FormatInt(id, 10)
		out = append(out, a)
	}
	return out, rows.Err()
}

// listLibraryAuthorsLive is the pre-materialized-view live aggregation, kept as
// a fallback for ListLibraryAuthors when the MV has no rows for the library.
func (s *ABSMediaStore) listLibraryAuthorsLive(ctx context.Context, libraryID int64, limit, offset int, sortBy string, sortDesc bool, access catalog.AccessFilter) ([]abs.AuthorSummary, int, error) {
	args := []any{}
	argIdx := 1
	where := audiobookScope(libraryID, access, &args, &argIdx)

	var total int
	countSQL := `SELECT COUNT(DISTINCT ip.person_id)
		FROM media_items mi
		JOIN item_people ip ON ip.content_id = mi.content_id AND ip.kind = ` + strconv.Itoa(int(models.PersonKindAuthor)) + `
		WHERE ` + where
	if err := s.Pool.QueryRow(ctx, countSQL, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("abs_media_store: count authors (live): %w", err)
	}
	if total == 0 {
		return []abs.AuthorSummary{}, 0, nil
	}

	dataSQL := `
		SELECT p.id, p.name, COUNT(DISTINCT mi.content_id)::int AS num_books, p.photo_path <> '',
			p.bio, p.created_at, p.updated_at
		FROM media_items mi
		JOIN item_people ip ON ip.content_id = mi.content_id AND ip.kind = ` + strconv.Itoa(int(models.PersonKindAuthor)) + `
		JOIN people p ON p.id = ip.person_id
		WHERE ` + where + `
		GROUP BY p.id
		ORDER BY ` + authorListOrder(sortBy, sortDesc, "p.id", "p.name", "num_books", "p.created_at", "p.updated_at")
	dataArgs := append([]any(nil), args...)
	if limit > 0 {
		dataSQL += fmt.Sprintf(` LIMIT $%d OFFSET $%d`, argIdx, argIdx+1)
		dataArgs = append(dataArgs, limit, offset)
	}
	out, err := s.queryAuthorSummaries(ctx, dataSQL, dataArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("abs_media_store: list authors (live): %w", err)
	}
	return out, total, nil
}

// ListLibrarySeries returns one page of the library's series sorted by name
// (limit<=0 returns all), each with its first four books as cover previews.
func (s *ABSMediaStore) ListLibrarySeries(ctx context.Context, libraryID int64, limit, offset int, access catalog.AccessFilter) ([]abs.SeriesSummary, int, error) {
	if limit <= 0 {
		limit = math.MaxInt32
	}
	return s.ListLibrarySeriesPage(ctx, libraryID, abs.SeriesQuery{Sort: absSortName, Limit: limit, Offset: offset}, access)
}

// seriesFilterKinds are the filter groups Audiobookshelf's series list
// applies (seriesFilters.getFilteredSeries); it ignores any other.
var seriesFilterKinds = map[abs.FilterKind]bool{
	abs.FilterGenres: true, abs.FilterTags: true, abs.FilterAuthors: true, abs.FilterProgress: true,
	abs.FilterNarrators: true, "publishers": true, abs.FilterLanguages: true,
}

// ListLibrarySeriesPage lists the library's series as Audiobookshelf's
// series list does: every series with a book the viewer may see in the
// library, single-book series included, filtered and sorted per q.
//
// Series have no table: a series is every audiobook_series row whose name
// matches case-insensitively (abs.SeriesID). The first query groups the
// visible books by that key, applies the filter as a per-series aggregate and
// picks the page; seriesBooks then reads the page's books in series order, so
// a page never aggregates book lists for series it does not return.
func (s *ABSMediaStore) ListLibrarySeriesPage(ctx context.Context, libraryID int64, q abs.SeriesQuery, access catalog.AccessFilter) ([]abs.SeriesSummary, int, error) {
	if s.Pool == nil {
		return []abs.SeriesSummary{}, 0, nil
	}
	args := []any{}
	argIdx := 1
	from := seriesBooksFrom(libraryID, access, &args, &argIdx, q.Sort == "totalDuration")
	having := seriesFilterHaving(q.Filter, newABSViewer(q.UserID, q.ProfileID), libraryID, access, &args, &argIdx)
	grouped := `SELECT LOWER(s.series_name) AS series_key, MIN(s.series_name) AS series_name, COUNT(*)::int AS num_books,
			MIN(mil.first_seen_at) AS added_at, MAX(s.updated_at) AS updated_at,
			MAX(mil.first_seen_at) AS last_added, MAX(mi.updated_at) AS last_updated,
			COALESCE(SUM(fs.duration_seconds), 0)::float8 AS total_duration
		` + from + `
		GROUP BY LOWER(s.series_name)` + having

	if q.Limit <= 0 {
		var total int
		if err := s.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM (`+grouped+`) g`, args...).Scan(&total); err != nil {
			return nil, 0, fmt.Errorf("abs_media_store: count series: %w", err)
		}
		return []abs.SeriesSummary{}, total, nil
	}
	pageSQL := `SELECT series_key, series_name, num_books, added_at, updated_at, total_duration, COUNT(*) OVER ()
		FROM (` + grouped + `) g
		ORDER BY ` + seriesListOrder(q.Sort, q.Desc) +
		fmt.Sprintf(` LIMIT $%d OFFSET $%d`, argIdx, argIdx+1)
	args = append(args, q.Limit, max(q.Offset, 0))
	page, total, err := s.scanSeriesPage(ctx, pageSQL, args)
	if err != nil {
		return nil, 0, fmt.Errorf("abs_media_store: list series: %w", err)
	}
	if len(page) == 0 && q.Offset > 0 {
		// Past the last page: the window count came back with no row.
		if err := s.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM (`+grouped+`) g`, args[:len(args)-2]...).Scan(&total); err != nil {
			return nil, 0, fmt.Errorf("abs_media_store: count series: %w", err)
		}
	}
	if err := s.seriesBooks(ctx, page, libraryID, access); err != nil {
		return nil, 0, err
	}
	return page, total, nil
}

// seriesFilterHaving renders the HAVING clause that applies an ABS filter to
// whole series: a series matches when one of its books does, or for the
// finished and not-started progress filters when every book does. A filter
// the series list does not honor renders nothing and binds no argument.
func seriesFilterHaving(f abs.Filter, viewer absViewer, libraryID int64, access catalog.AccessFilter, args *[]any, argIdx *int) string {
	if !seriesFilterKinds[f.Kind] {
		return ""
	}
	agg := "bool_or"
	if f.Kind == abs.FilterProgress {
		switch f.Value {
		case abs.ProgressFinished, abs.ProgressNotStarted:
			agg = "bool_and"
		case abs.ProgressInProgress, abs.ProgressNotFinished:
		default:
			return ""
		}
	}
	conds := []string{}
	appendAudiobookFilterConditions(abs.ItemsQuery{Filter: f}, viewer, libraryID, access, &conds, args, argIdx)
	if len(conds) == 0 {
		return ""
	}
	return " HAVING " + agg + "(" + strings.Join(conds, " AND ") + ")"
}

// seriesBooksFrom renders the FROM and WHERE of the per-book series rows: every
// audiobook_series row of a visible audiobook in the library, with the book's
// first-seen time there as mil.first_seen_at and, when withDuration is set,
// its length there as fs.duration_seconds.
func seriesBooksFrom(libraryID int64, access catalog.AccessFilter, args *[]any, argIdx *int, withDuration bool) string {
	conditions := []string{`mi.type = 'audiobook'`}
	from := `FROM audiobook_series s
		JOIN media_items mi ON mi.content_id = s.content_id`
	if libraryID != 0 {
		ph := fmt.Sprintf("$%d", *argIdx)
		*args = append(*args, int(libraryID))
		*argIdx = *argIdx + 1
		from += ` JOIN media_item_libraries mil ON mil.content_id = mi.content_id AND mil.media_folder_id = ` + ph
		if withDuration {
			from += ` LEFT JOIN audiobook_item_file_stats fs ON fs.content_id = mi.content_id AND fs.media_folder_id = ` + ph
		}
	} else {
		from += ` JOIN LATERAL (SELECT MIN(m.first_seen_at) AS first_seen_at FROM media_item_libraries m WHERE m.content_id = mi.content_id) mil ON TRUE`
		if withDuration {
			from += ` LEFT JOIN LATERAL (SELECT MAX(f.duration_seconds) AS duration_seconds FROM audiobook_item_file_stats f WHERE f.content_id = mi.content_id) fs ON TRUE`
		}
	}
	if !withDuration {
		from += ` LEFT JOIN LATERAL (SELECT NULL::bigint AS duration_seconds) fs ON TRUE`
	}
	appendAudiobookAccessConditions("mi", access, &conditions, args, argIdx)
	return from + ` WHERE ` + strings.Join(conditions, " AND ")
}

// seriesListOrder renders the ORDER BY for Audiobookshelf's series sort keys
// over the grouped series columns. Without a known key series keep the order
// they were added, as Audiobookshelf's unordered query returns them.
func seriesListOrder(sortBy string, desc bool) string {
	dir := sqlDirection(desc)
	tail := ", series_key " + dir
	switch sortBy {
	case absSortName:
		return "LOWER(series_name) " + dir + tail
	case "numBooks":
		return "num_books " + dir + tail
	case absSortAddedAt:
		return "added_at " + dir + tail
	case "totalDuration":
		return "total_duration " + dir + tail
	case "lastBookAdded":
		return "last_added " + dir + tail
	case "lastBookUpdated":
		return "last_updated " + dir + tail
	case "random":
		return "random()"
	default:
		return "added_at, series_key"
	}
}

func (s *ABSMediaStore) scanSeriesPage(ctx context.Context, sql string, args []any) ([]abs.SeriesSummary, int, error) {
	rows, err := s.Pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := make([]abs.SeriesSummary, 0, 64)
	total := 0
	for rows.Next() {
		var sum abs.SeriesSummary
		if err := rows.Scan(&sum.ID, &sum.Name, &sum.NumBooks, &sum.AddedAt, &sum.UpdatedAt, &sum.TotalDuration, &total); err != nil {
			return nil, 0, err
		}
		out = append(out, sum)
	}
	return out, total, rows.Err()
}

// seriesBooks fills BookIDs (every visible book in the library, in series
// order: series_index, books without one last) and the first four Books
// previews of each series on the page, in one query.
func (s *ABSMediaStore) seriesBooks(ctx context.Context, page []abs.SeriesSummary, libraryID int64, access catalog.AccessFilter) error {
	if len(page) == 0 {
		return nil
	}
	keys := make([]string, len(page))
	byKey := make(map[string]*abs.SeriesSummary, len(page))
	for i := range page {
		keys[i] = page[i].ID
		byKey[page[i].ID] = &page[i]
		page[i].BookIDs = []string{}
		page[i].Books = []abs.SeriesBookPreview{}
	}
	args := []any{keys}
	argIdx := 2
	scope := audiobookScope(libraryID, access, &args, &argIdx)
	// audiobook_series_name_lower (lower(series_name), series_index) serves
	// the key lookup and the order.
	rows, err := s.Pool.Query(ctx, `
		SELECT LOWER(s.series_name), s.content_id, mi.title, mi.updated_at
		FROM audiobook_series s
		JOIN media_items mi ON mi.content_id = s.content_id
		WHERE LOWER(s.series_name) = ANY($1) AND `+scope+`
		ORDER BY LOWER(s.series_name), s.series_index NULLS LAST, LOWER(mi.title), s.content_id`, args...)
	if err != nil {
		return fmt.Errorf("abs_media_store: series books: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var p abs.SeriesBookPreview
		if err := rows.Scan(&key, &p.ContentID, &p.Title, &p.UpdatedAt); err != nil {
			return fmt.Errorf("abs_media_store: scan series book: %w", err)
		}
		sum := byKey[key]
		if sum == nil {
			continue
		}
		sum.BookIDs = append(sum.BookIDs, p.ContentID)
		if len(sum.Books) < 4 {
			sum.Books = append(sum.Books, p)
		}
	}
	return rows.Err()
}

// GetAuthorByID looks up the author by people.id and returns the row plus
// the audiobooks the viewer may see that they wrote, most recently added
// first (Audiobookshelf's author page order). A person who wrote no such
// book is not found, so a name the viewer cannot reach does not leak.
func (s *ABSMediaStore) GetAuthorByID(ctx context.Context, authorID string, access catalog.AccessFilter) (abs.Author, error) {
	if s.Pool == nil {
		return abs.Author{}, abs.ErrNotFound
	}
	id, err := strconv.ParseInt(authorID, 10, 64)
	if err != nil {
		return abs.Author{}, abs.ErrNotFound
	}
	author := abs.Author{ID: authorID}
	row := s.Pool.QueryRow(ctx, `SELECT name, photo_path, bio, created_at, updated_at FROM people WHERE id = $1`, id)
	if err := row.Scan(&author.Name, &author.PosterPath, &author.Description, &author.AddedAt, &author.UpdatedAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return abs.Author{}, abs.ErrNotFound
		}
		return abs.Author{}, fmt.Errorf("abs_media_store: get author: %w", err)
	}
	conditions := []string{`ip.person_id = $1`, `ip.kind = ` + strconv.Itoa(int(models.PersonKindAuthor)), `mi.type = 'audiobook'`}
	args := []any{id}
	argIdx := 2
	appendAudiobookAccessConditions("mi", access, &conditions, &args, &argIdx)
	allowed := fmt.Sprintf("$%d", argIdx)
	args = append(args, access.AllowedLibraryIDs)
	items, err := s.listAudiobookIDs(ctx, `
		SELECT mi.content_id
		FROM item_people ip
		JOIN media_items mi ON mi.content_id = ip.content_id
		WHERE `+strings.Join(conditions, " AND ")+`
		ORDER BY (SELECT MIN(m.first_seen_at) FROM media_item_libraries m
		          WHERE m.content_id = mi.content_id
		            AND (`+allowed+`::int[] IS NULL OR m.media_folder_id = ANY(`+allowed+`))) DESC NULLS LAST,
		         mi.content_id`, args, access, 0)
	if err != nil {
		return abs.Author{}, fmt.Errorf("abs_media_store: get author books: %w", err)
	}
	if len(items) == 0 {
		return abs.Author{}, abs.ErrNotFound
	}
	author.Books = items
	return author, nil
}

// GetSeriesByName looks up a series by ID or name, case-insensitively, plus
// the books in it the viewer may see. A series with no such book is not
// found, so its name does not leak. The display name is the one the series
// list shows: the lowest spelling among the visible books.
func (s *ABSMediaStore) GetSeriesByName(ctx context.Context, seriesName string, access catalog.AccessFilter) (abs.Series, error) {
	if s.Pool == nil {
		return abs.Series{}, abs.ErrNotFound
	}
	conditions := []string{`LOWER(asx.series_name) = LOWER($1)`, `mi.type = 'audiobook'`}
	args := []any{seriesName}
	argIdx := 2
	appendAudiobookAccessConditions("mi", access, &conditions, &args, &argIdx)
	where := strings.Join(conditions, " AND ")
	allowed := fmt.Sprintf("$%d", argIdx)
	var canonicalName, key *string
	var addedAt, updatedAt *time.Time
	if err := s.Pool.QueryRow(ctx, `
		SELECT MIN(asx.series_name), LOWER(MIN(asx.series_name)), MIN(seen.first_seen_at), MAX(asx.updated_at)
		FROM audiobook_series asx
		JOIN media_items mi ON mi.content_id = asx.content_id
		LEFT JOIN LATERAL (
			SELECT MIN(m.first_seen_at) AS first_seen_at FROM media_item_libraries m
			WHERE m.content_id = mi.content_id
			  AND (`+allowed+`::int[] IS NULL OR m.media_folder_id = ANY(`+allowed+`))
		) seen ON TRUE
		WHERE `+where, append(append([]any(nil), args...), access.AllowedLibraryIDs)...).Scan(&canonicalName, &key, &addedAt, &updatedAt); err != nil {
		return abs.Series{}, fmt.Errorf("abs_media_store: get series: %w", err)
	}
	if canonicalName == nil {
		return abs.Series{}, abs.ErrNotFound
	}
	items, err := s.listAudiobookIDs(ctx, `
		SELECT mi.content_id
		FROM audiobook_series asx
		JOIN media_items mi ON mi.content_id = asx.content_id
		WHERE `+where+`
		ORDER BY asx.series_index NULLS LAST, LOWER(mi.title), mi.content_id`, args, access, 0)
	if err != nil {
		return abs.Series{}, fmt.Errorf("abs_media_store: get series books: %w", err)
	}
	out := abs.Series{ID: *key, Name: *canonicalName, Books: items}
	if addedAt != nil {
		out.AddedAt = *addedAt
	}
	if updatedAt != nil {
		out.UpdatedAt = *updatedAt
	}
	return out, nil
}

// likeContains and likePrefix build ILIKE patterns that match term literally.
func likeContains(term string) string { return "%" + escapeLike(term) + "%" }
func likePrefix(term string) string   { return escapeLike(term) + "%" }

func escapeLike(term string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(term)
}

// audiobookScope renders the library and access predicates on media_items mi
// shared by the ABS aggregate lists, starting at $argIdx.
func audiobookScope(libraryID int64, access catalog.AccessFilter, args *[]any, argIdx *int) string {
	conditions := []string{`mi.type = 'audiobook'`}
	if libraryID != 0 {
		conditions = append(conditions, fmt.Sprintf(`EXISTS (
			SELECT 1 FROM media_item_libraries mil
			WHERE mil.content_id = mi.content_id AND mil.media_folder_id = $%d
		)`, *argIdx))
		*args = append(*args, int(libraryID))
		*argIdx = *argIdx + 1
	}
	appendAudiobookAccessConditions("mi", access, &conditions, args, argIdx)
	return strings.Join(conditions, " AND ")
}

// SearchLibraryAuthors returns up to limit authors of books the viewer may
// see in the library whose name contains term, name-prefix matches first.
// The name match runs on idx_people_name_trgm, so every author is reachable
// however large the library.
func (s *ABSMediaStore) SearchLibraryAuthors(ctx context.Context, libraryID int64, term string, limit int, access catalog.AccessFilter) ([]abs.AuthorSummary, error) {
	if s.Pool == nil || strings.TrimSpace(term) == "" {
		return []abs.AuthorSummary{}, nil
	}
	args := []any{likeContains(term), likePrefix(term)}
	argIdx := 3
	scope := audiobookScope(libraryID, access, &args, &argIdx)
	args = append(args, limit)
	out, err := s.queryAuthorSummaries(ctx, `
		SELECT p.id, p.name, COUNT(DISTINCT mi.content_id)::int, COALESCE(p.photo_path, '') <> '',
			p.bio, p.created_at, p.updated_at
		FROM people p
		JOIN item_people ip ON ip.person_id = p.id AND ip.kind = `+strconv.Itoa(int(models.PersonKindAuthor))+`
		JOIN media_items mi ON mi.content_id = ip.content_id
		WHERE p.name ILIKE $1 AND `+scope+`
		GROUP BY p.id
		ORDER BY (p.name ILIKE $2) DESC, LOWER(p.name), p.id
		LIMIT $`+strconv.Itoa(argIdx), args...)
	if err != nil {
		return nil, fmt.Errorf("abs_media_store: search authors: %w", err)
	}
	return out, nil
}

// SearchLibrarySeries returns up to limit series with a book the viewer may
// see in the library whose name contains term, name-prefix matches first,
// grouped by abs.SeriesID like the series list, single-book series included.
// Each carries every visible book ID. The name match runs on
// idx_audiobook_series_name_trgm.
func (s *ABSMediaStore) SearchLibrarySeries(ctx context.Context, libraryID int64, term string, limit int, access catalog.AccessFilter) ([]abs.SeriesSummary, error) {
	if s.Pool == nil || strings.TrimSpace(term) == "" {
		return []abs.SeriesSummary{}, nil
	}
	args := []any{likeContains(term), likePrefix(term)}
	argIdx := 3
	from := seriesBooksFrom(libraryID, access, &args, &argIdx, false)
	args = append(args, limit)
	page, _, err := s.scanSeriesPage(ctx, `
		SELECT LOWER(s.series_name), MIN(s.series_name), COUNT(*)::int,
			MIN(mil.first_seen_at), MAX(s.updated_at), 0::float8, 0
		`+from+` AND s.series_name ILIKE $1
		GROUP BY LOWER(s.series_name)
		ORDER BY (MIN(s.series_name) ILIKE $2) DESC, LOWER(s.series_name)
		LIMIT $`+strconv.Itoa(argIdx), args)
	if err != nil {
		return nil, fmt.Errorf("abs_media_store: search series: %w", err)
	}
	if err := s.seriesBooks(ctx, page, libraryID, access); err != nil {
		return nil, err
	}
	return page, nil
}

// SearchLibraryNarrators returns up to limit narrator names of books the
// viewer may see in the library that contain term, name-prefix matches
// first, with their number of such books. The match runs on
// idx_people_name_trgm.
func (s *ABSMediaStore) SearchLibraryNarrators(ctx context.Context, libraryID int64, term string, limit int, access catalog.AccessFilter) ([]abs.NameCount, error) {
	if s.Pool == nil || strings.TrimSpace(term) == "" {
		return []abs.NameCount{}, nil
	}
	args := []any{likeContains(term), likePrefix(term)}
	argIdx := 3
	scope := audiobookScope(libraryID, access, &args, &argIdx)
	args = append(args, limit)
	return s.queryNameCounts(ctx, "search narrators", `
		SELECT p.name, COUNT(DISTINCT mi.content_id)::int
		FROM people p
		JOIN item_people ip ON ip.person_id = p.id AND ip.kind = `+strconv.Itoa(int(models.PersonKindNarrator))+`
		JOIN media_items mi ON mi.content_id = ip.content_id
		WHERE p.name ILIKE $1 AND `+scope+`
		GROUP BY p.name
		ORDER BY (p.name ILIKE $2) DESC, LOWER(p.name)
		LIMIT $`+strconv.Itoa(argIdx), args...)
}

// SearchLibraryGenres returns up to limit genres of books the viewer may see
// in the library that contain term, most-used first, with their number of
// such books.
func (s *ABSMediaStore) SearchLibraryGenres(ctx context.Context, libraryID int64, term string, limit int, access catalog.AccessFilter) ([]abs.NameCount, error) {
	if s.Pool == nil || strings.TrimSpace(term) == "" {
		return []abs.NameCount{}, nil
	}
	args := []any{likeContains(term)}
	argIdx := 2
	scope := audiobookScope(libraryID, access, &args, &argIdx)
	args = append(args, limit)
	return s.queryNameCounts(ctx, "search genres", `
		SELECT g.genre, COUNT(*)::int
		FROM media_items mi
		CROSS JOIN LATERAL unnest(mi.genres) AS g(genre)
		WHERE g.genre ILIKE $1 AND `+scope+`
		GROUP BY g.genre
		ORDER BY COUNT(*) DESC, LOWER(g.genre)
		LIMIT $`+strconv.Itoa(argIdx), args...)
}

func (s *ABSMediaStore) queryNameCounts(ctx context.Context, what, sql string, args ...any) ([]abs.NameCount, error) {
	rows, err := s.Pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("abs_media_store: %s: %w", what, err)
	}
	defer rows.Close()
	out := []abs.NameCount{}
	for rows.Next() {
		var nc abs.NameCount
		if err := rows.Scan(&nc.Name, &nc.Count); err != nil {
			return nil, fmt.Errorf("abs_media_store: %s scan: %w", what, err)
		}
		out = append(out, nc)
	}
	return out, rows.Err()
}

// GetMediaFilesForAudiobooks reads the files of several books in one query,
// each book's files in presentation order like GetMediaFiles. The caller has
// already authorized the books; the files are filtered by access as there.
func (s *ABSMediaStore) GetMediaFilesForAudiobooks(ctx context.Context, contentIDs []string, access catalog.AccessFilter) (map[string][]*models.MediaFile, error) {
	if len(contentIDs) == 0 || s.Files == nil {
		return map[string][]*models.MediaFile{}, nil
	}
	grouped, err := s.Files.ListByContentIDsPresentation(ctx, contentIDs)
	if err != nil {
		return nil, fmt.Errorf("abs_media_store: get media files: %w", err)
	}
	for id, files := range grouped {
		grouped[id] = catalog.FilterMediaFilesByAccess(files, access)
	}
	return grouped, nil
}

// HiddenEbooks implements abs.MediaStore.
func (s *ABSMediaStore) HiddenEbooks(ctx context.Context, paths []string, access catalog.AccessFilter) (map[string]bool, error) {
	conditions, args := catalog.MediaFileAccessSQL("mf", access, []any{paths})
	rows, err := s.Pool.Query(ctx, `
		SELECT mf.file_path, mf.content_id, `+strings.Join(conditions, " AND ")+`
		FROM media_files mf JOIN media_items mi ON mi.content_id = mf.content_id
		WHERE mf.file_path = ANY($1) AND mi.type = 'ebook'`, args...)
	if err != nil {
		return nil, fmt.Errorf("abs_media_store: read ebooks beside an audiobook: %w", err)
	}
	type ebook struct {
		Path, ContentID string
		Allowed         bool
	}
	ebooks, err := pgx.CollectRows(rows, pgx.RowToStructByPos[ebook])
	if err != nil {
		return nil, fmt.Errorf("abs_media_store: read ebooks beside an audiobook: %w", err)
	}
	ids := make([]string, len(ebooks))
	for i, e := range ebooks {
		ids[i] = e.ContentID
	}
	visible, err := s.Items.EnsureAccessibleIDs(ctx, ids, access)
	if err != nil {
		return nil, fmt.Errorf("abs_media_store: check ebooks beside an audiobook: %w", err)
	}
	hidden := make(map[string]bool, len(ebooks))
	for _, e := range ebooks {
		hidden[e.Path] = !e.Allowed || !visible[e.ContentID]
	}
	return hidden, nil
}

// AudiobooksInLibrary reports which of contentIDs are audiobooks in the
// library the viewer may see.
func (s *ABSMediaStore) AudiobooksInLibrary(ctx context.Context, libraryID int64, contentIDs []string, access catalog.AccessFilter) (map[string]bool, error) {
	out := map[string]bool{}
	if len(contentIDs) == 0 || s.Pool == nil {
		return out, nil
	}
	args := []any{contentIDs}
	argIdx := 2
	scope := audiobookScope(libraryID, access, &args, &argIdx)
	rows, err := s.Pool.Query(ctx, `SELECT mi.content_id FROM media_items mi WHERE mi.content_id = ANY($1) AND `+scope, args...)
	if err != nil {
		return nil, fmt.Errorf("abs_media_store: audiobooks in library: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("abs_media_store: audiobooks in library: %w", err)
	}
	for _, id := range ids {
		out[id] = true
	}
	return out, nil
}

// FinishedAudiobooks reports which of contentIDs the profile has finished.
// A user ID that is not an integer has finished nothing.
func (s *ABSMediaStore) FinishedAudiobooks(ctx context.Context, userID, profileID string, contentIDs []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(contentIDs) == 0 || s.Pool == nil {
		return out, nil
	}
	viewer := newABSViewer(userID, profileID)
	rows, err := s.Pool.Query(ctx, `
		SELECT media_item_id FROM user_watch_progress
		WHERE user_id = $1 AND profile_id = $2 AND media_item_id = ANY($3) AND completed`,
		viewer.userID, viewer.profileID, contentIDs)
	if err != nil {
		return nil, fmt.Errorf("abs_media_store: finished audiobooks: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("abs_media_store: finished audiobooks: %w", err)
	}
	for _, id := range ids {
		out[id] = true
	}
	return out, nil
}

// AudiobookPosterPath reads one audiobook's poster column. Like the full
// lookup it replaces on the cover route, it applies no access filter.
func (s *ABSMediaStore) AudiobookPosterPath(ctx context.Context, contentID string) (string, error) {
	if s.Pool == nil {
		return "", abs.ErrNotFound
	}
	var poster string
	err := s.Pool.QueryRow(ctx, `
		SELECT COALESCE(poster_path, '') FROM media_items
		WHERE content_id = $1 AND type = 'audiobook'`, contentID).Scan(&poster)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", abs.ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("abs_media_store: audiobook poster: %w", err)
	}
	return poster, nil
}

// AuthorPhotoPath reads the photo path of a person credited as the author of
// an audiobook. Anyone else, such as a film's cast, is not found: the author
// image route needs no sign-in.
func (s *ABSMediaStore) AuthorPhotoPath(ctx context.Context, authorID string) (string, error) {
	id, err := strconv.ParseInt(authorID, 10, 64)
	if err != nil || s.Pool == nil {
		return "", abs.ErrNotFound
	}
	var photo string
	err = s.Pool.QueryRow(ctx, `
		SELECT COALESCE(p.photo_path, '') FROM people p
		WHERE p.id = $1 AND EXISTS (
			SELECT 1 FROM item_people ip JOIN media_items mi ON mi.content_id = ip.content_id
			WHERE ip.person_id = p.id AND ip.kind = `+strconv.Itoa(int(models.PersonKindAuthor))+` AND mi.type = 'audiobook'
		)`, id).Scan(&photo)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", abs.ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("abs_media_store: author photo: %w", err)
	}
	return photo, nil
}
