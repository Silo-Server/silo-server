package tv

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

const (
	// candidateFilePage is how many movies and series one file read covers.
	candidateFilePage = 5000
	// maxCandidates bounds the titles a selector is answered with and the
	// files one channel schedules from. A selector that matches more keeps
	// the items the catalog has had longest. The titles are cut before their
	// files are read, so a title among them without a file to play still
	// takes its place.
	maxCandidates = 50000
)

// ItemLister is the catalog listing a selector is answered with;
// *catalog.BrowseRepository implements it.
type ItemLister interface {
	BrowseContentIDs(ctx context.Context, db catalog.RowQuerier, filters catalog.BrowseFilters, limit int) ([]string, error)
}

// CatalogCandidates answers a selector from the catalog. The movies and
// series come from the catalog's browse listing, so a selector means what
// the same filters mean there; the files to play are then read for them.
type CatalogCandidates struct {
	items ItemLister
	// titles answers a Content.
	titles *catalog.QueryExecutor
	db     querier
	// limit is maxCandidates.
	limit int
}

func NewCatalogCandidates(items ItemLister, pool *pgxpool.Pool) *CatalogCandidates {
	return &CatalogCandidates{items: items, titles: &catalog.QueryExecutor{}, db: pool, limit: maxCandidates}
}

// CandidateQuery asks for the files a rule plays.
type CandidateQuery struct {
	Rule RuleContent
	// ListOrder also ranks each file by its title's place in the content's
	// one collection (Candidate.ListRank), for RuleOrderingCollection.
	ListOrder bool
}

// Candidates lists the files a rule plays: for each title it selects, a
// movie's file and each listed episode's of a series, the oldest file that
// is not an extra, is not one part of a title split over several files, is
// not marked missing and has a duration. Taking the oldest keeps a slot's
// file when a second version of the title is added. truncated reports a
// rule that selects more than maxCandidates titles or files, of which the
// rest are left out: the files are kept in the catalog's order of their
// titles, oldest first, and an episode's in season and episode order.
// Content.Versions narrows the versions the file is chosen from (versionSQL).
func (c *CatalogCandidates) Candidates(ctx context.Context, db catalog.RowQuerier, query CandidateQuery) (candidates []Candidate, truncated bool, err error) {
	// Personal sources require an owner and must never fall through to the
	// server-wide selection, even if a stored rule mixes source kinds.
	if query.Rule.IsEmpty() || len(query.Rule.Content.Sources.PersonalCollectionIDs) != 0 {
		return nil, false, nil
	}
	// One more than can be used, to tell a full listing from a cut one.
	itemIDs, err := c.titleIDs(ctx, db, query.Rule, c.limit+1)
	if err != nil {
		return nil, false, err
	}
	candidates, truncated, err = c.files(ctx, db, itemIDs, query.Rule.Content, catalog.AccessFilter{})
	if err != nil {
		return nil, false, err
	}
	if collectionID, ok := query.Rule.Content.ListOrderCollection(); ok && query.ListOrder {
		order, err := catalog.CollectionItemOrder(ctx, db, collectionID, maxListOrderItems)
		if err != nil {
			return nil, false, err
		}
		rankCandidates(candidates, order)
	}
	return candidates, truncated, nil
}

func (c *CatalogCandidates) files(ctx context.Context, db catalog.RowQuerier, itemIDs []string, content Content, access catalog.AccessFilter) ([]Candidate, bool, error) {
	truncated := len(itemIDs) > c.limit
	if truncated {
		itemIDs = itemIDs[:c.limit]
	}
	files := make([]Candidate, 0, len(itemIDs))
	for page := range slices.Chunk(itemIDs, candidateFilePage) {
		var cut bool
		var err error
		files, cut, err = c.appendFiles(ctx, db, page, content, access, files)
		if err != nil || cut {
			return files, cut, err
		}
	}
	return files, truncated, nil
}

func rankCandidates(candidates []Candidate, order []string) {
	rank := make(map[string]int, len(order))
	for i, id := range order {
		rank[id] = i
	}
	for i := range candidates {
		place, listed := rank[candidates[i].ItemID]
		if !listed {
			place = len(order)
		}
		candidates[i].ListRank = place
	}
}

// maxListOrderItems bounds the members read of a collection for its order.
// A member past it plays after the others.
const maxListOrderItems = 200000

