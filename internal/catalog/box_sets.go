package catalog

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/librarykind"
)

// Movie box sets gather the movies TMDB lists in one collection (a franchise
// such as Harry Potter) for search, a box set page, and a movie page's row;
// library browse lists the movies on their own. A library opts in with
// box_sets_enabled; a collection forms a box set there once the viewer can
// see at least box_set_min_movies of its movies in that library. Membership
// comes from TMDB and is stored by the box set sync task, so reads never
// calls TMDB.
const (
	DefaultBoxSetMinMovies = 2
	MinBoxSetMinMovies     = 2
	MaxBoxSetMinMovies     = 10
)

// LibraryTypeSupportsBoxSets reports whether a library of this type holds
// movies, which box sets group.
func LibraryTypeSupportsBoxSets(libraryType string) bool {
	return librarykind.IsMovie(libraryType) || librarykind.IsMixed(libraryType)
}

// BoxSetTitle names a box set after its TMDB collection, whose names end in
// "Collection" ("Harry Potter Collection"): that word becomes "Box Set", so a
// box set does not read as one of Silo's own collections. Other names are
// kept as they are. boxSetStemSQL and boxSetSuffixedSQL are the same rule for
// search.
func BoxSetTitle(name string) string {
	name = strings.TrimSpace(name)
	const suffix = " " + boxSetNameSuffix
	if len(name) > len(suffix) && strings.EqualFold(name[len(name)-len(suffix):], suffix) {
		return name[:len(name)-len(suffix)] + " Box Set"
	}
	return name
}

// boxSetStemSQL is c.name without the "Collection" BoxSetTitle replaces,
// lowercased; boxSetSuffixedSQL reports whether it had one.
const (
	boxSetStemSQL     = `lower(regexp_replace(c.name, '(\S)\s+collection\s*$', '\1', 'i'))`
	boxSetSuffixedSQL = `(c.name ~* '\S\s+collection\s*$')`
)

// boxSetSuffixWords are the query words a name's "Collection" or "Box Set"
// suffix answers, so "harry potter box set" and "harry potter collection"
// both find "Harry Potter Collection". They count only beside a word the rest
// of the name matches: "box" alone does not find every box set.
var boxSetSuffixWords = map[string]bool{"box": true, "set": true, boxSetNameSuffix: true}

// boxSetNameSuffix ends a TMDB collection's name ("Harry Potter Collection").
const boxSetNameSuffix = "collection"

// TMDBMovieCollection is a TMDB collection as the box set sync stored it.
// Each image's SourcePath is the provider URL and Path is the cached copy's
// original key, or the provider URL while the image is not cached.
type TMDBMovieCollection struct {
	ID                 int64
	Name               string
	Overview           string
	PosterPath         string
	PosterSourcePath   string
	PosterThumbhash    string
	BackdropPath       string
	BackdropSourcePath string
	BackdropThumbhash  string
	// MemberTMDBIDs lists the collection's movies in release order.
	MemberTMDBIDs []int64
	// Language is the metadata language the collection was fetched in.
	Language  string
	FetchedAt time.Time
}

// BoxSetGroup is one box set of a library as a viewer sees it: the
// collection's movies the viewer can see there, in collection order.
type BoxSetGroup struct {
	CollectionID     int64
	MemberContentIDs []string
	FirstYear        int
	LastYear         int
}

// BoxSetRepository reads and writes the stored TMDB collections and the
// collection each movie belongs to.
type BoxSetRepository struct {
	pool *pgxpool.Pool
}

// NewBoxSetRepository returns a repository over pool.
func NewBoxSetRepository(pool *pgxpool.Pool) *BoxSetRepository {
	return &BoxSetRepository{pool: pool}
}

