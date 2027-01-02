package audiobooks

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// The ABS library aggregates: filter data, narrators, stats, and the Home
// shelves that are not a filtered items list. Each reads the books the viewer
// may see in the library (audiobookScope), so a restricted profile never
// learns about a book it cannot open.

var errNoPool = errors.New("abs_media_store: no pgx pool")

// absRecentWindow is how far back ABS looks for its "recent" shelves.
const absRecentWindow = `now() - interval '60 days'`

// absFilterDataTTL bounds how stale a library's filter menu may be. ABS keeps
// its filter data up to 30 minutes; clients load it whenever they open a
// library, and on a large library it reads every book.
const (
	absFilterDataTTL          = 5 * time.Minute
	maxFilterDataCacheEntries = 256
)

type absFilterDataEntry struct {
	fd  abs.FilterData
	exp time.Time
}

// LibraryFilterData aggregates the values a library's filter menu offers,
// stamped with when it was loaded and kept for absFilterDataTTL per library
// and access. Silo keeps no tags, so that list is empty; a book with issues
// is one with no active file in the library (see the issues filter).
func (s *ABSMediaStore) LibraryFilterData(ctx context.Context, libraryID int64, access catalog.AccessFilter) (abs.FilterData, error) {
	if s.Pool == nil {
		return abs.FilterData{}, errNoPool
	}
	args := []any{}
	argIdx := 1
	scope := audiobookScope(libraryID, access, &args, &argIdx)
	nextArg := sqlArgAdder(&args, &argIdx)
	issueScope := absFolderScope("fs.media_folder_id", libraryID, access, nextArg)
	sharedFiles := absSharedFiles(libraryID, access, nextArg)
	key := scope + "\x1f" + fmt.Sprintf("%v", args)
	if fd, ok := s.cachedFilterData(key, time.Now()); ok {
		return fd, nil
	}
	ch := s.filterDataFlight.DoChan(key, func() (any, error) {
		now := time.Now()
		if fd, ok := s.cachedFilterData(key, now); ok {
			return fd, nil
		}
		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		fd, err := s.loadFilterData(loadCtx, scope, issueScope, sharedFiles, args)
		if err != nil {
			return abs.FilterData{}, err
		}
		fd.LoadedAt = now.UnixMilli()
		s.storeFilterData(key, fd, now)
		return fd, nil
	})
	select {
	case <-ctx.Done():
		return abs.FilterData{}, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return abs.FilterData{}, res.Err
		}
		fd, ok := res.Val.(abs.FilterData)
		if !ok {
			return abs.FilterData{}, errors.New("abs_media_store: unexpected filter data result")
		}
		return cloneFilterData(fd), nil
	}
}

func (s *ABSMediaStore) cachedFilterData(key string, now time.Time) (abs.FilterData, bool) {
	s.filterDataMu.Lock()
	defer s.filterDataMu.Unlock()
	entry, ok := s.filterDataCache[key]
	if !ok || !now.Before(entry.exp) {
		return abs.FilterData{}, false
	}
	return cloneFilterData(entry.fd), true
}

func (s *ABSMediaStore) storeFilterData(key string, fd abs.FilterData, now time.Time) {
	s.filterDataMu.Lock()
	defer s.filterDataMu.Unlock()
	if s.filterDataCache == nil {
		s.filterDataCache = make(map[string]absFilterDataEntry)
	}
	for k, e := range s.filterDataCache {
		if !now.Before(e.exp) {
			delete(s.filterDataCache, k)
		}
	}
	for len(s.filterDataCache) >= maxFilterDataCacheEntries {
		oldestKey := ""
		var oldestExp time.Time
		for k, e := range s.filterDataCache {
			if oldestKey == "" || e.exp.Before(oldestExp) {
				oldestKey, oldestExp = k, e.exp
			}
		}
		if oldestKey == "" {
			break
		}
		delete(s.filterDataCache, oldestKey)
	}
	s.filterDataCache[key] = absFilterDataEntry{fd: fd, exp: now.Add(absFilterDataTTL)}
}

