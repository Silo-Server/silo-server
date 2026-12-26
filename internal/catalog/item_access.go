package catalog

import (
	"fmt"
	"slices"
	"strings"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/librarykind"
)

// bookItemType is the media_items type of a book, whose editions are the
// audiobook and ebook items linked to it in book_editions.
const bookItemType = "book"

// editionItemTypes are the item types a book's editions have.
var editionItemTypes = []string{librarykind.FormatAudiobook, librarykind.FormatEbook}

// ItemRead describes the query whose media_items rows ApplyItemAccess limits.
type ItemRead struct {
	// Listed also demands that the item is in a library, as every listing and
	// count does (see InSomeLibraryWhere).
	Listed bool
	// History makes an exception to Listed for movies and shows: the query joins the
	// profile's own plays, among which a removed title still shows.
	History bool
	// Detail says that the query opens items by their IDs, or tells of such items. A
	// title that only the scanner's file removal grace holds still opens. A movie or show
	// that has neither a library nor a file opens only for a profile whose own History
	// shows it: another profile's plays may be all that keeps it.
	//
	// A query that sets neither Listed nor Detail asks for the limits alone.
	Detail bool
	// InLibrary says that the query already keeps to items in a library the
	// filter allows, by a join on media_item_libraries. The filter's
	// AllowedLibraryIDs must then name the libraries of that join: a book is
	// shown there only for an edition the viewer may see in one of them.
	InLibrary bool
	// OnePerBook leaves out an audiobook or ebook that belongs to a book, which
	// the query returns in its place (LinkedEditionExclusionWhere). Every list,
	// count and facet sets it, except one that means editions: Continue
	// Listening, or Audiobookshelf's.
	OnePerBook bool
	// Types are the item types the query keeps to by a condition of its own,
	// empty when it can return any. Without "book" among them, the conditions are
	// the ones for items with a rating of their own, and cost no more than that.
	// With "book" and one of its formats, a book needs a visible edition in that
	// format (see MediaScopeItemTypes).
	Types []string
	// ByKey says that the query finds its items by a key of its own, such as
	// IDs, a person or a profile's list, rather than by reading a library. The
	// editions of each book are then looked up one book at a time.
	ByKey bool
	// Fenced keeps the planner from turning the library conditions into joins,
	// for a search or a history. A join can hash a whole library to check a few
	// items. Until the first scan of a server has been analyzed, the planner takes a
	// library for small, and would start from all of it.
	Fenced bool
}

// inLibrary is r and the viewer's filter for a query that keeps to libraryID by
// a condition of its own. When the viewer may not use that library, both stay
// as they are, and the item must also be in a library they may use.
func (r ItemRead) inLibrary(libraryID int, filter AccessFilter) (ItemRead, AccessFilter) {
	if scoped, none := filter.LibraryScope([]int{libraryID}); !none {
		r.InLibrary, filter.AllowedLibraryIDs = true, scoped
	}
	return r, filter
}

// ApplyItemAccess appends everything the viewer's access demands of the
// media_items row alias: libraries, content rating, advisory age, excluded tags
// and excluded types. It is the one rule for "may this viewer see this item".
// Lists, facets, counts and reads by ID all use it.
//
// Most items are judged by their own row. A book is not: it has no rating, and
// its empty rating columns say nothing about who may see it (see
// docs/architecture/book-works.md). The viewer may see a book when they may see
// one of its editions, so a single edition must pass every limit at once. A
// book with one edition in an allowed library and another under the rating
// limit stays hidden unless one of the two is both. An edition is judged by its
// own row, like a movie.
func ApplyItemAccess(alias string, read ItemRead, filter AccessFilter, conditions *[]string, args *[]any, argIdx *int) {
	binds := accessBinds{filter: filter.withoutAbsentBooks(read.Types).inFormatOf(read.Types), args: args, argIdx: argIdx}
	*conditions = append(*conditions, binds.itemConditions(alias, read)...)
}

// rowsJudged says which rows of a query are judged by their own columns.
type rowsJudged int

