package catalog

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/models"
)

// shelfItem is an item judged by its own row: an edition, or a movie.
type shelfItem struct {
	kind      string
	libraries []string
	age       int // content_rating_age, 0 for unrated
	advisory  int // 0 for none
	tags      []string
	// kept is what still tells of an item in no library, beside its row: "" for a play of
	// the profile, and else one of the values below.
	kept string
}

const (
	keptByEpisode = "a play of its episode"
	keptByOther   = "a play of another profile"
	keptByFile    = "a play of another profile, and a file that is missing"
)

// shelfReading is what a read asks of an item beside the viewer's limits.
type shelfReading int

const (
	forLimits  shelfReading = iota // nothing
	forDetails                     // that the item opens by its ID
	forList                        // a library
	forHistory                     // a play of the profile, and a library unless it is a movie or show
)

// shelfViewer is a viewer's access as this test states it, apart from the SQL.
type shelfViewer struct {
	name     string
	ceiling  int // the age of maxRating, 0 for none
	advisory int
	tag      string
	allowed  []string
	disabled []string
	without  string // an item type their client never shows
}

// sees is the rule for one item: every limit, on this item.
func (v shelfViewer) sees(item shelfItem, reading shelfReading) bool {
	in := slices.DeleteFunc(slices.Clone(item.libraries), func(library string) bool {
		return library == "ebooks-only" && item.kind == "audiobook"
	})
	overlaps := func(libraries []string) bool {
		return slices.ContainsFunc(in, func(library string) bool { return slices.Contains(libraries, library) })
	}
	video, played := item.kind == "movie" || item.kind == "series", item.kept == "" || item.kept == keptByEpisode
	switch {
	case reading == forHistory && !played:
		return false
	case len(in) == 0 && (len(item.libraries) > 0 || v.allowed != nil || v.disabled != nil):
		return false // hidden by its format, or in no library
	case len(in) == 0 && (reading == forList || reading == forHistory && !video):
		return false
	case len(in) == 0 && reading == forDetails && video && !played && item.kept != keptByFile:
		return false // What keeps it is none of this profile's.
	case v.allowed != nil && !overlaps(v.allowed), overlaps(v.disabled):
		return false
	case v.without == item.kind:
		return false
	case v.ceiling > 0 && (item.age == 0 || item.age > v.ceiling), v.advisory > 0 && item.advisory > v.advisory:
		return false
	}
	return v.tag == "" || !slices.Contains(item.tags, v.tag)
}

// bookshelf is a few books and other items in the test database, with everything
// the catalog's reads can find them by, and the viewers who look at them.
type bookshelf struct {
	pool      *pgxpool.Pool
	prefix    string
	folders   map[string]int
	userID    int
	profileID string
	books     map[string][]shelfItem
	loose     map[string]shelfItem
	editions  map[string]shelfItem // by content ID
	all       []string             // every content ID
	viewers   []shelfViewer        // one without limits, with each limit, and with each two
}

func (s *bookshelf) id(name string) string {
	return s.prefix + "-" + strings.ReplaceAll(name, " ", "-")
}

func (s *bookshelf) filter(viewer shelfViewer) AccessFilter {
	filter := AccessFilter{UserID: s.userID, ProfileID: s.profileID}
	if viewer.ceiling > 0 {
		filter.MaxContentRating = "PG-13"
	}
	filter.MaxAdvisoryAge = viewer.advisory
	if viewer.tag != "" {
		filter.MaturityLimits = filter.WithExcludedTags([]string{viewer.tag})
	}
	for _, library := range viewer.allowed {
		filter.AllowedLibraryIDs = append(filter.AllowedLibraryIDs, s.folders[library])
	}
	for _, library := range viewer.disabled {
		filter.DisabledLibraryIDs = append(filter.DisabledLibraryIDs, s.folders[library])
	}
	if viewer.without != "" {
		filter.ExcludedMediaTypes = []string{viewer.without}
	}
	return filter
}