// Collections returns the stored collections among ids, keyed by ID.
func (r *BoxSetRepository) Collections(ctx context.Context, ids []int64) (map[int64]TMDBMovieCollection, error) {
	out := make(map[int64]TMDBMovieCollection, len(ids))
	if r == nil || r.pool == nil || len(ids) == 0 {
		return out, nil
	}
	rows, err := r.pool.Query(ctx, `
		SELECT tmdb_collection_id, name, overview, poster_path, poster_thumbhash, backdrop_path, backdrop_thumbhash, member_tmdb_ids, language, fetched_at
		FROM tmdb_movie_collections WHERE tmdb_collection_id = ANY($1)`, ids)
	if err != nil {
		return nil, fmt.Errorf("querying tmdb collections: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var c TMDBMovieCollection
		if err := rows.Scan(&c.ID, &c.Name, &c.Overview, &c.PosterPath, &c.PosterThumbhash, &c.BackdropPath, &c.BackdropThumbhash, &c.MemberTMDBIDs, &c.Language, &c.FetchedAt); err != nil {
			return nil, fmt.Errorf("scanning tmdb collection: %w", err)
		}
		out[c.ID] = c
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading tmdb collections: %w", err)
	}
	return out, nil
}

// MovieCollectionLookup is a movie whose TMDB collection needs looking up.
type MovieCollectionLookup struct {
	ContentID string
	TMDBID    int64
}

// MoviesNeedingCollectionLookup returns up to limit movies of box set
// libraries that were never looked up, were rematched to another TMDB movie
// since, or were last looked up before staleBefore.
func (r *BoxSetRepository) MoviesNeedingCollectionLookup(ctx context.Context, staleBefore time.Time, limit int, skip []string) ([]MovieCollectionLookup, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT mi.content_id, mi.tmdb_id::bigint
		FROM media_items mi
		LEFT JOIN media_item_tmdb_collections m ON m.content_id = mi.content_id
		WHERE mi.type = 'movie'
		  -- Only an ID in plain form: the recorded ID is matched back as
		  -- text, so '0603' would never count as looked up and stay due.
		  AND mi.tmdb_id ~ '^[1-9][0-9]{0,17}$'
		  AND EXISTS (
			SELECT 1 FROM media_item_libraries mil
			JOIN media_folders f ON f.id = mil.media_folder_id
			WHERE mil.content_id = mi.content_id AND f.box_sets_enabled AND f.enabled IS NOT FALSE)
		  AND (m.content_id IS NULL OR m.checked_tmdb_id::text <> mi.tmdb_id OR m.checked_at < $1)
		  AND NOT (mi.content_id = ANY($3::text[]))
		ORDER BY m.checked_at NULLS FIRST, mi.content_id
		LIMIT $2`, staleBefore, limit, nonNilSlice(skip))
	if err != nil {
		return nil, fmt.Errorf("querying movies needing a collection lookup: %w", err)
	}
	defer rows.Close()
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (MovieCollectionLookup, error) {
		var l MovieCollectionLookup
		err := row.Scan(&l.ContentID, &l.TMDBID)
		return l, err
	})
	if err != nil {
		return nil, fmt.Errorf("reading movies needing a collection lookup: %w", err)
	}
	return out, nil
}

// RecordMovieCollection stores the outcome of looking up one movie:
// collectionID nil means the movie is in no collection.
func (r *BoxSetRepository) RecordMovieCollection(ctx context.Context, contentID string, tmdbID int64, collectionID *int64) error {
	_, err := r.pool.Exec(ctx, `
		INSERT INTO media_item_tmdb_collections (content_id, checked_tmdb_id, tmdb_collection_id, checked_at)
		SELECT $1, $2, $3, now() WHERE EXISTS (SELECT 1 FROM media_items WHERE content_id = $1)
		ON CONFLICT (content_id) DO UPDATE SET
			checked_tmdb_id = EXCLUDED.checked_tmdb_id,
			tmdb_collection_id = EXCLUDED.tmdb_collection_id,
			checked_at = EXCLUDED.checked_at`, contentID, tmdbID, collectionID)
	if err != nil {
		return fmt.Errorf("recording movie collection: %w", err)
	}
	return nil
}

// currentBoxSetMemberLibraries selects, as cf, the libraries that make the
// collection lookup row m current: its movie still has the TMDB ID it was
// looked up under, and they are enabled libraries with box sets on holding
// it. Only such rows keep a collection stored and refreshed: a library that
// turns box sets off, or a rematched movie, leaves its lookup rows behind.
const currentBoxSetMemberLibraries = `
			FROM media_items cmi
			JOIN media_item_libraries cmil ON cmil.content_id = cmi.content_id
			JOIN media_folders cf ON cf.id = cmil.media_folder_id
			WHERE cmi.content_id = m.content_id AND cmi.tmdb_id = m.checked_tmdb_id::text
			  AND cf.box_sets_enabled AND cf.enabled IS NOT FALSE`

// currentBoxSetMember holds when the collection lookup row m is current.
const currentBoxSetMember = `EXISTS (SELECT 1 ` + currentBoxSetMemberLibraries + `)`

// CollectionFetch is a collection due for a fetch and the metadata language
// to fetch it in.
type CollectionFetch struct {
	ID       int64
	Language string
}

// CollectionsNeedingFetch returns up to limit collections a movie of a box
// set library belongs to that are not stored yet, were fetched before
// staleBefore, or were fetched in another language than the one they are
// due in. A collection is due in the metadata language of the first library,
// in library order, that shows it: one with box sets on holding at least its
// box set minimum of the collection's movies, or failing that any library
// holding one of them. One collection serves every library, so a deployment
// whose box set libraries differ in language shows it in one of them.
func (r *BoxSetRepository) CollectionsNeedingFetch(ctx context.Context, staleBefore time.Time, limit int, skip []int64) ([]CollectionFetch, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT due.tmdb_collection_id, due.language
		FROM (
			SELECT DISTINCT ON (m.tmdb_collection_id) m.tmdb_collection_id, lib.language
			FROM media_item_tmdb_collections m
			CROSS JOIN LATERAL (
				SELECT cf.id, cf.sort_order, cf.box_set_min_movies,
					COALESCE(NULLIF(BTRIM(cf.metadata_language), ''), 'en') AS language
				`+currentBoxSetMemberLibraries+`
			) lib
			WHERE m.tmdb_collection_id IS NOT NULL
			  AND NOT (m.tmdb_collection_id = ANY($3::bigint[]))
			GROUP BY m.tmdb_collection_id, lib.id, lib.sort_order, lib.box_set_min_movies, lib.language
			ORDER BY m.tmdb_collection_id, count(*) >= GREATEST(lib.box_set_min_movies, $4) DESC, lib.sort_order, lib.id
		) due
		LEFT JOIN tmdb_movie_collections c ON c.tmdb_collection_id = due.tmdb_collection_id
		WHERE c.tmdb_collection_id IS NULL OR c.fetched_at < $1 OR c.language <> due.language
		ORDER BY c.fetched_at NULLS FIRST, due.tmdb_collection_id
		LIMIT $2`, staleBefore, limit, nonNilSlice(skip), MinBoxSetMinMovies)
	if err != nil {
		return nil, fmt.Errorf("querying collections needing a fetch: %w", err)
	}
	defer rows.Close()
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (CollectionFetch, error) {
		var c CollectionFetch
		err := row.Scan(&c.ID, &c.Language)
		return c, err
	})
	if err != nil {
		return nil, fmt.Errorf("reading collections needing a fetch: %w", err)
	}
	return out, nil
}