// cloneFilterData copies the lists, which callers sort in place.
func cloneFilterData(fd abs.FilterData) abs.FilterData {
	fd.Authors, fd.Series = slices.Clone(fd.Authors), slices.Clone(fd.Series)
	fd.Genres, fd.Tags, fd.Narrators = slices.Clone(fd.Genres), slices.Clone(fd.Tags), slices.Clone(fd.Narrators)
	fd.Languages, fd.Publishers, fd.PublishedDecades = slices.Clone(fd.Languages), slices.Clone(fd.Publishers), slices.Clone(fd.PublishedDecades)
	return fd
}

func (s *ABSMediaStore) loadFilterData(ctx context.Context, scope, issueScope, sharedFiles string, args []any) (abs.FilterData, error) {
	fd := abs.FilterData{
		Authors: []abs.NamedID{}, Genres: []string{}, Tags: []string{}, Series: []abs.NamedID{}, Narrators: []string{},
		Languages: []string{}, Publishers: []string{}, PublishedDecades: []string{},
	}
	var authorIDs []int64
	var authorNames, seriesIDs, seriesNames []string
	err := s.Pool.QueryRow(ctx, `
		WITH books AS MATERIALIZED (
			SELECT mi.content_id, mi.genres, mi.year, `+audiobookPublisherSQL+` AS publisher, `+audiobookLanguageSQL+` AS language,
				fs.content_id IS NULL AND NOT EXISTS (SELECT 1`+sharedFiles+`) AS has_issue
			FROM media_items mi
			LEFT JOIN (SELECT DISTINCT fs.content_id FROM audiobook_item_file_stats fs WHERE `+issueScope+`) fs ON fs.content_id = mi.content_id
			WHERE `+scope+`
		), authors AS (
			SELECT DISTINCT p.id, p.name
			FROM books b JOIN item_people ip ON ip.content_id = b.content_id AND ip.kind = `+strconv.Itoa(int(models.PersonKindAuthor))+`
			JOIN people p ON p.id = ip.person_id
		), series AS (
			SELECT LOWER(asx.series_name) AS id, MIN(asx.series_name) AS name
			FROM books b JOIN audiobook_series asx ON asx.content_id = b.content_id
			GROUP BY LOWER(asx.series_name)
		)
		SELECT
			(SELECT COUNT(*) FROM books)::int,
			(SELECT COUNT(*) FROM books WHERE has_issue)::int,
			ARRAY(SELECT DISTINCT g FROM books, unnest(books.genres) g WHERE g <> ''),
			ARRAY(SELECT DISTINCT publisher FROM books WHERE COALESCE(publisher, '') <> ''),
			ARRAY(SELECT DISTINCT language FROM books WHERE language <> ''),
			ARRAY(SELECT DISTINCT ((year / 10) * 10)::text FROM books WHERE year > 0 AND year < 3000),
			ARRAY(SELECT DISTINCT p.name FROM books b
				JOIN item_people ip ON ip.content_id = b.content_id AND ip.kind = `+strconv.Itoa(int(models.PersonKindNarrator))+`
				JOIN people p ON p.id = ip.person_id),
			-- One aggregate per list keeps IDs and names aligned; the
			-- handler sorts them.
			COALESCE(a.ids, '{}'), COALESCE(a.names, '{}'), COALESCE(s.ids, '{}'), COALESCE(s.names, '{}')
		FROM (SELECT array_agg(id) AS ids, array_agg(name) AS names FROM authors) a,
			(SELECT array_agg(id) AS ids, array_agg(name) AS names FROM series) s`, args...).Scan(
		&fd.BookCount, &fd.NumIssues, &fd.Genres, &fd.Publishers, &fd.Languages, &fd.PublishedDecades, &fd.Narrators,
		&authorIDs, &authorNames, &seriesIDs, &seriesNames)
	if err != nil {
		return fd, fmt.Errorf("abs_media_store: filter data: %w", err)
	}
	for i, id := range authorIDs {
		fd.Authors = append(fd.Authors, abs.NamedID{ID: strconv.FormatInt(id, 10), Name: authorNames[i]})
	}
	for i, id := range seriesIDs {
		fd.Series = append(fd.Series, abs.NamedID{ID: id, Name: seriesNames[i]})
	}
	fd.AuthorCount, fd.SeriesCount = len(fd.Authors), len(fd.Series)
	return fd, nil
}

