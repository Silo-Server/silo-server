package catalog

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The Jellyfin API pages by StartIndex alone, and OFFSET reads and sorts every
// row it skips, so a client reading a whole library waited longer for each page.
// PageBookmarks remembers the sort key recent pages ended on, and a later page
// of the same list starts there.
//
// A bookmark only says where to start. The resumed query keeps every filter and
// access condition, and bookmarks are kept per viewer and exact query, so a
// changed library list, rating limit or excluded tag starts over. A page with no
// usable bookmark runs the OFFSET query.
//
// OFFSET counts rows as they are now, so a row added or removed ahead of the
// reader makes its next page repeat or skip one. A resumed page continues after
// the last row that was read instead. A new pass must not use an older one's
// positions, so reading a list's first page drops its bookmarks and those of
// requests still running, and a page that was read before runs the OFFSET query.
const (
	// pageBookmarkTTL is how long a list is remembered after its last page was
	// read, and the most a total inside the list may lag. A client that waits
	// longer between pages pays for one OFFSET page a minute.
	pageBookmarkTTL = time.Minute
	// pageBookmarkReach is how many bookmarks a list keeps, and how many pages
	// past one a page may start. It covers clients that request pages in
	// parallel, and servers that share a client's pages between them.
	pageBookmarkReach = 16
	// pageBookmarkBudget caps the bytes a server holds, counting
	// pageBookmarkOverhead for a list and each bookmark besides its keys.
	pageBookmarkBudget   = 4 << 20
	pageBookmarkOverhead = 256
)

// PageBookmarks holds the bookmarks of recently paged lists in this process. A
// nil value holds none.
type PageBookmarks struct {
	lists  *queryCache[pagedList]
	passes atomic.Uint64
}

// pagedList is what is remembered of one list. It is replaced, never modified.
type pagedList struct {
	pass      uint64         // changes when the first page is read
	bookmarks []pageBookmark // oldest first
	total     int
	counted   time.Time // when total was counted
}

// pageBookmark records that a page ending before position offset was read. keys
// is the sort key of its last row, or nil when no page can follow it.
type pageBookmark struct {
	offset int
	keys   []QueryCursorValue
}

// NewPageBookmarks returns an empty store that repositories can share.
func NewPageBookmarks() *PageBookmarks {
	return &PageBookmarks{lists: newQueryCache(pageBookmarkTTL, pageBookmarkBudget, 0, 0, func(list pagedList) int {
		size := pageBookmarkOverhead * (1 + len(list.bookmarks))
		for _, bookmark := range list.bookmarks {
			for _, key := range bookmark.keys {
				if key.Value != nil {
					size += len(*key.Value)
				}
			}
		}
		return size
	})}
}

// bookmarkedList is one viewer's list as a request pages it. A nil value has no
// bookmarks and records none.
type bookmarkedList struct {
	lists *queryCache[pagedList]
	key   string
	terms []queryCursorTerm
	known pagedList // what was remembered when the request came in
	// The page's place: it starts at offset and holds up to limit rows.
	offset, limit int
	// lastKeys is the sort key of the page's last row, once a full page is read.
	lastKeys []QueryCursorValue
}

// open returns the list that query and args select in orderBy's order, for the
// page of limit rows at offset. It returns nil when the list can't be resumed,
// or when limit asks for no rows or for the whole list.
func (b *PageBookmarks) open(filters BrowseFilters, query, orderBy string, args []any, offset, limit int) *bookmarkedList {
	// The viewer's own plays and favorites change those lists between pages.
	if b == nil || limit <= 0 || limit > MaxEpisodePageSize || filters.IsFavorite || filters.IsPlayed != nil || filters.IsResumable {
		return nil
	}
	terms := bookmarkTerms(orderBy)
	if terms == nil {
		return nil
	}
	key, ok := queryCacheKey(query+"\x00"+orderBy, []any{filters.UserID, filters.ProfileID, args})
	if !ok {
		return nil
	}
	list := &bookmarkedList{lists: b.lists, key: key, terms: terms, offset: offset, limit: limit}
	if offset == 0 {
		list.known.pass = b.passes.Add(1)
		b.lists.update(key, func(pagedList) pagedList { return list.known })
		return list
	}
	list.known, _, _ = b.lists.lookup(key)
	if b.lists.now().Sub(list.known.counted) >= pageBookmarkTTL {
		list.known.total = 0
	}
	if slices.ContainsFunc(list.known.bookmarks, func(b pageBookmark) bool { return b.offset == offset+limit }) {
		list.known.bookmarks = nil // this page was read before
		return list
	}
	list.known.bookmarks = slices.DeleteFunc(slices.Clone(list.known.bookmarks), func(b pageBookmark) bool {
		return b.keys == nil || b.offset > offset || offset-b.offset > pageBookmarkReach*limit
	})
	return list
}