// UpsertCollection stores a fetched collection with the provider URLs of its
// artwork in PosterSourcePath and BackdropSourcePath. An image whose source is
// unchanged keeps its cached copy; a new source is served from the provider
// until CacheCollectionArtwork stores it.
func (r *BoxSetRepository) UpsertCollection(ctx context.Context, c TMDBMovieCollection) error {
	members := c.MemberTMDBIDs
	if members == nil {
		members = []int64{}
	}
	_, err := r.pool.Exec(ctx, `
		INSERT INTO tmdb_movie_collections (tmdb_collection_id, name, overview, poster_path, poster_source_path, backdrop_path, backdrop_source_path, member_tmdb_ids, language, fetched_at)
		VALUES ($1, $2, $3, $4, $4, $5, $5, $6, $7, now())
		ON CONFLICT (tmdb_collection_id) DO UPDATE SET
			name = EXCLUDED.name,
			language = EXCLUDED.language,
			overview = EXCLUDED.overview,
			poster_path = CASE WHEN tmdb_movie_collections.poster_source_path = EXCLUDED.poster_source_path
				THEN tmdb_movie_collections.poster_path ELSE EXCLUDED.poster_path END,
			poster_thumbhash = CASE WHEN tmdb_movie_collections.poster_source_path = EXCLUDED.poster_source_path
				THEN tmdb_movie_collections.poster_thumbhash ELSE '' END,
			poster_source_path = EXCLUDED.poster_source_path,
			backdrop_path = CASE WHEN tmdb_movie_collections.backdrop_source_path = EXCLUDED.backdrop_source_path
				THEN tmdb_movie_collections.backdrop_path ELSE EXCLUDED.backdrop_path END,
			backdrop_thumbhash = CASE WHEN tmdb_movie_collections.backdrop_source_path = EXCLUDED.backdrop_source_path
				THEN tmdb_movie_collections.backdrop_thumbhash ELSE '' END,
			backdrop_source_path = EXCLUDED.backdrop_source_path,
			member_tmdb_ids = EXCLUDED.member_tmdb_ids,
			fetched_at = EXCLUDED.fetched_at,
			updated_at = now()`,
		c.ID, c.Name, c.Overview, c.PosterSourcePath, c.BackdropSourcePath, members, c.Language)
	if err != nil {
		return fmt.Errorf("storing tmdb collection: %w", err)
	}
	return nil
}

// CollectionArtworkSlot names one cached image of a collection.
type CollectionArtworkSlot string

const (
	BoxSetPosterSlot   CollectionArtworkSlot = "poster"
	BoxSetBackdropSlot CollectionArtworkSlot = "backdrop"
)

// CollectionArtworkDue is one collection image served from its provider URL.
type CollectionArtworkDue struct {
	CollectionID int64
	Slot         CollectionArtworkSlot
	SourcePath   string
}