// titleIDs lists the movies and series a rule selects, the catalog's oldest
// first. A rule stored as a Selector is answered from the catalog's browse
// listing, as it always was; a Content from the shared rule language.
func (c *CatalogCandidates) titleIDs(ctx context.Context, db catalog.RowQuerier, rule RuleContent, limit int) ([]string, error) {
	if rule.Legacy == nil {
		return c.titles.SelectTitleIDs(ctx, db, rule.Content.selection(), limit)
	}
	selector := *rule.Legacy
	filters := catalog.BrowseFilters{Type: "movie,series", Genres: selector.Genres}
	if len(selector.LibraryIDs) > 0 {
		filters.LibraryIDs = selector.LibraryIDs
	}
	if selector.SeriesID != "" {
		filters.Type = "series"
		filters.ContentIDs = []string{selector.SeriesID}
	}
	if selector.LibraryCollectionID != "" {
		filters.RestrictToLibraryCollection(selector.LibraryCollectionID)
	}
	return c.items.BrowseContentIDs(ctx, db, filters, limit)
}

// CountTitles answers how many movies and series content selects, in the
// content's scope, without reading their files. It is a count of titles: one
// with no file to play is counted.
func (c *CatalogCandidates) CountTitles(ctx context.Context, content Content) (movies, series int, err error) {
	if content.IsEmpty() || len(content.Sources.PersonalCollectionIDs) != 0 {
		return 0, 0, nil
	}
	return c.titles.CountTitles(ctx, c.db, content.selection())
}

const candidateFileWhere = `mf.extra_id IS NULL AND mf.missing_since IS NULL AND mf.duration > 0
	AND COALESCE(mf.presentation_part_total, 0) <= 1`

func candidateFileAccess(filter catalog.AccessFilter, args []any) (string, []any) {
	conditions, args := catalog.MediaFileAccessSQL("mf", filter, args)
	return strings.Join(append(conditions, candidateFileWhere), " AND "), args
}

// is4KSQL is playback.Is4KMediaFileV3 of the media_files row mf, so a channel
// calls 4K what the 4K transcoding setting does.
const is4KSQL = `COALESCE(lower(btrim(mf.resolution, ` + catalog.SQLTrimSpaceChars + `)) IN ('2160p', '4k', 'uhd', '4320p', '8k')
	OR mf.video_tracks @? '$[0] ? (@.width >= 3840 || @.height >= 2160)', false)`

// versionSQL is what choice adds to the search for a title's file: columns to
// select, a condition on them and an order before the oldest.
func versionSQL(choice VersionChoice) (columns, where, order string) {
	switch choice {
	case VersionsSkip4KOnly:
		// Never the 4K version: a profile limited to 1080p would see no
		// program in the slot.
		return ", " + is4KSQL + " AS is_4k", "WHERE NOT v.is_4k", ""
	case VersionsHas4K:
		// A version about as long as one in 4K, so the 4K one fills the slot, and
		// a smaller one if there is, for the profiles that may not play 4K.
		// Playback takes versions within 5 seconds as equally long
		// (scheduleLengthToleranceSeconds), and never swaps one edition for
		// another.
		return ", " + is4KSQL + " AS is_4k, bool_or(" + is4KSQL + `) OVER (
				PARTITION BY mf.edition_key ORDER BY mf.duration RANGE BETWEEN 5 PRECEDING AND 5 FOLLOWING) AS fits_4k`,
			"WHERE v.fits_4k", "v.is_4k, "
	}
	return "", "", ""
}