const (
	// everyRow: the query returns no book.
	everyRow rowsJudged = iota
	// everyRowButBooks: it may return books beside other items.
	everyRowButBooks
	// noRow: it returns books only.
	noRow
)

// rowsJudgedAmong is the rowsJudged of a query that keeps to types, empty for
// any.
func rowsJudgedAmong(types []string, filter AccessFilter) rowsJudged {
	switch {
	case slices.Contains(filter.ExcludedMediaTypes, bookItemType), len(types) > 0 && !slices.Contains(types, bookItemType):
		return everyRow
	case len(types) == 1:
		return noRow
	default:
		return everyRowButBooks
	}
}

// accessBinds renders the conditions of one filter for the aliases of one
// query. It binds each limit once, when a condition first needs it, so the
// conditions on a book and on its editions share their arguments.
type accessBinds struct {
	filter AccessFilter
	args   *[]any
	argIdx *int

	allowed, disabled, tags, ceiling, advisory, titles, types, user, profile int
}

func (b *accessBinds) bind(position *int, value any) int {
	if *position == 0 {
		*b.args = append(*b.args, value)
		*position = *b.argIdx
		*b.argIdx++
	}
	return *position
}

func (b *accessBinds) itemConditions(alias string, read ItemRead) []string {
	id := alias + ".content_id"
	judged := rowsJudgedAmong(read.Types, b.filter)
	conditions := b.libraryConditions(alias, id, read, judged)
	if read.Fenced {
		conditions = fenced(conditions)
	}
	conditions = append(conditions, b.limitConditions(alias, id, judged)...)
	// A book is in the libraries of its editions. With no limit but a list of
	// allowed libraries, being in one of them is therefore enough.
	if judged != everyRow && (b.limitsEditions() || len(b.filter.DisabledLibraryIDs) > 0) {
		conditions = append(conditions, b.bookConditions(alias, judged, read)...)
	}
	// Where the query returns no books, their editions stand for themselves.
	mayReturnEditions := len(read.Types) == 0 || slices.ContainsFunc(read.Types, func(itemType string) bool {
		return slices.Contains(editionItemTypes, itemType)
	})
	if read.OnePerBook && mayReturnEditions && !slices.Contains(b.filter.ExcludedMediaTypes, bookItemType) {
		conditions = append(conditions, LinkedEditionExclusionWhere(alias))
	}
	return conditions
}

// fenced makes one condition of conditions that is tested row by row, see
// ItemRead.Fenced.
func fenced(conditions []string) []string {
	if len(conditions) == 0 {
		return nil
	}
	return []string{"COALESCE((SELECT " + strings.Join(conditions, " AND ") + " OFFSET 0), FALSE)"}
}

// libraryConditions are the library limits of the item id. They are separate
// EXISTS and NOT EXISTS subqueries, never tests of one joined membership: an
// item in an allowed and in a disabled library is hidden.
//
// The positive part holds for a book as well, because its memberships are the
// union of its editions'. A disabled library hides a book only when all of its
// other editions are hidden too, which bookConditions decides. That exemption
// is part of the subquery, so the planner still joins it.
func (b *accessBinds) libraryConditions(alias, id string, read ItemRead, judged rowsJudged) []string {
	allowed, disabled := 0, 0
	if b.filter.AllowedLibraryIDs != nil && !read.InLibrary {
		allowed = b.bind(&b.allowed, b.filter.AllowedLibraryIDs)
	}
	if len(b.filter.DisabledLibraryIDs) > 0 && judged != noRow {
		disabled = b.bind(&b.disabled, b.filter.DisabledLibraryIDs)
	}

	var conditions []string
	switch {
	case allowed > 0:
		conditions = append(conditions, fmt.Sprintf(
			"EXISTS (SELECT 1 FROM media_item_libraries mil WHERE mil.content_id = %s AND mil.media_folder_id = ANY($%d))", id, allowed))
	case read.InLibrary:
	case len(b.filter.DisabledLibraryIDs) > 0:
		// An item in no library must not pass a list of disabled ones.
		conditions = append(conditions, "EXISTS (SELECT 1 FROM media_item_libraries mil WHERE mil.content_id = "+id+")")
	case read.Listed && read.History && judged != noRow:
		conditions = append(conditions, "("+isVideoSQL(alias)+" OR "+InSomeLibraryWhere(id)+")")
	case read.Listed:
		conditions = append(conditions, InSomeLibraryWhere(id))
	case judged == everyRow:
		conditions = append(conditions, itemShownByFormatSQL(id))
	default:
		conditions = append(conditions, notHiddenByBookFormatSQL(id))
	}
	if read.Detail && judged != noRow && b.filter.seesEveryLibrary() {
		conditions = append(conditions, b.removedVideoCondition(alias, id))
	}
	if disabled > 0 {
		exemptBooks := ""
		if judged == everyRowButBooks {
			exemptBooks = " AND " + alias + ".type <> '" + bookItemType + "'"
		}
		conditions = append(conditions, fmt.Sprintf(
			"NOT EXISTS (SELECT 1 FROM media_item_libraries mil WHERE mil.content_id = %s AND mil.media_folder_id = ANY($%d)%s)", id, disabled, exemptBooks))
	}
	return conditions
}