// CollectionArtworkNeedingCache returns up to limit collection images that are
// served from their provider URL rather than a cached copy.
func (r *BoxSetRepository) CollectionArtworkNeedingCache(ctx context.Context, limit int, skip []int64) ([]CollectionArtworkDue, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT tmdb_collection_id, slot, source FROM (
			SELECT tmdb_collection_id, 'poster' AS slot, poster_source_path AS source
			FROM tmdb_movie_collections WHERE poster_source_path <> '' AND poster_path = poster_source_path
			UNION ALL
			SELECT tmdb_collection_id, 'backdrop', backdrop_source_path
			FROM tmdb_movie_collections WHERE backdrop_source_path <> '' AND backdrop_path = backdrop_source_path
		) due
		WHERE NOT (tmdb_collection_id = ANY($2::bigint[]))
		ORDER BY tmdb_collection_id, slot
		LIMIT $1`, limit, nonNilSlice(skip))
	if err != nil {
		return nil, fmt.Errorf("querying collection artwork to cache: %w", err)
	}
	defer rows.Close()
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (CollectionArtworkDue, error) {
		var d CollectionArtworkDue
		var slot string
		err := row.Scan(&d.CollectionID, &slot, &d.SourcePath)
		d.Slot = CollectionArtworkSlot(slot)
		return d, err
	})
}

// SetCollectionArtwork records the cached copy of a collection image, unless
// the image's source changed while it was being cached.
func (r *BoxSetRepository) SetCollectionArtwork(ctx context.Context, id int64, slot CollectionArtworkSlot, sourcePath, path, thumbhash string) error {
	var sql string
	switch slot {
	case BoxSetPosterSlot:
		sql = `UPDATE tmdb_movie_collections SET poster_path = $3, poster_thumbhash = $4, updated_at = now()
			WHERE tmdb_collection_id = $1 AND poster_source_path = $2`
	case BoxSetBackdropSlot:
		sql = `UPDATE tmdb_movie_collections SET backdrop_path = $3, backdrop_thumbhash = $4, updated_at = now()
			WHERE tmdb_collection_id = $1 AND backdrop_source_path = $2`
	default:
		return fmt.Errorf("unknown collection artwork slot %q", slot)
	}
	if _, err := r.pool.Exec(ctx, sql, id, sourcePath, path, thumbhash); err != nil {
		return fmt.Errorf("recording cached collection artwork: %w", err)
	}
	return nil
}

// TouchCollection marks a collection fetched in language without changing
// it, so one TMDB no longer serves is not fetched again on every run.
func (r *BoxSetRepository) TouchCollection(ctx context.Context, id int64, language string) error {
	_, err := r.pool.Exec(ctx, `UPDATE tmdb_movie_collections SET fetched_at = now(), language = $2 WHERE tmdb_collection_id = $1`, id, language)
	if err != nil {
		return fmt.Errorf("touching tmdb collection: %w", err)
	}
	return nil
}

// DeleteUnusedCollections deletes the stored collections no movie of a box
// set library belongs to any more, such as one whose last movie left the
// catalog or whose library turned box sets off, so their rows and cached
// artwork do not outlive them. The delete trigger queues the artwork for
// collection. A collection a movie joins again is fetched anew.
func (r *BoxSetRepository) DeleteUnusedCollections(ctx context.Context) (int64, error) {
	tag, err := r.pool.Exec(ctx, `
		DELETE FROM tmdb_movie_collections c
		WHERE NOT EXISTS (
			SELECT 1 FROM media_item_tmdb_collections m
			WHERE m.tmdb_collection_id = c.tmdb_collection_id AND `+currentBoxSetMember+`)`)
	if err != nil {
		return 0, fmt.Errorf("deleting unused tmdb collections: %w", err)
	}
	return tag.RowsAffected(), nil
}

// BoxSetLibrary is a library's box set settings.
type BoxSetLibrary struct {
	ID        int
	Type      string
	MinMovies int
	InSearch  bool
}

// BoxSetLibraries returns the enabled libraries with box sets on.
func (r *BoxSetRepository) BoxSetLibraries(ctx context.Context) ([]BoxSetLibrary, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT id, type, box_set_min_movies, box_sets_in_search
		FROM media_folders WHERE box_sets_enabled AND enabled IS NOT FALSE ORDER BY sort_order, id`)
	if err != nil {
		return nil, fmt.Errorf("querying box set libraries: %w", err)
	}
	defer rows.Close()
	var out []BoxSetLibrary
	for rows.Next() {
		var l BoxSetLibrary
		if err := rows.Scan(&l.ID, &l.Type, &l.MinMovies, &l.InSearch); err != nil {
			return nil, fmt.Errorf("scanning box set library: %w", err)
		}
		if LibraryTypeSupportsBoxSets(l.Type) {
			out = append(out, l)
		}
	}
	return out, rows.Err()
}

// LibraryBoxSetMinMovies returns the minimum movie count of a library with
// box sets on, or ok=false when the library has them off or does not exist.
func (r *BoxSetRepository) LibraryBoxSetMinMovies(ctx context.Context, libraryID int) (minMovies int, ok bool, err error) {
	var libraryType string
	err = r.pool.QueryRow(ctx, `
		SELECT type, box_set_min_movies FROM media_folders
		WHERE id = $1 AND box_sets_enabled AND enabled IS NOT FALSE`, libraryID).Scan(&libraryType, &minMovies)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("querying library box set settings: %w", err)
	}
	if !LibraryTypeSupportsBoxSets(libraryType) {
		return 0, false, nil
	}
	return max(minMovies, MinBoxSetMinMovies), true, nil
}

// BoxSetGroups returns the box sets of one library as the viewer sees them:
// every stored collection with at least minMovies of its movies among the
// library movies access lets the viewer see. onlyCollections, when not nil,
// narrows the result to those collections.
func (r *CatalogResolver) BoxSetGroups(ctx context.Context, libraryID int, minMovies int, access AccessFilter, onlyCollections []int64) ([]BoxSetGroup, error) {
	if r == nil || r.itemRepo == nil {
		return nil, errors.New("catalog resolver requires an item repository")
	}
	def := QueryDefinition{MediaScope: playableTypeMovie, LibraryIDs: []int{libraryID}}
	executor := r.queryExecutorForScope(def.MediaScope, nil)
	return executor.boxSetGroups(ctx, def, access, minMovies, onlyCollections)
}