// update changes what is remembered of the list, unless a new pass began after
// this request came in.
func (l *bookmarkedList) update(change func(*pagedList)) {
	l.lists.update(l.key, func(list pagedList) pagedList {
		if list.pass == l.known.pass {
			change(&list)
		}
		return list
	})
}

// remember bookmarks the end of the page. more says that rows follow it.
func (l *bookmarkedList) remember(more bool) {
	if l == nil {
		return
	}
	read := pageBookmark{offset: l.offset + l.limit}
	if more {
		read.keys = l.lastKeys
	}
	l.update(func(list *pagedList) {
		kept := slices.DeleteFunc(slices.Clone(list.bookmarks), func(b pageBookmark) bool { return b.offset == read.offset })
		kept = kept[max(len(kept)-pageBookmarkReach+1, 0):]
		list.bookmarks = append(kept, read)
	})
}

// total returns the list's row count, which countSQL reads. more says that rows
// follow the page. Only then, and short of the remembered total, is that total
// used: clients stop, or ask again, by what the list's end reports.
func (l *bookmarkedList) total(ctx context.Context, pool *pgxpool.Pool, more bool, countSQL string, args []any) (int, error) {
	if l != nil && more && l.known.total > l.offset+l.limit {
		return l.known.total, nil
	}
	var total int
	if err := pool.QueryRow(ctx, countSQL, args...).Scan(&total); err != nil {
		return 0, err
	}
	if l == nil || !more {
		return total, nil
	}
	// Rows removed behind the reader can leave the count short of its place.
	total = max(total, l.offset+l.limit+1)
	l.update(func(list *pagedList) {
		list.total, list.counted = total, l.lists.now()
	})
	return total, nil
}

// resume reads the page from the nearest bookmark. read runs the list's query
// for the page's rows and one more, with seek added to its conditions, and skips
// skip rows; args are bound after the query's own, from placeholder argIdx. It
// returns how many rows came back. It must plan each run, because how many rows a
// seek leaves depends on the bookmark. resume reports false when the caller must
// run the OFFSET query.
func (l *bookmarkedList) resume(argIdx int, read func(seek string, args []any, skip int) (int, error)) (bool, error) {
	if l == nil || len(l.known.bookmarks) == 0 {
		return false, nil
	}
	bookmark := slices.MaxFunc(l.known.bookmarks, func(a, b pageBookmark) int { return cmp.Compare(a.offset, b.offset) })
	terms := slices.Clone(l.terms)
	// PostgreSQL can start an index scan at the bookmark only when the seek
	// leaves out the NULLs sorted last. A page that fills before them is
	// complete; the one that reaches them, and the list's last, may not be.
	nullsFollow := terms[0].nullsLast && !terms[0].notNull && bookmark.keys[0].Value != nil
	if nullsFollow && l.known.total > 0 && l.known.total <= l.offset+l.limit {
		return false, nil
	}
	terms[0].notNull = true
	seek, args, err := cursorSeekSQL(terms, &QueryCursor{Keys: bookmark.keys}, argIdx)
	if err != nil {
		return false, err
	}
	got, err := read(seek, args, l.offset-bookmark.offset)
	// With nothing after the bookmark, rows added ahead of the reader still put
	// the total past it, and only the OFFSET query can say what is there.
	return got > l.limit || got > 0 && !nullsFollow, err
}