// visible is what the viewer may see, by this test's own rule. eachEdition adds
// the editions of books, which lists leave out.
func (s *bookshelf) visible(viewer shelfViewer, reading shelfReading, eachEdition bool) []string {
	seen := []string{}
	for name, item := range s.loose {
		if viewer.sees(item, reading) {
			seen = append(seen, s.id(name))
		}
	}
	for name, held := range s.books {
		if slices.ContainsFunc(held, func(edition shelfItem) bool { return viewer.sees(edition, reading) }) {
			seen = append(seen, s.id(name))
		}
	}
	if eachEdition {
		for editionID, edition := range s.editions {
			if viewer.sees(edition, reading) {
				seen = append(seen, editionID)
			}
		}
	}
	slices.Sort(seen)
	return seen
}

func newBookshelf(t *testing.T) *bookshelf {
	t.Helper()
	pool := collectionSortTestPool(t)
	ctx := t.Context()
	prefix := fmt.Sprintf("shelf%d", time.Now().UnixNano())
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	t.Cleanup(func() {
		for _, sql := range []string{
			`DELETE FROM media_items WHERE content_id LIKE $1 || '%'`, `DELETE FROM media_folders WHERE name LIKE $1 || '%'`,
			`DELETE FROM people WHERE name LIKE $1 || '%'`, `DELETE FROM users WHERE username = $1`,
		} {
			if _, err := pool.Exec(context.Background(), sql, prefix); err != nil {
				t.Errorf("cleaning up: %v", err)
			}
		}
	})

	folders := map[string]int{}
	for name, formats := range map[string][]string{"a": {"audiobook", "ebook"}, "b": {"audiobook", "ebook"}, "ebooks-only": {"ebook"}} {
		var id int
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled, book_formats) VALUES ('books', $1, true, $2) RETURNING id`,
			prefix+name, formats).Scan(&id); err != nil {
			t.Fatal(err)
		}
		folders[name] = id
	}
	var userID int
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, password_hash, role) VALUES ($1, '', 'user') RETURNING id`, prefix).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	const profileID = "shelf"
	exec(`INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, $1), ('another', $2, 'another')`, profileID, userID)

	a, b, both := []string{"a"}, []string{"b"}, []string{"a", "b"}
	books := map[string][]shelfItem{
		"fine":               {{"audiobook", a, 8, 8, nil, ""}},
		"adult":              {{"audiobook", a, 17, 16, nil, ""}, {"ebook", b, 17, 16, nil, ""}},
		"unrated":            {{"ebook", a, 0, 0, nil, ""}},
		"rating or library":  {{"audiobook", a, 17, 8, nil, ""}, {"ebook", b, 8, 8, nil, ""}},
		"advice or library":  {{"audiobook", a, 8, 16, nil, ""}, {"ebook", b, 8, 8, nil, ""}},
		"tag or library":     {{"audiobook", a, 8, 8, []string{"gore"}, ""}, {"ebook", b, 8, 8, nil, ""}},
		"rating or advice":   {{"audiobook", a, 8, 16, nil, ""}, {"ebook", a, 17, 8, nil, ""}},
		"rating or tag":      {{"audiobook", b, 8, 8, []string{"gore"}, ""}, {"ebook", b, 17, 8, nil, ""}},
		"advice or tag":      {{"audiobook", a, 8, 16, nil, ""}, {"ebook", a, 8, 8, []string{"gore"}, ""}},
		"in both libraries":  {{"audiobook", both, 8, 8, nil, ""}, {"ebook", b, 17, 16, nil, ""}},
		"hidden":             {{"audiobook", []string{"ebooks-only"}, 8, 8, nil, ""}},
		"hidden twice":       {{"audiobook", []string{"ebooks-only"}, 8, 8, nil, ""}, {"audiobook", []string{"ebooks-only"}, 8, 8, nil, ""}},
		"rating or format":   {{"audiobook", []string{"ebooks-only"}, 8, 8, nil, ""}, {"ebook", []string{"ebooks-only"}, 17, 16, nil, ""}},
		"shown elsewhere":    {{"audiobook", []string{"ebooks-only", "b"}, 8, 8, nil, ""}},
		"file removal grace": {{"audiobook", nil, 8, 8, nil, ""}},
		"grace or format":    {{"audiobook", nil, 8, 8, nil, ""}, {"audiobook", []string{"ebooks-only"}, 8, 8, nil, ""}},
	}
	// Items of their own, judged by the same rule as before books existed.
	loose := map[string]shelfItem{
		"movie fine":     {"movie", a, 8, 8, nil, ""},
		"movie adult":    {"movie", a, 17, 16, nil, ""},
		"movie tagged":   {"movie", b, 8, 8, []string{"gore"}, ""},
		"series fine":    {"series", both, 8, 0, nil, ""},
		"loose fine":     {"audiobook", b, 8, 8, nil, ""},
		"loose adult":    {"ebook", a, 17, 16, nil, ""},
		"loose hidden":   {"audiobook", []string{"ebooks-only"}, 8, 8, nil, ""},
		"loose in grace": {"ebook", nil, 8, 8, nil, ""},
		// Removed: an audiobook or ebook goes by the grace alone, a movie or show by who played it.
		"loose of another":  {"audiobook", nil, 8, 8, nil, keptByOther},
		"movie removed":     {"movie", nil, 8, 8, nil, ""},
		"movie adult gone":  {"movie", nil, 17, 16, nil, ""},
		"movie of another":  {"movie", nil, 8, 8, nil, keptByOther},
		"movie in grace":    {"movie", nil, 8, 8, nil, keptByFile},
		"series removed":    {"series", nil, 8, 8, nil, keptByEpisode},
		"series of another": {"series", nil, 8, 8, nil, keptByOther},
	}

	shelf := &bookshelf{pool: pool, prefix: prefix, folders: folders, userID: userID, profileID: profileID, books: books, loose: loose, editions: map[string]shelfItem{}}
	id := shelf.id
	personID := time.Now().UnixNano()
	add := func(contentID string, item shelfItem) {
		t.Helper()
		var age, advisory *int
		if item.age > 0 {
			age = &item.age
		}
		if item.advisory > 0 {
			advisory = &item.advisory
		}
		tags := item.tags
		if tags == nil {
			tags = []string{}
		}
		// Title, genre and person name an item, so every read answers with items.
		exec(`INSERT INTO media_items (content_id, type, title, poster_path, genres, content_rating_age, advisory_age, custom_tags, tmdb_vote_average, tmdb_vote_count)
			VALUES ($1, $2, $3, $1, ARRAY[$1], $4, $5, $6, 9, 5000)`, contentID, item.kind, prefix+" "+contentID, age, advisory, tags)
		personID++
		exec(`INSERT INTO people (id, name) VALUES ($1, $2)`, personID, contentID)
		exec(`INSERT INTO item_people (id, content_id, person_id, kind) VALUES ($1, $2, $1, $3)`, personID, contentID, int(models.PersonKindAuthor))
		if item.kind != bookItemType {
			player, played := profileID, contentID
			switch item.kept {
			case keptByEpisode:
				played += "-pilot"
				exec(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title) VALUES ($1, $2, 1, 1, 'Pilot')`, played, contentID)
			case keptByFile:
				exec(`INSERT INTO media_files (content_id, media_folder_id, file_path, missing_since) VALUES ($1, $2, '/' || $1, now())`, contentID, folders["a"])
				fallthrough
			case keptByOther:
				player = "another"
			}
			exec(`INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, completed) VALUES ($1, $2, $3, $1, true)`, played, userID, player)
		}
		exec(`INSERT INTO user_favorites (user_id, profile_id, media_item_id) VALUES ($1, $2, $3)`, userID, profileID, contentID)
		exec(`INSERT INTO user_ratings (user_id, profile_id, media_item_id, rating) VALUES ($1, $2, $3, 5)`, userID, profileID, contentID)
		// Each item is alone in a server collection and in a personal one, both
		// under its own ID, so their covers name it.
		exec(`INSERT INTO library_collections (id, library_id, slug, title, collection_type) VALUES ($1, $2, $1, $1, 'manual')`, contentID, folders["a"])
		exec(`INSERT INTO library_collection_items (collection_id, media_item_id) VALUES ($1, $1)`, contentID)
		exec(`INSERT INTO user_personal_collections (id, user_id, profile_id, name) VALUES ($1, $2, $3, $1)`, contentID, userID, profileID)
		exec(`INSERT INTO user_personal_collection_items (user_id, collection_id, media_item_id) VALUES ($1, $2, $2)`, userID, contentID)
		for _, library := range item.libraries {
			exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, contentID, folders[library])
		}
	}
	for name, item := range loose {
		add(id(name), item)
		shelf.all = append(shelf.all, id(name))
	}
	for name, held := range books {
		add(id(name), shelfItem{kind: bookItemType})
		shelf.all = append(shelf.all, id(name))
		for i, edition := range held {
			editionID := fmt.Sprintf("%s-edition%d", id(name), i)
			add(editionID, edition)
			exec(`INSERT INTO book_editions (edition_content_id, work_content_id, link_source) VALUES ($1, $2, 'manual')`, editionID, id(name))
			// The link comes after the membership here, so state it again.
			exec(`UPDATE media_item_libraries SET first_seen_at = now() WHERE content_id = $1`, editionID)
			shelf.all, shelf.editions[editionID] = append(shelf.all, editionID), edition
			// The book has its genre and author from its editions.
			exec(`UPDATE media_items SET genres = ARRAY[$2] WHERE content_id = $1`, editionID, id(name))
			exec(`UPDATE item_people SET person_id = (SELECT person_id FROM item_people WHERE content_id = $2) WHERE content_id = $1`, editionID, id(name))
		}
	}

	// The rows are too few for autovacuum, and without statistics the plans are
	// not those of a library in use.
	exec(`ANALYZE media_items, media_item_libraries, book_editions, item_people, people, media_folders`)

	limits := []func(v *shelfViewer){
		func(v *shelfViewer) { v.name, v.ceiling = v.name+" rating", 13 },
		func(v *shelfViewer) { v.name, v.advisory = v.name+" age", 10 },
		func(v *shelfViewer) { v.name, v.tag = v.name+" tag", "gore" },
		func(v *shelfViewer) { v.name, v.allowed = v.name+" allowed-a", a },
		func(v *shelfViewer) { v.name, v.allowed = v.name+" allowed-b", b },
		func(v *shelfViewer) { v.name, v.disabled = v.name+" disabled-a", a },
		func(v *shelfViewer) { v.name, v.disabled = v.name+" disabled-b", b },
		func(v *shelfViewer) { v.name, v.without = v.name+" no-audiobooks", "audiobook" },
		// A type that no edition has.
		func(v *shelfViewer) { v.name, v.without = v.name+" no-episodes", "episode" },
	}
	shelf.viewers = []shelfViewer{{name: "no limits"}}
	for i, limit := range limits {
		one := shelfViewer{}
		limit(&one)
		shelf.viewers = append(shelf.viewers, one)
		for _, other := range limits[i+1:] {
			two := one
			other(&two)
			shelf.viewers = append(shelf.viewers, two)
		}
	}
	return shelf
}

// A viewer sees a book when one of its editions passes every one of their
// limits, in lists, facets, people, personal lists and reads by ID alike. The
// books here have editions that each pass a different half, so a rule that reads
// the book's own empty rating, or that lets two editions share the work, shows
// one of them to a viewer who may not see it.
//
// A list shows each book once: never beside its editions, which a read by ID
// still opens by the rule for any other item, and an edition without a book as
// itself. Only editions were played here, so history shows their books.
//
// A movie or show that was removed, with its files, stays in the history of a profile that
// played it, and opens for that profile alone. An audiobook or ebook has no such rule.
//
// It takes more than a second: every pair of limits runs through every read.
func TestViewerSeesBookThroughOneEditionDB(t *testing.T) {
	shelf := newBookshelf(t)
	reads := shelfReads(shelf)
	for _, viewer := range shelf.viewers {
		t.Run(viewer.name, func(t *testing.T) {
			t.Parallel()
			filter := shelf.filter(viewer)
			for _, read := range reads {
				seen := viewer
				if read.anyType {
					seen.without = ""
				}
				got, err := read.ids(t.Context(), filter)
				if err != nil {
					t.Fatalf("%s: %v", read.name, err)
				}
				slices.Sort(got)
				if expected := shelf.visible(seen, read.reading, read.eachEdition); !slices.Equal(got, expected) {
					for _, contentID := range shelf.all {
						shown, may := slices.Contains(got, contentID), slices.Contains(expected, contentID)
						if shown != may {
							t.Errorf("%s: %s shown = %v, want %v", read.name, strings.TrimPrefix(contentID, shelf.prefix+"-"), shown, may)
						}
					}
					if len(got) != len(expected) {
						t.Errorf("%s: %d rows, want %d", read.name, len(got), len(expected))
					}
				}
			}
			// The tabs of a library, for a viewer who may use it: what they may see
			// of it by an edition there.
			if viewer.allowed != nil && !slices.Contains(viewer.allowed, "a") || slices.Contains(viewer.disabled, "a") {
				return
			}
			inside := viewer
			inside.allowed = []string{"a"}
			groups, err := ListAudiobookGroups(t.Context(), shelf.pool, AudiobookGroupsQuery{LibraryID: shelf.folders["a"], GroupBy: AudiobookGroupByAuthor, Limit: 100}, filter)
			if err != nil {
				t.Fatal(err)
			}
			got := make([]string, 0, len(groups.Groups))
			for _, group := range groups.Groups {
				got = append(got, group.Name)
			}
			slices.Sort(got)
			expected := slices.DeleteFunc(shelf.visible(inside, forList, false), func(contentID string) bool {
				return strings.Contains(contentID, "-movie-") || strings.Contains(contentID, "-series-")
			})
			if !slices.Equal(got, expected) {
				t.Errorf("authors tab: %v, want %v", got, expected)
			}
		})
	}
}

type shelfRead struct {
	name    string
	reading shelfReading
	// eachEdition reads answer for an edition as for any item, and do not
	// show its book in its place.
	eachEdition bool
	// anyType reads are not told which item types the viewer's client leaves out.
	anyType bool
	ids     func(context.Context, AccessFilter) ([]string, error)
}

// shelfReads are the ways the catalog answers "which of all may this viewer
// see", one for each query that applies access on its own.
func shelfReads(shelf *bookshelf) []shelfRead {
	pool, prefix, all, userID, profileID := shelf.pool, shelf.prefix, shelf.all, shelf.userID, shelf.profileID
	items, browse, people, ratings := NewItemRepository(pool), NewBrowseRepository(pool), NewPersonRepository(pool), NewRatingsRepo(pool)
	idsOf := func(items []*models.MediaItem, err error) ([]string, error) {
		ids := make([]string, 0, len(items))
		for _, item := range items {
			ids = append(ids, item.ContentID)
		}
		return ids, err
	}
	keysOf := func(set map[string]bool, err error) ([]string, error) {
		ids := make([]string, 0, len(set))
		for contentID, ok := range set {
			if ok {
				ids = append(ids, contentID)
			}
		}
		return ids, err
	}
	scopeOf := func(filter AccessFilter) access.Scope {
		return access.Scope{UserID: filter.UserID, ProfileID: filter.ProfileID, AllowedLibraryIDs: filter.AllowedLibraryIDs, DisabledLibraryIDs: filter.DisabledLibraryIDs, MaturityLimits: filter.MaturityLimits}
	}
	filters := func(filter AccessFilter) BrowseFilters {
		return BrowseFilters{LibraryIDs: filter.AllowedLibraryIDs, DisabledLibraryIDs: filter.DisabledLibraryIDs, MaturityLimits: filter.MaturityLimits, ExcludedMediaTypes: filter.ExcludedMediaTypes, ContentIDs: all, Limit: 100}
	}
	return []shelfRead{
		{"read by ID", forDetails, true, false, func(ctx context.Context, filter AccessFilter) ([]string, error) {
			var ids []string
			for _, id := range all {
				if item, err := items.getAccessibleByID(ctx, id, filter); err == nil {
					ids = append(ids, item.ContentID)
				} else if !errors.Is(err, ErrItemNotFound) {
					return nil, err
				}
			}
			return ids, nil
		}},
		{"batch access", forDetails, true, false, func(ctx context.Context, filter AccessFilter) ([]string, error) {
			return keysOf(items.EnsureAccessibleIDs(ctx, all, filter))
		}},
		{"batch by ID", forDetails, true, false, func(ctx context.Context, filter AccessFilter) ([]string, error) {
			return idsOf(items.GetByIDsWithAccess(ctx, all, filter))
		}},
		{"limits alone", forLimits, true, true, func(ctx context.Context, filter AccessFilter) ([]string, error) {
			return keysOf(NewLibraryItemRepository(pool).FilterAccessibleContentIDs(ctx, all, filter.AllowedLibraryIDs, filter.DisabledLibraryIDs, filter.MaturityLimits))
		}},
		{"progress upload", forDetails, true, true, func(ctx context.Context, filter AccessFilter) ([]string, error) {
			return keysOf(NewLibraryItemRepository(pool).FilterProgressWriteIDs(ctx, all, scopeOf(filter)))
		}},
		{"progress page", forList, true, true, func(ctx context.Context, filter AccessFilter) ([]string, error) {
			return keysOf(FilterListedContentIDs(ctx, pool, all, scopeOf(filter)))
		}},
		{"person by ID", forDetails, false, false, func(ctx context.Context, filter AccessFilter) ([]string, error) {
			var names []string
			rows, err := pool.Query(ctx, `SELECT id, name FROM people WHERE name LIKE $1 || '%'`, prefix)
			if err != nil {
				return nil, err
			}
			credited, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct {
				ID   int64
				Name string
			}])
			for _, person := range credited {
				if _, visible := people.GetVisible(ctx, person.ID, filter); visible == nil {
					names = append(names, person.Name)
				}
			}
			return names, err
		}},
		{"ratings", forList, false, false, func(ctx context.Context, filter AccessFilter) ([]string, error) {
			page, err := ratings.ListPage(ctx, userID, profileID, filter, nil, 200)
			ids := make([]string, 0, len(page))
			for _, rating := range page {
				ids = append(ids, rating.MediaItemID)
			}
			return ids, err
		}},
		{"listed by ID", forList, false, false, func(ctx context.Context, filter AccessFilter) ([]string, error) {
			return idsOf(items.GetListedByIDsWithAccess(ctx, all, filter))
		}},
		{"personal list", forList, false, false, func(ctx context.Context, filter AccessFilter) ([]string, error) {
			page, err := items.ListVisiblePersonalPage(ctx, PersonalListFavorites, userID, profileID, filter, nil, 200)
			ids := make([]string, 0, len(page))
			for _, row := range page {
				ids = append(ids, row.MediaItemID)
			}
			return ids, err
		}},
		{"favorites", forList, false, false, func(ctx context.Context, filter AccessFilter) ([]string, error) {
			page, err := browse.BrowseFavorites(ctx, BrowseFavoritesFilters{UserID: userID, ProfileID: profileID, Limit: 100,
				AllowedLibraryIDs: filter.AllowedLibraryIDs, DisabledLibraryIDs: filter.DisabledLibraryIDs, MaturityLimits: filter.MaturityLimits, ExcludedMediaTypes: filter.ExcludedMediaTypes})
			if err != nil {
				return nil, err
			}
			return idsOf(page.Items, nil)
		}},
		{"browse", forList, false, false, func(ctx context.Context, filter AccessFilter) ([]string, error) {
			page, err := browse.Browse(ctx, filters(filter))
			if err != nil {
				return nil, err
			}
			return idsOf(page.Items, nil)
		}},
		{"browse by type", forList, false, false, func(ctx context.Context, filter AccessFilter) ([]string, error) {
			// Each type on its own, where a book's conditions take another form.
			var ids []string
			for _, kind := range []string{bookItemType, "movie", "series", "audiobook,ebook"} {
				typed := filters(filter)
				typed.Type = kind
				page, err := browse.Browse(ctx, typed)
				if err != nil {
					return nil, err
				}
				found, _ := idsOf(page.Items, nil)
				ids = append(ids, found...)
			}
			return ids, nil
		}},
		{"catalog page", forList, false, false, func(ctx context.Context, filter AccessFilter) ([]string, error) {
			filter.AllowedContentIDs = all
			page, err := NewCatalogResolver(browse, items).Resolve(ctx, CatalogRequest{Source: CatalogSourceQuery, Limit: 200, SkipTotal: true}, filter)
			if err != nil {
				return nil, err
			}
			return idsOf(page.Items, nil)
		}},
		{"rated row", forList, false, false, func(ctx context.Context, filter AccessFilter) ([]string, error) {
			filter.AllowedContentIDs = all
			return idsOf((&DiscoveryRepository{pool: pool}).ListByRatingThreshold(ctx, RatingFilter{Min: 8, MinVotes: 1, Filter: filter, Limit: 200}))
		}},
		{"search", forList, false, false, func(ctx context.Context, filter AccessFilter) ([]string, error) {
			found, _, err := items.Search(ctx, prefix, nil, 200, 0, filter)
			return idsOf(found, err)
		}},
		{"search hits", forList, false, false, func(ctx context.Context, filter AccessFilter) ([]string, error) {
			return idsOf(items.GetSearchItemsByIDsWithAccess(ctx, all, filter))
		}},
		{"genre facet", forList, false, false, func(ctx context.Context, filter AccessFilter) ([]string, error) {
			return listDistinctArrayColumnWithSource(ctx, pool, "genres", filters(filter), mediaItemsBaseRelation, "")
		}},
		{"whole genre facet", forList, false, false, func(ctx context.Context, filter AccessFilter) ([]string, error) {
			// Of the whole catalog, whose other genres are not the shelf's.
			everything := filters(filter)
			everything.ContentIDs = nil
			genres, err := listDistinctArrayColumnWithSource(ctx, pool, "genres", everything, mediaItemsBaseRelation, "")
			genres = slices.DeleteFunc(genres, func(genre string) bool { return !strings.HasPrefix(genre, prefix) })
			if err != nil {
				return nil, err
			}
			def := QueryDefinition{Groups: []QueryGroup{{Rules: []QueryRule{{Field: "title", Op: "begins_with", Value: prefix}}}}}
			counted, err := (&QueryExecutor{Pool: pool}).Count(ctx, def, filter)
			if err == nil && counted != len(genres) {
				err = fmt.Errorf("a count finds %d items, and the genres are of %d", counted, len(genres))
			}
			return genres, err
		}},
		{"author facet", forList, false, false, func(ctx context.Context, filter AccessFilter) ([]string, error) {
			return listDistinctPeopleByKindWithSource(ctx, pool, models.PersonKindAuthor, filters(filter), mediaItemsBaseRelation, "")
		}},
		{"author counts", forList, false, false, func(ctx context.Context, filter AccessFilter) ([]string, error) {
			// A name once for each title counted under it: a book is one.
			values, _, err := searchDistinctPeopleByKindWithSource(ctx, pool, models.PersonKindAuthor, filters(filter), mediaItemsBaseRelation, "", prefix+"%", 200)
			var names []string
			for _, value := range values {
				names = append(names, slices.Repeat([]string{value.Value}, value.Count)...)
			}
			return names, err
		}},
		{"history", forHistory, false, false, func(ctx context.Context, filter AccessFilter) ([]string, error) {
			page, err := NewCatalogResolver(browse, items).Resolve(ctx, CatalogRequest{Source: CatalogSourceHistory, Limit: 200, SkipTotal: true}, filter)
			if err != nil {
				return nil, err
			}
			return idsOf(page.Items, nil)
		}},
		{"history facet", forHistory, false, false, func(ctx context.Context, filter AccessFilter) ([]string, error) {
			scope, err := NewCatalogResolver(browse, items).facetSearchScope(ctx, CatalogRequest{Source: CatalogSourceHistory}, filter)
			if err != nil {
				return nil, err
			}
			return listDistinctArrayColumnWithSource(ctx, pool, "genres", scope.filters, scope.baseRelation, scope.mediaScope)
		}},
		{"server collection covers", forList, false, false, func(ctx context.Context, filter AccessFilter) ([]string, error) {
			covers, err := NewLibraryCollectionRepository(pool).ListCollectionCollageSources(ctx, all, filter)
			return slices.Collect(maps.Keys(covers)), err
		}},
		{"personal collection covers", forList, false, false, func(ctx context.Context, filter AccessFilter) ([]string, error) {
			covers := map[string][]string{}
			err := (&PersonalCollectionCollages{pool: pool}).listMemberSources(ctx, userID, all, filter, covers)
			return slices.Collect(maps.Keys(covers)), err
		}},
		{"people", forList, false, false, func(ctx context.Context, filter AccessFilter) ([]string, error) {
			found, err := people.SearchScoped(ctx, prefix, 200, "", filter)
			names := make([]string, 0, len(found))
			for _, person := range found {
				names = append(names, person.Name)
			}
			return names, err
		}},
	}
}

// Queries outside this package still pair library conditions of their own with
// ApplySectionAccessFilter. Until they move to ApplyItemAccess they may hide a
// book too much, but must never show one that the rule hides.
func TestSectionAccessNeverShowsAHiddenBookDB(t *testing.T) {
	pool := collectionSortTestPool(t)
	ctx := t.Context()
	prefix := fmt.Sprintf("section%d-", time.Now().UnixNano())
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1 || '%'`, prefix)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE name = $1`, prefix)
	})
	folder := func(formats ...string) (id int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled, book_formats) VALUES ('books', $1, true, $2) RETURNING id`, prefix, formats).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	books, ebooks := folder("audiobook", "ebook"), folder("ebook")
	exec(`INSERT INTO media_items (content_id, type, title, content_rating_age) VALUES
		($1 || 'adult', 'book', '', NULL), ($1 || 'adult-recording', 'audiobook', '', 17),
		($1 || 'off', 'book', '', NULL), ($1 || 'off-recording', 'audiobook', '', 8)`, prefix)
	exec(`INSERT INTO book_editions (edition_content_id, work_content_id, link_source) VALUES
		($1 || 'adult-recording', $1 || 'adult', 'manual'), ($1 || 'off-recording', $1 || 'off', 'manual')`, prefix)
	exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1 || 'adult-recording', $2), ($1 || 'off-recording', $3)`, prefix, books, ebooks)

	for _, tc := range []struct {
		name, id string
		filter   AccessFilter
		want     bool
	}{
		{"no limits", "adult", AccessFilter{}, true},
		{"its only edition is above the limit", "adult", AccessFilter{MaturityLimits: access.MaturityLimits{MaxContentRating: "PG-13", AllowUnratedContent: true}}, false},
		{"its format is switched off", "off", AccessFilter{}, false},
		{"its only edition is of a type the client leaves out", "adult", AccessFilter{ExcludedMediaTypes: []string{"audiobook"}}, false},
		{"the client leaves out books", "adult", AccessFilter{ExcludedMediaTypes: []string{"book"}}, false},
	} {
		var conditions []string
		args := []any{prefix + tc.id}
		argIdx := 2
		ApplyLibraryAccessFilter("mi.content_id", tc.filter, &conditions, &args, &argIdx)
		ApplySectionAccessFilter("mi", tc.filter, &conditions, &args, &argIdx)
		var shown bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media_items mi WHERE mi.content_id = $1 AND `+strings.Join(conditions, " AND ")+`)`, args...).Scan(&shown); err != nil {
			t.Fatal(err)
		}
		if shown != tc.want {
			t.Errorf("%s: shown = %v, want %v", tc.name, shown, tc.want)
		}
	}
}