func (e *QueryExecutor) boxSetGroups(ctx context.Context, def QueryDefinition, access AccessFilter, minMovies int, onlyCollections []int64) ([]BoxSetGroup, error) {
	if e == nil || e.Pool == nil {
		return nil, errors.New("query executor requires a database pool")
	}
	with, from, args, err := e.visibleCollectionMovies(def, access)
	if err != nil {
		return nil, err
	}
	args = append(args, max(minMovies, MinBoxSetMinMovies))
	minIdx := len(args)
	only := ""
	if onlyCollections != nil {
		args = append(args, onlyCollections)
		only = fmt.Sprintf(" AND bsm.tmdb_collection_id = ANY($%d)", len(args))
	}
	sql := fmt.Sprintf(`%sSELECT bsm.tmdb_collection_id,
			array_agg(mi.content_id ORDER BY array_position(c.member_tmdb_ids, bsm.checked_tmdb_id) NULLS LAST, mi.year NULLS LAST, mi.content_id),
			COALESCE(min(mi.year), 0), COALESCE(max(mi.year), 0)
		%s%s
		GROUP BY bsm.tmdb_collection_id
		HAVING count(*) >= $%d
		ORDER BY bsm.tmdb_collection_id`,
		with, from, only, minIdx)
	rows, err := e.Pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("querying box sets: %w", err)
	}
	defer rows.Close()
	var groups []BoxSetGroup
	for rows.Next() {
		var g BoxSetGroup
		if err := rows.Scan(&g.CollectionID, &g.MemberContentIDs, &g.FirstYear, &g.LastYear); err != nil {
			return nil, fmt.Errorf("scanning box set: %w", err)
		}
		groups = append(groups, g)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading box sets: %w", err)
	}
	return groups, nil
}

// MovieBoxSet is the box set a movie's page shows: a BoxSetGroup the movie is
// a member of, in the library it was found in.
type MovieBoxSet struct {
	BoxSetGroup
	LibraryID int
}

// MovieBoxSet returns the box set of a movie as the viewer sees it: the
// movie's current collection in the first of its libraries with box sets on
// (only libraryID when it is not 0) where the viewer sees the movie and at
// least that library's minimum of the collection's movies. ok is false when
// there is none.
func (r *CatalogResolver) MovieBoxSet(ctx context.Context, contentID string, libraryID int, access AccessFilter) (MovieBoxSet, bool, error) {
	if r == nil || r.itemRepo == nil {
		return MovieBoxSet{}, false, errors.New("catalog resolver requires an item repository")
	}
	return r.queryExecutorForScope(playableTypeMovie, nil).movieBoxSet(ctx, contentID, libraryID, access)
}

func (e *QueryExecutor) movieBoxSet(ctx context.Context, contentID string, libraryID int, access AccessFilter) (MovieBoxSet, bool, error) {
	if e == nil || e.Pool == nil {
		return MovieBoxSet{}, false, errors.New("query executor requires a database pool")
	}
	rows, err := e.Pool.Query(ctx, `
		SELECT bsm.tmdb_collection_id, f.id, f.type, f.box_set_min_movies
		FROM media_items mi
		JOIN media_item_tmdb_collections bsm ON bsm.content_id = mi.content_id
			AND bsm.checked_tmdb_id::text = mi.tmdb_id AND bsm.tmdb_collection_id IS NOT NULL
		JOIN media_item_libraries mil ON mil.content_id = mi.content_id
		JOIN media_folders f ON f.id = mil.media_folder_id AND f.box_sets_enabled AND f.enabled IS NOT FALSE
		WHERE mi.content_id = $1 AND ($2 = 0 OR f.id = $2)
		ORDER BY f.sort_order, f.id`, contentID, libraryID)
	if err != nil {
		return MovieBoxSet{}, false, fmt.Errorf("querying movie box set libraries: %w", err)
	}
	type candidate struct {
		collectionID int64
		libraryID    int
		libraryType  string
		minMovies    int
	}
	candidates, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (candidate, error) {
		var c candidate
		err := row.Scan(&c.collectionID, &c.libraryID, &c.libraryType, &c.minMovies)
		return c, err
	})
	if err != nil {
		return MovieBoxSet{}, false, fmt.Errorf("reading movie box set libraries: %w", err)
	}
	for _, c := range candidates {
		if !LibraryTypeSupportsBoxSets(c.libraryType) {
			continue
		}
		def := QueryDefinition{MediaScope: playableTypeMovie, LibraryIDs: []int{c.libraryID}}
		groups, err := e.boxSetGroups(ctx, def, access, c.minMovies, []int64{c.collectionID})
		if err != nil {
			return MovieBoxSet{}, false, err
		}
		// The movie must be a member the viewer sees, or its page would
		// reveal a box set through a movie outside the viewer's access.
		if len(groups) == 1 && slices.Contains(groups[0].MemberContentIDs, contentID) {
			return MovieBoxSet{BoxSetGroup: groups[0], LibraryID: c.libraryID}, true, nil
		}
	}
	return MovieBoxSet{}, false, nil
}

// SearchBoxSetCollectionIDs returns up to limit stored collections that match
// query among the movies of libraryIDs the viewer can see, skipping the first
// offset: first those whose name contains every word of it, then those with
// at least two such movies whose titles do, case-insensitively. Name matches
// that open with a query word rank first, then those with a word that opens
// with one, then shorter names. Only movies
// access admits count, so a match cannot reveal a title the viewer may not
// see.
func (r *CatalogResolver) SearchBoxSetCollectionIDs(ctx context.Context, query string, libraryIDs []int, access AccessFilter, limit, offset int) ([]int64, error) {
	if r == nil || r.itemRepo == nil {
		return nil, errors.New("catalog resolver requires an item repository")
	}
	executor := r.queryExecutorForScope(playableTypeMovie, nil)
	return executor.searchBoxSetCollections(ctx, query, libraryIDs, access, limit, offset)
}