// ListLibraryNarrators returns each narrator credited on the library's books
// with how many books they read, unsorted.
func (s *ABSMediaStore) ListLibraryNarrators(ctx context.Context, libraryID int64, access catalog.AccessFilter) ([]abs.NarratorSummary, error) {
	if s.Pool == nil {
		return nil, errNoPool
	}
	args := []any{}
	argIdx := 1
	scope := audiobookScope(libraryID, access, &args, &argIdx)
	rows, err := s.Pool.Query(ctx, `
		SELECT name, COUNT(*)::int FROM (
			SELECT DISTINCT p.name, mi.content_id
			FROM media_items mi
			JOIN item_people ip ON ip.content_id = mi.content_id AND ip.kind = `+strconv.Itoa(int(models.PersonKindNarrator))+`
			JOIN people p ON p.id = ip.person_id
			WHERE `+scope+` AND p.name <> ''
		) n
		GROUP BY name`, args...)
	if err != nil {
		return nil, fmt.Errorf("abs_media_store: list narrators: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (abs.NarratorSummary, error) {
		var n abs.NarratorSummary
		err := row.Scan(&n.Name, &n.NumBooks)
		return n, err
	})
}

// LibraryTotals sums the library's visible books as ABS getBookLibraryStats
// does: their active files' size and duration, their audio file count, and
// how many there are.
func (s *ABSMediaStore) LibraryTotals(ctx context.Context, libraryID int64, access catalog.AccessFilter) (abs.LibraryTotals, error) {
	var t abs.LibraryTotals
	if s.Pool == nil {
		return t, errNoPool
	}
	args := []any{}
	argIdx := 1
	scope := audiobookScope(libraryID, access, &args, &argIdx)
	nextArg := sqlArgAdder(&args, &argIdx)
	sizeScope := absFolderScope("mf.media_folder_id", libraryID, access, nextArg)
	statsScope := absFolderScope("fs.media_folder_id", libraryID, access, nextArg)
	err := s.Pool.QueryRow(ctx, `
		SELECT COUNT(*)::bigint,
			COALESCE(SUM(sz.size), 0)::bigint,
			COALESCE(SUM(fs.duration), 0)::float8,
			COALESCE(SUM(fs.files), 0)::bigint
		FROM media_items mi
		LEFT JOIN (
			SELECT mf.content_id, SUM(mf.file_size) AS size FROM media_files mf
			WHERE mf.missing_since IS NULL AND `+sizeScope+` GROUP BY mf.content_id
		) sz ON sz.content_id = mi.content_id
		LEFT JOIN (
			SELECT fs.content_id, SUM(fs.duration_seconds) AS duration, SUM(fs.active_file_count) AS files
			FROM audiobook_item_file_stats fs WHERE `+statsScope+` GROUP BY fs.content_id
		) fs ON fs.content_id = mi.content_id
		WHERE `+scope, args...).Scan(&t.TotalItems, &t.TotalSize, &t.TotalDuration, &t.NumAudioFiles)
	if err != nil {
		return t, fmt.Errorf("abs_media_store: library totals: %w", err)
	}
	return t, nil
}