// keyColumns selects each row's sort key, after the row's own columns, for
// keyedRows to scan. column maps a sort expression to the one the select list can
// read.
func (l *bookmarkedList) keyColumns(column func(string) string) string {
	if l == nil {
		return ""
	}
	var columns strings.Builder
	for _, term := range l.terms {
		columns.WriteString(", (" + column(term.expression) + ")::text")
	}
	return columns.String()
}

// keyedRows returns rows, whose select list ends in keyColumns, with those
// columns hidden from the scanner and a full page's last sort key kept in
// lastKeys.
func (l *bookmarkedList) keyedRows(rows pgx.Rows) pgx.Rows {
	if l == nil {
		return rows
	}
	l.lastKeys = make([]QueryCursorValue, len(l.terms))
	for i, term := range l.terms {
		l.lastKeys[i].Kind = term.kind
	}
	return &keyedRows{Rows: rows, list: l}
}

type keyedRows struct {
	pgx.Rows
	list    *bookmarkedList
	scanned int
}

func (r *keyedRows) Scan(dest ...any) error {
	r.scanned++
	for i := range r.list.lastKeys {
		if r.scanned == r.list.limit {
			dest = append(dest, &r.list.lastKeys[i].Value)
		} else {
			dest = append(dest, nil)
		}
	}
	return r.Rows.Scan(dest...)
}

// bookmarkSortKeys are the sort expressions a bookmark can resume, with the SQL
// type of their values and whether they are never NULL. A list sorted by any
// other expression, such as a random one, is never resumed.
var bookmarkSortKeys = map[string]queryCursorTerm{
	sortTitleKeyExpr:                {sqlType: "text", notNull: true},
	"LOWER(mi.title)":               {sqlType: "text", notNull: true},
	cursorContentIDExpression:       {sqlType: "text", notNull: true},
	"mi.created_at":                 {sqlType: "timestamptz", notNull: true},
	"mil.first_seen_at":             {sqlType: "timestamptz", notNull: true},
	"mi.year":                       {sqlType: "integer", notNull: true},
	premiereDateKeyExpr:             {sqlType: "text"},
	"mi.release_date":               {sqlType: "date"},
	"mi.latest_episode_added_at":    {sqlType: "timestamptz"},
	"mi.rating_rt_critic":           {sqlType: "integer"},
	"mi.rating_imdb":                {sqlType: "float8"},
	episodeSeriesSortExpr:           {sqlType: "text", notNull: true},
	"e.series_id":                   {sqlType: "text", notNull: true},
	"e.season_number":               {sqlType: "integer", notNull: true},
	"e.episode_number":              {sqlType: "integer", notNull: true},
	"e.content_id":                  {sqlType: "text", notNull: true},
	"e.created_at":                  {sqlType: "timestamptz", notNull: true},
	"LOWER(e.title)":                {sqlType: "text"},
	"e.air_date":                    {sqlType: "date"},
	"e.rating_imdb":                 {sqlType: "float8"},
	"EXTRACT(YEAR FROM e.air_date)": {sqlType: "numeric"},
}

// bookmarkTerms reads the sort terms from the ORDER BY a list runs with, so a
// resumed page can't follow another order than the one it was read in. It
// returns nil when a term isn't in bookmarkSortKeys.
func bookmarkTerms(orderBy string) []queryCursorTerm {
	var terms []queryCursorTerm
	depth, start := 0, 0
	for i, r := range orderBy + "," {
		switch r {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth > 0 {
				continue
			}
			expression, nullsLast := strings.CutSuffix(strings.TrimSpace(orderBy[start:i]), " NULLS LAST")
			expression, descending := strings.CutSuffix(expression, " DESC")
			expression = strings.TrimSuffix(expression, " ASC")
			term, ok := bookmarkSortKeys[expression]
			if !ok {
				return nil
			}
			term.expression, term.kind = expression, cursorKindText
			term.descending, term.nullsLast = descending, nullsLast || !descending
			terms = append(terms, term)
			start = i + 1
		}
	}
	return terms
}