func (e *QueryExecutor) searchBoxSetCollections(ctx context.Context, query string, libraryIDs []int, access AccessFilter, limit, offset int) ([]int64, error) {
	if e == nil || e.Pool == nil {
		return nil, errors.New("query executor requires a database pool")
	}
	words := strings.Fields(strings.ToLower(query))
	if len(words) == 0 || len(libraryIDs) == 0 {
		return nil, nil
	}
	patterns := make([]string, 0, len(words))
	namePatterns := []string{}
	suffixPatterns := []string{}
	// Query words that open the stem, or open one of its words, rank a name
	// match: "harry" finds "Harry Potter" before "Dirty Harry", and "man"
	// finds "Ant-Man" before "Human".
	leadPatterns := make([]string, 0, len(words))
	wordStartPatterns := make([]string, 0, len(words))
	for _, word := range words {
		escaped := escapePrefixForLike(word)
		pattern := "%" + escaped + "%"
		patterns = append(patterns, pattern)
		leadPatterns = append(leadPatterns, escaped+"%")
		wordStartPatterns = append(wordStartPatterns, `[^[:alnum:]]`+regexp.QuoteMeta(word))
		if boxSetSuffixWords[word] {
			suffixPatterns = append(suffixPatterns, pattern)
		} else {
			namePatterns = append(namePatterns, pattern)
		}
	}
	with, from, args, err := e.visibleCollectionMovies(QueryDefinition{MediaScope: playableTypeMovie, LibraryIDs: libraryIDs}, access)
	if err != nil {
		return nil, err
	}
	bind := func(v any) int {
		args = append(args, v)
		return len(args)
	}
	allIdx, nameIdx, suffixIdx := bind(patterns), bind(namePatterns), bind(suffixPatterns)
	leadIdx, wordStartIdx := bind(leadPatterns), bind(wordStartPatterns)
	limitIdx, offsetIdx := bind(limit), bind(offset)
	visibleLibraryIDs, empty := access.LibraryScope(libraryIDs)
	if empty {
		return nil, nil
	}
	indexed := slices.ContainsFunc(words, func(word string) bool {
		return !commonShortWords[word] && boxSetSearchIndexed.MatchString(word)
	})
	firstPage := offset == 0 && !access.Active() && access.AllowedContentIDs == nil
	var large bool
	if indexed || firstPage {
		// Without an index term, finding the matches reads the titles of the
		// whole server, which only pays off when the searched libraries hold
		// most of them. The planner's row estimate is close enough for that.
		if err := e.Pool.QueryRow(ctx, `SELECT EXISTS (
				SELECT 1 FROM media_item_libraries WHERE media_folder_id = ANY($1)
				OFFSET CASE WHEN $3 THEN $2::bigint
					ELSE GREATEST($2, (SELECT reltuples::bigint / 2 FROM pg_class WHERE oid = 'media_items'::regclass)) END)`,
			searchPlanArgs([]any{visibleLibraryIDs, boxSetSearchMinTitles, indexed})...).Scan(&large); err != nil {
			return nil, fmt.Errorf("sizing box set libraries: %w", err)
		}
	}
	// Name matches come first: those whose stem opens with a query word,
	// then those with a word that does, then the rest; within each, shorter
	// names, then box sets with more movies the viewer sees.
	nameRank := func(stem string) string {
		return fmt.Sprintf(`CASE WHEN %[1]s LIKE ANY($%[2]d::text[]) THEN 0 WHEN %[1]s ~ ANY($%[3]d::text[]) THEN 1 ELSE 2 END`,
			stem, leadIdx, wordStartIdx)
	}
	var q rowQuerier = e.Pool
	if large {
		// A large search can take several reads. Keep them on the same
		// version of the catalog.
		tx, err := e.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		if err != nil {
			return nil, fmt.Errorf("starting box set search: %w", err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		q = tx
		var matches []int64
		var narrow bool
		if indexed {
			if matches, narrow, err = boxSetSearchMatches(ctx, q, patterns, namePatterns, suffixPatterns); err != nil {
				return nil, err
			}
		}
		if !narrow && firstPage {
			page := with + firstBroadBoxSetPageSQL(from, nameRank("c.stem"), boxSetNameMatchSQL("c.stem", allIdx, nameIdx, suffixIdx), allIdx, limitIdx)
			// The page has no use for the offset, which is bound last.
			ids, ok, err := firstBroadBoxSetPage(ctx, q, page, args[:offsetIdx-1])
			if err != nil || ok {
				return ids, err
			}
		}
		// Without an index term this reads every movie title, so it waits
		// until the page above came up short, which usually means few match.
		// Ranking every box set would take longer.
		if !indexed {
			if matches, narrow, err = boxSetSearchMatches(ctx, q, patterns, namePatterns, suffixPatterns); err != nil {
				return nil, err
			}
		}
		if narrow {
			if len(matches) == 0 {
				return nil, nil
			}
			// Named by movie, not by collection: with excluded tags, PostgreSQL
			// prices each lookup by movie as if it built the tagged list again,
			// and reads every movie the viewer may see instead.
			from += fmt.Sprintf(` AND mi.content_id = ANY(ARRAY(
				SELECT m.content_id FROM media_item_tmdb_collections m WHERE m.tmdb_collection_id = ANY($%d::bigint[])))`, bind(matches))
			args = searchPlanArgs(args)
		}
	}
	nameMatch := boxSetNameMatchSQL(boxSetStemSQL, allIdx, nameIdx, suffixIdx)
	// Grouping the movies the viewer can see by collection keeps only
	// collections with such a movie, so matches elsewhere do not use up the
	// candidates a page reads.
	sql := fmt.Sprintf(`%sSELECT bsm.tmdb_collection_id
		%s
		GROUP BY bsm.tmdb_collection_id, c.name
		HAVING %[6]s
			OR count(*) FILTER (WHERE lower(mi.title) LIKE ALL($%[3]d::text[])) >= 2
		ORDER BY CASE WHEN %[6]s THEN %[8]s END NULLS LAST,
			CASE WHEN %[6]s THEN length(%[7]s) END NULLS LAST,
			count(DISTINCT mi.content_id) DESC, bsm.tmdb_collection_id
		LIMIT $%[4]d OFFSET $%[5]d`,
		with, from, allIdx, limitIdx, offsetIdx, nameMatch, boxSetStemSQL, nameRank(boxSetStemSQL))
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("searching box sets: %w", err)
	}
	defer rows.Close()
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return nil, fmt.Errorf("reading box set search: %w", err)
	}
	return ids, nil
}