// isVideoSQL holds for the movies and shows among the rows of alias, the only items whose
// metadata outlives their files and libraries (HasVideoPlaybackSQL).
func isVideoSQL(alias string) string {
	return alias + ".type IN ('" + playableTypeMovie + "', '" + playableTypeSeries + "')"
}

// removedVideoCondition is what ItemRead.Detail demands of a removed movie or show: that
// the profile's own History shows it, or an episode of it.
func (b *accessBinds) removedVideoCondition(alias, id string) string {
	opens := []string{"NOT " + isVideoSQL(alias), InSomeLibraryWhere(id), "EXISTS (SELECT 1 FROM media_files mf WHERE mf.content_id = " + id + ")"}
	if b.filter.UserID > 0 && b.filter.ProfileID != "" {
		opens = append(opens, fmt.Sprintf(`EXISTS (
			SELECT 1 FROM (
				SELECT %[1]s AS content_id
				UNION ALL
				SELECT e.content_id FROM episodes e WHERE e.series_id = %[1]s
			) target JOIN user_watch_history h ON h.media_item_id = target.content_id
			WHERE h.user_id = $%[2]d AND h.profile_id = $%[3]d AND %[4]s
		)`, id, b.bind(&b.user, b.filter.UserID), b.bind(&b.profile, b.filter.ProfileID), historyEntryVisibleSQL))
	}
	return "(" + strings.Join(opens, " OR ") + ")"
}

// limitConditions are the limits an item's own row decides: excluded tags, the
// rating and advisory-age limits, and excluded types. titleID is the title a
// tag or an allowance belongs to: the item itself, or an episode's series.
func (b *accessBinds) limitConditions(alias, titleID string, judged rowsJudged) []string {
	var conditions []string
	limits := b.filter.MaturityLimits
	// Apart from the allowance below: an allowance lifts rating limits, never an
	// excluded tag.
	if len(limits.ExcludedTags) > 0 {
		conditions = append(conditions, excludedTagsSQL(titleID, b.bind(&b.tags, limits.ExcludedTags)))
	}
	if ratings := b.ratingConditions(alias); len(ratings) > 0 && judged != noRow {
		var passes []string
		if judged == everyRowButBooks {
			passes = append(passes, alias+".type = '"+bookItemType+"'")
		}
		if len(limits.AllowedTitleIDs) > 0 {
			passes = append(passes, fmt.Sprintf("%s = ANY($%d)", titleID, b.bind(&b.titles, limits.AllowedTitleIDs)))
		}
		if len(passes) > 0 {
			ratings = []string{"((" + strings.Join(ratings, " AND ") + ") OR " + strings.Join(passes, " OR ") + ")"}
		}
		conditions = append(conditions, ratings...)
	}
	if excluded := b.filter.ExcludedMediaTypes; len(excluded) > 0 {
		conditions = append(conditions, fmt.Sprintf("NOT (%s.type = ANY($%d))", alias, b.bind(&b.types, excluded)))
	}
	return conditions
}