// LibraryStats aggregates the library's totals and top lists. A book's size
// is the sum of its active files in the library; its duration and track count
// come from the file stats the scanner keeps.
func (s *ABSMediaStore) LibraryStats(ctx context.Context, libraryID int64, access catalog.AccessFilter) (abs.LibraryStats, error) {
	st := abs.LibraryStats{
		LargestItems: []abs.StatsItemSize{}, AuthorsWithCount: []abs.StatsAuthor{},
		GenresWithCount: []abs.StatsGenre{}, LongestItems: []abs.StatsItemLength{},
	}
	if s.Pool == nil {
		return st, errNoPool
	}
	args := []any{}
	argIdx := 1
	scope := audiobookScope(libraryID, access, &args, &argIdx)
	nextArg := sqlArgAdder(&args, &argIdx)
	sizeScope := absFolderScope("mf.media_folder_id", libraryID, access, nextArg)
	statsScope := absFolderScope("fs.media_folder_id", libraryID, access, nextArg)
	rows, err := s.Pool.Query(ctx, `
		WITH books AS MATERIALIZED (
			SELECT mi.content_id, mi.title, mi.genres, COALESCE(sz.size, 0)::bigint AS size,
				COALESCE(fs.duration, 0)::float8 AS duration, COALESCE(fs.files, 0)::int AS files
			FROM media_items mi
			LEFT JOIN (
				SELECT mf.content_id, SUM(mf.file_size) AS size FROM media_files mf
				WHERE mf.missing_since IS NULL AND `+sizeScope+` GROUP BY mf.content_id
			) sz ON sz.content_id = mi.content_id
			LEFT JOIN (
				SELECT fs.content_id, SUM(fs.duration_seconds) AS duration, SUM(fs.active_file_count) AS files
				FROM audiobook_item_file_stats fs WHERE `+statsScope+` GROUP BY fs.content_id
			) fs ON fs.content_id = mi.content_id
			WHERE `+scope+`
		), authors AS (
			SELECT p.id, p.name, COUNT(DISTINCT b.content_id)::int AS books
			FROM books b JOIN item_people ip ON ip.content_id = b.content_id AND ip.kind = `+strconv.Itoa(int(models.PersonKindAuthor))+`
			JOIN people p ON p.id = ip.person_id
			GROUP BY p.id, p.name
		)
		-- One row per list entry, tagged by list; the totals ride on the
		-- 'total' row.
		SELECT 'total', '', '', COUNT(*)::bigint, COALESCE(SUM(size), 0)::bigint, COALESCE(SUM(duration), 0)::float8, COALESCE(SUM(files), 0)::bigint FROM books
		UNION ALL
		SELECT 'authors', '', '', COUNT(*)::bigint, 0, 0, 0 FROM authors
		UNION ALL
		(SELECT 'largest', content_id, title, 0, size, 0, 0 FROM books ORDER BY size DESC, content_id LIMIT 10)
		UNION ALL
		(SELECT 'longest', content_id, title, 0, 0, duration, 0 FROM books ORDER BY duration DESC, content_id LIMIT 10)
		UNION ALL
		(SELECT 'author', id::text, name, books, 0, 0, 0 FROM authors ORDER BY books DESC, name, id LIMIT 10)
		UNION ALL
		(SELECT 'genre', '', g, COUNT(*)::bigint, 0, 0, 0 FROM books, unnest(books.genres) g WHERE g <> '' GROUP BY g ORDER BY COUNT(*) DESC, g)`,
		args...)
	if err != nil {
		return st, fmt.Errorf("abs_media_store: library stats: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			kind, id, name   string
			count, size, num int64
			duration         float64
		)
		if err := rows.Scan(&kind, &id, &name, &count, &size, &duration, &num); err != nil {
			return st, fmt.Errorf("abs_media_store: scan library stats: %w", err)
		}
		switch kind {
		case "total":
			st.TotalItems, st.TotalSize, st.TotalDuration, st.NumAudioTracks = int(count), size, duration, int(num)
		case "authors":
			st.TotalAuthors = int(count)
		case "largest":
			st.LargestItems = append(st.LargestItems, abs.StatsItemSize{ID: id, Title: name, Size: size})
		case "longest":
			st.LongestItems = append(st.LongestItems, abs.StatsItemLength{ID: id, Title: name, Duration: duration})
		case "author":
			st.AuthorsWithCount = append(st.AuthorsWithCount, abs.StatsAuthor{ID: id, Name: name, Count: int(count)})
		case "genre":
			st.GenresWithCount = append(st.GenresWithCount, abs.StatsGenre{Genre: name, Count: int(count)})
		}
	}
	if err := rows.Err(); err != nil {
		return st, fmt.Errorf("abs_media_store: iterate library stats: %w", err)
	}
	st.TotalGenres = len(st.GenresWithCount)
	return st, nil
}

