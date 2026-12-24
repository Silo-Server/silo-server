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
	// count does (see InSomeLibraryWhere). A read by ID leaves it unset, so a
	// title that only the scanner's file removal grace holds still opens.
	Listed bool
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
	// Whole says that the query reads every item it can return, to count them or to
	// reach one far down the order, and not just a page of them. Books are then found
	// from the editions the viewer may see, all at once.
	Whole bool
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

	allowed, disabled, tags, ceiling, advisory, titles, types, kinds int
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
	limitsBooks := b.limitsEditions() || len(b.filter.DisabledLibraryIDs) > 0
	if read.Whole && read.OnePerBook && !read.ByKey && !read.InLibrary && judged == everyRowButBooks && limitsBooks {
		return b.wholeConditions(id, read)
	}
	conditions := b.libraryConditions(alias, id, read, judged)
	if read.Fenced {
		conditions = fenced(conditions)
	}
	conditions = append(conditions, b.limitConditions(alias, id, judged)...)
	// A book is in the libraries of its editions. With no limit but a list of
	// allowed libraries, being in one of them is therefore enough.
	if judged != everyRow && limitsBooks {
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

// wholeConditions is itemConditions for a query that reads everything: the item id
// is among the visible items, each judged by its own row, where the book of an
// edition stands for it. Judging every row once costs less than looking up the
// editions of every book, but a page would wait for all of it.
func (b *accessBinds) wholeConditions(id string, read ItemRead) []string {
	const itemID = "shown.content_id"
	visible := b.libraryConditions("shown", itemID, ItemRead{Listed: read.Listed}, everyRow)
	visible = append(visible, b.limitConditions("shown", itemID, everyRow)...)
	kinds := "shown.type <> '" + bookItemType + "'"
	if len(read.Types) > 0 {
		kinds += fmt.Sprintf(" AND shown.type = ANY($%d)", b.bind(&b.kinds, read.Types))
	}
	conditions := []string{id + " IN (SELECT COALESCE(be.work_content_id, " + itemID + ")" +
		" FROM media_items shown LEFT JOIN book_editions be ON be.edition_content_id = " + itemID +
		" WHERE " + kinds + " AND " + strings.Join(visible, " AND ") + ")"}
	if tags := b.filter.ExcludedTags; len(tags) > 0 {
		conditions = append(conditions, excludedTagsSQL(id, b.bind(&b.tags, tags))) // a book's own
	}
	return conditions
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
	case read.Listed:
		conditions = append(conditions, InSomeLibraryWhere(id))
	case judged == everyRow:
		conditions = append(conditions, itemShownByFormatSQL(id))
	default:
		conditions = append(conditions, notHiddenByBookFormatSQL(id))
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
	conditions := []string{"be.work_content_id = " + bookID}
	conditions = append(conditions, b.libraryConditions("edition", editionID, ItemRead{Listed: listed}, everyRow)...)
	conditions = append(conditions, b.limitConditions("edition", editionID, everyRow)...)
	from := "book_editions be"
	if b.limitsEditions() {
		from += " JOIN media_items edition ON edition.content_id = be.edition_content_id"
	}
	return "SELECT 1 FROM " + from + " WHERE " + strings.Join(conditions, " AND ")
}