// ratingConditions renders the content-rating ceiling and the advisory-age
// limit for alias; together they are ANDed. A ceiling that resolves to no age
// renders matchNothingSQL alone and binds nothing.
func (b *accessBinds) ratingConditions(alias string) []string {
	limits := b.filter.MaturityLimits
	var conditions []string
	// access.HasCeiling, not a trimmed emptiness test: a stored " " is a set
	// ceiling nothing resolves under, so it falls through to the fail-closed
	// branch below instead of silently lifting the ceiling.
	if access.HasCeiling(limits.MaxContentRating) {
		age, ok := access.AgeForCeiling(limits.MaxContentRating)
		if !ok {
			// A ceiling that resolves to no age (unrated, or unrecognized) is
			// unusable, and an unusable parental control fails closed.
			return []string{matchNothingSQL}
		}
		conditions = append(conditions, contentRatingCeilingSQL(alias, limits.AllowUnratedContent, b.bind(&b.ceiling, *age)))
	}
	if limits.MaxAdvisoryAge > 0 {
		conditions = append(conditions, advisoryAgeLimitSQL(alias, limits.HidesUnadvised(), b.bind(&b.advisory, limits.MaxAdvisoryAge)))
	}
	return conditions
}

// limitsEditions reports whether the filter has a limit that an edition's own
// row decides, and that a book's row therefore cannot.
func (b *accessBinds) limitsEditions() bool {
	return b.filter.Active() || slices.ContainsFunc(b.filter.ExcludedMediaTypes, func(excluded string) bool {
		return slices.Contains(editionItemTypes, excluded)
	})
}

// bookConditions requires of a book that the viewer may see one of its
// editions, with every limit tested on that one edition.
//
// A read by key tests each book it finds with a subquery. OFFSET 0 keeps the
// planner from building the set of all visible books instead, and holds the
// subquery to index lookups when the statistics are out of date.
//
// A read of a library would run that subquery for every book it counts. So
// there the rule is "not one of the books without such an edition", which the
// planner joins by cost, for a page of thirty rows as for a whole count.
func (b *accessBinds) bookConditions(alias string, judged rowsJudged, read ItemRead) []string {
	bookID := alias + ".content_id"
	listed := read.Listed || read.InLibrary
	switch {
	case read.ByKey && judged == noRow:
		return []string{"EXISTS (" + b.visibleEditionSQL(bookID, listed) + " OFFSET 0)"}
	case read.ByKey:
		return []string{"(" + alias + ".type <> '" + bookItemType + "' OR EXISTS (" + b.visibleEditionSQL(bookID, listed) + " OFFSET 0))"}
	case judged == noRow:
		return []string{"EXISTS (" + b.visibleEditionSQL(bookID, listed) + ")"}
	}
	return []string{"NOT EXISTS (SELECT 1 FROM media_items book WHERE book.content_id = " + bookID + " AND book.type = '" + bookItemType +
		"' AND NOT EXISTS (" + b.visibleEditionSQL("book.content_id", listed) + "))"}
}

// visibleEditionSQL selects a row for each edition of a book the viewer may see.
func (b *accessBinds) visibleEditionSQL(bookID string, listed bool) string {
	const editionID = "be.edition_content_id"
	from := "book_editions be"
	conditions := []string{"be.work_content_id = " + bookID}
	conditions = append(conditions, b.libraryConditions("edition", editionID, ItemRead{Listed: listed}, everyRow)...)
	if b.limitsEditions() {
		from += " JOIN media_items edition ON edition.content_id = be.edition_content_id"
		conditions = append(conditions, b.limitConditions("edition", editionID, everyRow)...)
	}
	return "SELECT 1 FROM " + from + " WHERE " + strings.Join(conditions, " AND ")
}