// ListContinueSeriesShelf follows ABS getContinueSeriesLibraryItems: a series
// qualifies when the profile has finished at least one of its books, has
// another left to finish, is partway through none, and was not removed from
// the shelf (seriesHideFromContinueListening). Its entry is the first
// unfinished book by sequence. The candidates start from the profile's
// finished books, so a large library is not scanned series by series.
func (s *ABSMediaStore) ListContinueSeriesShelf(ctx context.Context, libraryID int64, userID, profileID string, limit int, access catalog.AccessFilter) ([]abs.ContinueSeriesEntry, int, error) {
	if s.Pool == nil {
		return nil, 0, errNoPool
	}
	viewer := newABSViewer(userID, profileID)
	args := []any{viewer.userID, viewer.profileID, limit}
	argIdx := 4
	scope := audiobookScope(libraryID, access, &args, &argIdx)
	rows, err := s.Pool.Query(ctx, `
		WITH wp AS MATERIALIZED (
			SELECT media_item_id, position_seconds, completed, updated_at
			FROM user_watch_progress WHERE user_id = $1 AND profile_id = $2
		), touched AS (
			SELECT DISTINCT LOWER(asx.series_name) AS skey
			FROM wp JOIN audiobook_series asx ON asx.content_id = wp.media_item_id
			WHERE wp.completed
				AND LOWER(asx.series_name) NOT IN (
					SELECT series_id FROM abs_hidden_continue_series WHERE user_id = $1 AND profile_id = $2)
		), books AS MATERIALIZED (
			SELECT t.skey, asx.series_name, asx.series_index, mi.content_id, `+audiobookTitleKey+` AS title_key,
				COALESCE(wp.completed, FALSE) AS completed, COALESCE(wp.position_seconds, 0) AS position, wp.updated_at
			FROM touched t
			JOIN audiobook_series asx ON LOWER(asx.series_name) = t.skey
			JOIN media_items mi ON mi.content_id = asx.content_id
			LEFT JOIN wp ON wp.media_item_id = mi.content_id
			WHERE `+scope+`
		), series AS (
			SELECT skey, MIN(series_name) AS name, MAX(updated_at) AS recent
			FROM books GROUP BY skey
			HAVING bool_or(completed) AND bool_or(NOT completed) AND NOT bool_or(NOT completed AND position > 0)
		)
		SELECT s.skey, s.name, nb.content_id, COALESCE(nb.series_index::text, ''), COUNT(*) OVER ()::int
		FROM series s
		JOIN LATERAL (
			SELECT b.content_id, b.series_index FROM books b
			WHERE b.skey = s.skey AND NOT b.completed
			ORDER BY b.series_index ASC NULLS LAST, b.title_key, b.content_id
			LIMIT 1
		) nb ON TRUE
		ORDER BY s.recent DESC NULLS LAST, s.skey
		LIMIT $3`, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("abs_media_store: continue series: %w", err)
	}
	type row struct{ key, name, id, sequence string }
	var found []row
	total := 0
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.key, &r.name, &r.id, &r.sequence, &total); err != nil {
			rows.Close()
			return nil, 0, fmt.Errorf("abs_media_store: scan continue series: %w", err)
		}
		found = append(found, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("abs_media_store: iterate continue series: %w", err)
	}
	ids := make([]string, len(found))
	for i, r := range found {
		ids[i] = r.id
	}
	items, err := s.loadListing(ctx, ids, access, libraryID)
	if err != nil {
		return nil, 0, err
	}
	byID := make(map[string]*models.MediaItem, len(items))
	for _, it := range items {
		byID[it.ContentID] = it
	}
	out := make([]abs.ContinueSeriesEntry, 0, len(found))
	for _, r := range found {
		if it, ok := byID[r.id]; ok {
			out = append(out, abs.ContinueSeriesEntry{Item: it, SeriesID: r.key, SeriesName: r.name, Sequence: absSequence(r.sequence)})
		}
	}
	return out, total, nil
}