// firstBroadBoxSetPage runs a firstBroadBoxSetPageSQL query. ok is false when
// it could not settle the page.
func firstBroadBoxSetPage(ctx context.Context, q rowQuerier, sql string, args []any) (ids []int64, ok bool, err error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, false, fmt.Errorf("searching first box sets: %w", err)
	}
	pages, err := pgx.CollectRows(rows, pgx.RowTo[[]int64])
	if err != nil {
		return nil, false, fmt.Errorf("reading first box sets: %w", err)
	}
	if len(pages) == 0 {
		return nil, false, nil
	}
	return pages[0], true, nil
}

// firstBroadBoxSetPageSQL finds the first page of a search many box sets match
// without ranking them all. Stored links bound each set's visible count from
// above. Visit sets in their best possible order, then rerank the matches by
// visible count. When the page beats the last checked bound, no unchecked set
// can overtake it. Otherwise, or when too few of the checked sets match, it
// returns no row.
func firstBroadBoxSetPageSQL(from, nameRank, nameMatch string, allIdx, limitIdx int) string {
	names := fmt.Sprintf(`SELECT c.tmdb_collection_id, %s AS name_rank, length(c.stem) AS name_length
		FROM (
			SELECT c.tmdb_collection_id, c.name, %s AS stem
			FROM tmdb_movie_collections c
			WHERE lower(c.name) LIKE ANY($%d::text[])
			OFFSET 0
		) c WHERE %s`, nameRank, boxSetStemSQL, allIdx, nameMatch)
	visible := fmt.Sprintf(`CROSS JOIN LATERAL (
		SELECT count(*) AS members
		%s AND bsm.tmdb_collection_id = hit.tmdb_collection_id
		HAVING count(*) > 0 AND (hit.name_rank IS NOT NULL
			OR count(*) FILTER (WHERE lower(mi.title) LIKE ALL($%d::text[])) >= 2)
	) visible`, from, allIdx)
	// Allow sparse title matches up to 12 candidates per slot, but check
	// at most two pages of qualifying sets. Negated counts preserve the
	// descending tie-break in the two lexicographic keys.
	const order = "name_rank, name_length, possible DESC, tmdb_collection_id"
	checked := fmt.Sprintf(`SELECT hit.tmdb_collection_id,
			ARRAY[COALESCE(name_rank, 3), COALESCE(name_length, 0), -possible, tmdb_collection_id] AS best,
			ARRAY[COALESCE(name_rank, 3), COALESCE(name_length, 0), -members, tmdb_collection_id] AS actual
		FROM (
			SELECT tmdb_collection_id, name_rank, name_length, possible
			FROM (
				SELECT tmdb_collection_id, count(*) AS possible
				FROM media_item_tmdb_collections WHERE tmdb_collection_id IS NOT NULL
				GROUP BY tmdb_collection_id
			) sizes
			LEFT JOIN (%[2]s) by_name USING (tmdb_collection_id)
			WHERE name_rank IS NOT NULL OR possible >= 2
			ORDER BY %[1]s LIMIT LEAST(12 * $%[4]d::bigint, 512)
		) hit
		%[3]s
		ORDER BY %[1]s LIMIT 2 * $%[4]d`, order, names, visible, limitIdx)
	return fmt.Sprintf(`SELECT array_agg(tmdb_collection_id ORDER BY actual)
		FROM (
			SELECT tmdb_collection_id, actual, max(best) OVER () AS last_checked
			FROM (%[1]s) checked
			ORDER BY actual LIMIT $%[2]d
		) page
		HAVING count(*) = $%[2]d AND bool_and(actual <= last_checked)`, checked, limitIdx)
}