// appendFiles asks for one more file than the remaining budget, in the
// titles' catalog order. Pick each movie's or listed episode's oldest
// playable version before applying the limit so alternate versions never
// displace another episode. Only the first extra row signals truncation.
func (c *CatalogCandidates) appendFiles(ctx context.Context, db catalog.RowQuerier, itemIDs []string, content Content, access catalog.AccessFilter, files []Candidate) ([]Candidate, bool, error) {
	libraryIDs := content.LibraryIDs()
	if len(libraryIDs) == 0 {
		libraryIDs = nil
	}
	var episodes EpisodeChoice
	if content.Episodes != nil {
		episodes = *content.Episodes
	}
	var (
		chosen, seasonOf []string
		seasons          []int
	)
	for _, show := range episodes.Seasons {
		chosen = append(chosen, show.SeriesID)
		for _, season := range show.Seasons {
			seasonOf, seasons = append(seasonOf, show.SeriesID), append(seasons, season)
		}
	}
	where, args := candidateFileAccess(access, []any{itemIDs, libraryIDs, c.limit - len(files) + 1, catalog.MediaScopeItemTypes(content.Scope()),
		textArray(chosen), textArray(seasonOf), seasons, episodes.SkipSpecials, mentionPattern(episodes.Mentions)})
	// A scan or policy edit may have changed a title between the selection
	// and this page. Apply its access rules again before reading metadata.
	titles := []string{"mi.type = ANY($4::text[])"}
	next := len(args) + 1
	catalog.ApplyLibraryAccessFilter("mi.content_id", access, &titles, &args, &next)
	catalog.ApplySectionAccessFilter("mi", access, &titles, &args, &next)
	versionColumns, versionWhere, versionOrder := versionSQL(content.Versions)
	rows, err := db.Query(ctx, `
		SELECT f.id, f.duration, mi.content_id,
			CASE WHEN mi.type = 'movie' THEN mi.release_date ELSE e.air_date END, f.created_at,
			mi.title, COALESCE(e.title, ''), e.season_number, e.episode_number, mi.content_rating, COALESCE(mi.genres, '{}'),
			CASE WHEN mi.type = 'series' THEN COALESCE(mi.first_air_date, '') ELSE '' END, COALESCE(mi.year, 0)
		FROM unnest($1::text[]) WITH ORDINALITY AS t(id, place)
		JOIN media_items mi ON mi.content_id = t.id AND `+strings.Join(titles, " AND ")+`
		LEFT JOIN episodes e ON mi.type = 'series' AND e.series_id = mi.content_id AND NOT e.unlisted
		CROSS JOIN LATERAL (
			SELECT v.id, v.duration, v.created_at FROM (
			SELECT mf.id, mf.duration, mf.created_at`+versionColumns+`
			FROM media_files mf
			-- An episode lookup must not also scan every file of
			-- its series through the movie's content_id index.
			WHERE ((mf.content_id = CASE WHEN mi.type = 'movie' THEN mi.content_id END AND mf.episode_id IS NULL)
			    OR mf.episode_id = e.content_id)
			  AND `+where+`
			  AND ($2::int[] IS NULL OR mf.media_folder_id = ANY($2))
			) v `+versionWhere+`
			ORDER BY `+versionOrder+`v.id LIMIT 1
		) f
		WHERE mi.type = 'movie' OR (
			CASE WHEN mi.content_id = ANY($5::text[])
				THEN (mi.content_id, e.season_number) IN (SELECT * FROM unnest($6::text[], $7::int[]))
				ELSE NOT ($8 AND e.season_number = 0) END
			AND ($9 = '' OR e.title ~* $9 OR e.overview ~* $9))
		ORDER BY t.place, e.season_number, e.episode_number, f.id
		LIMIT $3`, args...)
	if err != nil {
		return nil, false, fmt.Errorf("tv: read candidate files: %w", err)
	}
	defer rows.Close()
	var (
		file     Candidate
		seconds  int64
		aired    *time.Time
		firstAir string
		year     int
	)
	dest := []any{&file.FileID, &seconds, &file.ItemID, &aired, &file.AddedAt,
		&file.Title, &file.Subtitle, &file.SeasonNumber, &file.EpisodeNumber, &file.Rating, &file.Categories,
		&firstAir, &year}
	for rows.Next() {
		if len(files) == c.limit {
			return files, true, nil
		}
		file = Candidate{}
		if err := rows.Scan(dest...); err != nil {
			return nil, false, fmt.Errorf("tv: read candidate file: %w", err)
		}
		file.Duration = time.Duration(seconds) * time.Second
		if aired != nil {
			file.AiredAt = *aired
		}
		file.TitleDate, file.Year = titleDate(firstAir, year), year
		if len(files) == cap(files) {
			// Episodes can outnumber selected titles many times over.
			// Keep the backing array within the same budget as the query.
			grown := make([]Candidate, len(files), min(c.limit, 2*len(files)))
			copy(grown, files)
			files = grown
		}
		files = append(files, file)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("tv: read candidate files: %w", err)
	}
	return files, false, nil
}

// titleDate is the date a movie or series is placed by when its file has no
// release or air date of its own: the series' first air date, else 1 January
// of the title's year, else zero. The catalog stores the first air date as
// text, so one that is not a date is passed over.
func titleDate(firstAirDate string, year int) time.Time {
	if len(firstAirDate) >= len(time.DateOnly) {
		if date, err := time.Parse(time.DateOnly, firstAirDate[:len(time.DateOnly)]); err == nil {
			return date
		}
	}
	if year >= 1 && year <= 9999 {
		return time.Date(year, time.January, 1, 0, 0, 0, 0, time.UTC)
	}
	return time.Time{}
}

// mentionPattern is the regular expression, as PostgreSQL reads one, that
// finds any of mentions as whole words; empty for none.
func mentionPattern(mentions []string) string {
	patterns := make([]string, len(mentions))
	for i, words := range mentions {
		runes := []rune(words)
		inWord := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
		// A boundary is asked for only beside a letter or digit: beside
		// anything else there is none to find.
		if inWord(runes[0]) {
			patterns[i] = `\m`
		}
		patterns[i] += regexp.QuoteMeta(words)
		if inWord(runes[len(runes)-1]) {
			patterns[i] += `\M`
		}
	}
	return strings.Join(patterns, "|")
}