// ListRecentSeriesShelf follows ABS getSeriesMostRecentlyAdded: series whose
// first book reached the library in the last 60 days, newest first. A
// series' added date is its first book's; candidates come from the books
// added in the window, read through idx_item_libraries_folder_seen_content.
func (s *ABSMediaStore) ListRecentSeriesShelf(ctx context.Context, libraryID int64, limit int, access catalog.AccessFilter) ([]abs.RecentSeries, int, error) {
	if s.Pool == nil {
		return nil, 0, errNoPool
	}
	args := []any{limit}
	argIdx := 2
	scope := audiobookScope(libraryID, access, &args, &argIdx)
	nextArg := sqlArgAdder(&args, &argIdx)
	recentScope := absFolderScope("mil.media_folder_id", libraryID, access, nextArg)
	addedScope := absFolderScope("mil.media_folder_id", libraryID, access, nextArg)
	rows, err := s.Pool.Query(ctx, `
		WITH candidates AS (
			SELECT DISTINCT LOWER(asx.series_name) AS skey
			FROM media_item_libraries mil JOIN audiobook_series asx ON asx.content_id = mil.content_id
			WHERE `+recentScope+` AND mil.first_seen_at >= `+absRecentWindow+`
		), series AS (
			SELECT c.skey, MIN(asx.series_name) AS name, MIN(mil.first_seen_at) AS added_at, MAX(asx.updated_at) AS updated_at
			FROM candidates c
			JOIN audiobook_series asx ON LOWER(asx.series_name) = c.skey
			JOIN media_items mi ON mi.content_id = asx.content_id
			JOIN media_item_libraries mil ON mil.content_id = mi.content_id AND `+addedScope+`
			WHERE `+scope+`
			GROUP BY c.skey
			HAVING MIN(mil.first_seen_at) >= `+absRecentWindow+`
		)
		SELECT skey, name, added_at, updated_at, COUNT(*) OVER ()::int
		FROM series ORDER BY added_at DESC, skey
		LIMIT $1`, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("abs_media_store: recent series: %w", err)
	}
	var out []abs.RecentSeries
	total := 0
	for rows.Next() {
		var rs abs.RecentSeries
		if err := rows.Scan(&rs.ID, &rs.Name, &rs.AddedAt, &rs.UpdatedAt, &total); err != nil {
			rows.Close()
			return nil, 0, fmt.Errorf("abs_media_store: scan recent series: %w", err)
		}
		out = append(out, rs)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("abs_media_store: iterate recent series: %w", err)
	}
	if len(out) == 0 {
		return out, total, nil
	}
	keys := make([]string, len(out))
	for i, rs := range out {
		keys[i] = rs.ID
	}
	bookArgs := []any{keys}
	bookIdx := 2
	bookScope := audiobookScope(libraryID, access, &bookArgs, &bookIdx)
	bookRows, err := s.Pool.Query(ctx, `
		SELECT LOWER(asx.series_name), mi.content_id
		FROM audiobook_series asx JOIN media_items mi ON mi.content_id = asx.content_id
		WHERE LOWER(asx.series_name) = ANY($1) AND `+bookScope+`
		ORDER BY LOWER(asx.series_name), asx.series_index ASC NULLS LAST, `+audiobookTitleKey+`, mi.content_id`, bookArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("abs_media_store: recent series books: %w", err)
	}
	type member struct{ key, id string }
	members, err := pgx.CollectRows(bookRows, func(row pgx.CollectableRow) (member, error) {
		var m member
		err := row.Scan(&m.key, &m.id)
		return m, err
	})
	if err != nil {
		return nil, 0, fmt.Errorf("abs_media_store: scan recent series books: %w", err)
	}
	ids := make([]string, len(members))
	for i, m := range members {
		ids[i] = m.id
	}
	items, err := s.loadListing(ctx, ids, access, libraryID)
	if err != nil {
		return nil, 0, err
	}
	byID := make(map[string]*models.MediaItem, len(items))
	for _, it := range items {
		byID[it.ContentID] = it
	}
	bySeries := make(map[string][]*models.MediaItem, len(out))
	for _, m := range members {
		if it, ok := byID[m.id]; ok {
			bySeries[m.key] = append(bySeries[m.key], it)
		}
	}
	for i := range out {
		out[i].Books = bySeries[out[i].ID]
	}
	return out, total, nil
}