// boxSetNameMatchSQL reports whether c's name matches a search: one query word
// is in its stem, the other words are too, and the suffix words are either
// there or answered by its suffix. After the stem expression come the placeholders of the
// patterns of all words, of the words outside boxSetSuffixWords, and of those
// in it.
func boxSetNameMatchSQL(stem string, allIdx, nameIdx, suffixIdx int) string {
	return fmt.Sprintf(`(%[1]s LIKE ANY($%[3]d::text[]) AND %[1]s LIKE ALL($%[4]d::text[]) AND (%[2]s OR %[1]s LIKE ALL($%[5]d::text[])))`,
		stem, boxSetSuffixedSQL, allIdx, nameIdx, suffixIdx)
}

// boxSetSearchIndexed matches a query word idx_media_items_movie_title_trgm
// can look up. It holds three-character sequences, so a shorter word reads all
// of it, and in some database locales it holds none of other scripts.
var boxSetSearchIndexed = regexp.MustCompile(`[a-z0-9]{3}`)

// boxSetSearchMinTitles is the most titles the searched libraries a viewer can
// open may hold for a search to read all their box set movies. That is quick,
// while finding matches first reads names and titles of the whole server, which
// costs a small library more than it saves beside a large one. It is a variable
// so a test can lower it.
var boxSetSearchMinTitles = 20_000

// boxSetSearchMatches returns every stored collection a box set search could
// list, so the search can skip the movies of all others: those whose name
// matches, and those with two matching titles. It applies no access rules and
// may name a collection the viewer sees nothing of, so callers must still
// check each one. narrow is false when too many match for that to help. A
// search without a usable index term reads every movie title here.
func boxSetSearchMatches(ctx context.Context, q rowQuerier, patterns, namePatterns, suffixPatterns []string) (ids []int64, narrow bool, err error) {
	args := []any{patterns, namePatterns, suffixPatterns}
	titleMatch := ""
	for _, pattern := range patterns {
		// The index serves a LIKE a word, not LIKE ALL.
		args = append(args, pattern)
		titleMatch += fmt.Sprintf(" AND lower(t.title) LIKE $%d", len(args))
	}
	// Names are listed first so that PostgreSQL normally reaches the limit for a
	// common word before it reads any title. The plain LIKE on the name spares
	// most names the slower expressions in the match. A collection found both
	// ways counts twice toward the limit.
	rows, err := q.Query(ctx, fmt.Sprintf(`
		SELECT found.id, most.sets
		FROM (SELECT count(*) / 10 AS sets FROM tmdb_movie_collections) most
		CROSS JOIN LATERAL (
			SELECT c.tmdb_collection_id AS id FROM tmdb_movie_collections c
			WHERE lower(c.name) LIKE ALL($2::text[]) AND %s
			UNION ALL
			(SELECT m.tmdb_collection_id FROM media_items t
			JOIN media_item_tmdb_collections m ON m.content_id = t.content_id AND m.tmdb_collection_id IS NOT NULL
			WHERE t.type = 'movie'%s
			GROUP BY m.tmdb_collection_id HAVING count(*) >= 2)
			LIMIT most.sets + 1
		) found`, boxSetNameMatchSQL(boxSetStemSQL, 1, 2, 3), titleMatch), searchPlanArgs(args)...)
	if err != nil {
		return nil, false, fmt.Errorf("matching box sets: %w", err)
	}
	var most int64
	ids, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (id int64, err error) {
		err = row.Scan(&id, &most)
		return id, err
	})
	if err != nil {
		return nil, false, fmt.Errorf("reading box set matches: %w", err)
	}
	if int64(len(ids)) > most {
		return nil, false, nil
	}
	return ids, true, nil
}

// visibleCollectionMovies renders the movies of def that access lets the
// viewer see and whose current TMDB movie is in a stored collection, as mi
// (the movie), bsm (its collection lookup) and c (the collection). with goes
// before the SELECT and from after its select list; args binds both, so
// further arguments start at $len(args)+1.
func (e *QueryExecutor) visibleCollectionMovies(def QueryDefinition, access AccessFilter) (with, from string, args []any, err error) {
	access.NamePrefix = ""
	plan, err := e.buildPreviewPagePlan(def, access, 1, 0)
	if err != nil {
		return "", "", nil, err
	}
	args = append(append([]any{}, plan.cteArgs...), plan.args...)
	from = fmt.Sprintf(`%s
		JOIN media_item_tmdb_collections bsm ON bsm.content_id = mi.content_id AND bsm.checked_tmdb_id::text = mi.tmdb_id
		JOIN tmdb_movie_collections c ON c.tmdb_collection_id = bsm.tmdb_collection_id
		%s AND bsm.tmdb_collection_id IS NOT NULL`, plan.fromClauseCount, browseFilterPrefix(plan.whereClause))
	return plan.withClause(), from, args, nil
}

// nonNilSlice binds an absent skip list as an empty array: ANY of NULL is
// NULL, which would exclude every row.
func nonNilSlice[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