// ListDiscoverShelf follows ABS getDiscoverLibraryItems: up to limit series
// the profile has started no book of are picked at random and give their
// first book by sequence; with the books in no series that the profile has
// not started, they are the pool the shelf draws limit books from at random.
// The total is the size of that pool.
func (s *ABSMediaStore) ListDiscoverShelf(ctx context.Context, libraryID int64, userID, profileID string, limit int, access catalog.AccessFilter) ([]*models.MediaItem, int, error) {
	if s.Pool == nil {
		return nil, 0, errNoPool
	}
	viewer := newABSViewer(userID, profileID)
	args := []any{viewer.userID, viewer.profileID, limit}
	argIdx := 4
	scope := audiobookScope(libraryID, access, &args, &argIdx)
	rows, err := s.Pool.Query(ctx, `
		WITH started AS MATERIALIZED (
			SELECT media_item_id FROM user_watch_progress
			WHERE user_id = $1 AND profile_id = $2 AND (position_seconds > 0 OR completed)
		), started_series AS (
			SELECT DISTINCT LOWER(asx.series_name) AS skey
			FROM started JOIN audiobook_series asx ON asx.content_id = started.media_item_id
		), series_firsts AS (
			SELECT DISTINCT ON (LOWER(asx.series_name)) mi.content_id
			FROM audiobook_series asx JOIN media_items mi ON mi.content_id = asx.content_id
			WHERE `+scope+` AND LOWER(asx.series_name) NOT IN (SELECT skey FROM started_series)
			ORDER BY LOWER(asx.series_name), asx.series_index ASC NULLS LAST, `+audiobookTitleKey+`, mi.content_id
		), picked AS (
			SELECT content_id FROM series_firsts ORDER BY random() LIMIT $3
		), pool AS (
			SELECT mi.content_id FROM media_items mi
			WHERE `+scope+`
			  AND mi.content_id NOT IN (SELECT media_item_id FROM started)
			  AND NOT EXISTS (SELECT 1 FROM audiobook_series asx WHERE asx.content_id = mi.content_id)
			UNION ALL
			SELECT content_id FROM picked
		)
		SELECT content_id, COUNT(*) OVER ()::int FROM pool ORDER BY random() LIMIT $3`, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("abs_media_store: discover: %w", err)
	}
	var ids []string
	total := 0
	for rows.Next() {
		var id string
		if err := rows.Scan(&id, &total); err != nil {
			rows.Close()
			return nil, 0, fmt.Errorf("abs_media_store: scan discover: %w", err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("abs_media_store: iterate discover: %w", err)
	}
	items, err := s.loadListing(ctx, ids, access, libraryID)
	if err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

// ListNewestAuthorsShelf follows ABS getNewestAuthors: authors whose first
// book reached the library in the last 60 days, newest first, each with the
// number of the library's books they wrote. Candidates come from the books
// added in the window.
func (s *ABSMediaStore) ListNewestAuthorsShelf(ctx context.Context, libraryID int64, limit int, access catalog.AccessFilter) ([]abs.ShelfAuthor, int, error) {
	if s.Pool == nil {
		return nil, 0, errNoPool
	}
	args := []any{limit}
	argIdx := 2
	scope := audiobookScope(libraryID, access, &args, &argIdx)
	nextArg := sqlArgAdder(&args, &argIdx)
	recentScope := absFolderScope("mil.media_folder_id", libraryID, access, nextArg)
	addedScope := absFolderScope("mil.media_folder_id", libraryID, access, nextArg)
	author := strconv.Itoa(int(models.PersonKindAuthor))
	rows, err := s.Pool.Query(ctx, `
		WITH candidates AS (
			SELECT DISTINCT ip.person_id
			FROM media_item_libraries mil JOIN item_people ip ON ip.content_id = mil.content_id AND ip.kind = `+author+`
			WHERE `+recentScope+` AND mil.first_seen_at >= `+absRecentWindow+`
		), authors AS (
			SELECT p.id, p.name, COALESCE(p.photo_path, '') <> '' AS has_photo, p.updated_at,
				MIN(mil.first_seen_at) AS added_at, COUNT(DISTINCT mi.content_id)::int AS books
			FROM candidates c
			JOIN people p ON p.id = c.person_id
			JOIN item_people ip ON ip.person_id = p.id AND ip.kind = `+author+`
			JOIN media_items mi ON mi.content_id = ip.content_id
			JOIN media_item_libraries mil ON mil.content_id = mi.content_id AND `+addedScope+`
			WHERE `+scope+`
			GROUP BY p.id
			HAVING MIN(mil.first_seen_at) >= `+absRecentWindow+`
		)
		SELECT id, name, has_photo, books, added_at, updated_at, COUNT(*) OVER ()::int
		FROM authors ORDER BY added_at DESC, id
		LIMIT $1`, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("abs_media_store: newest authors: %w", err)
	}
	defer rows.Close()
	var out []abs.ShelfAuthor
	total := 0
	for rows.Next() {
		var (
			a  abs.ShelfAuthor
			id int64
			at time.Time
		)
		if err := rows.Scan(&id, &a.Name, &a.HasPhoto, &a.NumBooks, &a.AddedAt, &at, &total); err != nil {
			return nil, 0, fmt.Errorf("abs_media_store: scan newest authors: %w", err)
		}
		a.ID = strconv.FormatInt(id, 10)
		a.UpdatedAt = at
		out = append(out, a)
	}
	return out, total, rows.Err()
}
