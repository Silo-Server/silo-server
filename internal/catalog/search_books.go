package catalog

import (
	"fmt"
	"slices"
	"strings"
)

// A book's row has the text of its source edition (see book_shown.go). A search
// must not find the book by that text for a viewer who may not see that edition:
// it would tell them which hidden edition the book has. What they may see finds it:
// the titles, overviews, people and aliases of their editions.

// bookSearch is how a PostgreSQL search finds the books among its results.
type bookSearch struct {
	// editions admits the editions the viewer may see (foundEditionConditions). It is
	// "" when the search returns no books.
	editions string
	// limited is set for a viewer who may not see every title. The row of a book then
	// finds it only by what an admin wrote there. Its editions find it by the rest.
	limited bool
}

// newBookSearch is the bookSearch for items of types, empty for any.
func newBookSearch(types []string, filter AccessFilter, args *[]any, argIdx *int) bookSearch {
	if rowsJudgedAmong(types, filter.withoutAbsentBooks(types)) == everyRow {
		return bookSearch{}
	}
	return bookSearch{editions: foundEditionConditions(filter, args, argIdx), limited: filter.NarrowsCatalog()}
}

// ownText are the conditions under which the item alias is found by the text of its
// own row that the lock field covers.
func (b bookSearch) ownText(alias string, field int) []string {
	if !b.limited {
		return nil
	}
	return []string{fmt.Sprintf("(%[1]s.type <> '%[2]s' OR %[3]d = ANY(%[1]s.locked_fields))", alias, bookItemType, field)}
}

// showsSource holds when the viewer may see the edition that the text of the book
// bookID is from.
func (b bookSearch) showsSource(bookID string) string {
	return `EXISTS (
				SELECT 1 FROM book_works bw
				JOIN book_editions be ON be.edition_content_id = bw.source_edition_id AND be.work_content_id = bw.work_content_id
				JOIN media_items edition ON edition.content_id = be.edition_content_id
				WHERE bw.work_content_id = ` + bookID + ` AND ` + b.editions + `)`
}

// aliases selects the aliases mia that match, each with the item it finds. For a
// limited viewer that of an edition finds its book, and those of a book, the
// translations of its source edition's title, find it when they may see that edition.
// The aliases of editions are left out for everyone else: the join slowed a search
// that many aliases match by up to a fifth.
func (b bookSearch) aliases(match string) string {
	if !b.limited {
		return "SELECT mia.content_id, mia.normalized_title FROM media_item_aliases mia WHERE " + match
	}
	// The edition is looked up for each alias of a book. Joined, all of media_items is
	// read for them.
	return `SELECT COALESCE(link.work_content_id, mia.content_id) AS content_id, mia.normalized_title
			FROM media_item_aliases mia
			LEFT JOIN book_editions link ON link.edition_content_id = mia.content_id
			LEFT JOIN book_works bw ON bw.work_content_id = mia.content_id
			WHERE ` + match + ` AND CASE WHEN link.work_content_id IS NULL AND bw.work_content_id IS NULL THEN TRUE ELSE EXISTS (
				SELECT 1 FROM media_items edition
				JOIN book_editions be ON be.edition_content_id = edition.content_id
				WHERE edition.content_id = COALESCE(link.edition_content_id, bw.source_edition_id) AND ` + b.editions + ` OFFSET 0) END`
}

// titles selects the titles of the editions that the viewer may see and that match, a
// condition on the edition's row, each with the book.
func (b bookSearch) titles(match string) string {
	return `SELECT be.work_content_id AS content_id, edition.title_normalized AS normalized_title
			FROM media_items edition
			JOIN book_editions be ON be.edition_content_id = edition.content_id
			WHERE ` + match + ` AND ` + b.editions
}

// names is aliases, with titles when the search returns books.
func (b bookSearch) names(titleMatch, aliasMatch string) string {
	if b.editions == "" {
		return b.aliases(aliasMatch)
	}
	return b.aliases(aliasMatch) + "\n\t\t\tUNION ALL\n\t\t\t" + b.titles(titleMatch)
}

// overviewSource is one way a search finds media items by an overview.
type overviewSource struct {
	from string
	// vector holds the overview.
	vector     string
	conditions []string
}

// overviews are the ways to find the items that conditions admit by their overview.
// For a limited viewer a book is found by the overview of an edition, unless an admin
// wrote the book's own, which is then the one it shows.
func (b bookSearch) overviews(conditions []string) []overviewSource {
	sources := []overviewSource{{
		from: "media_items mi", vector: mediaSearchOverviewVector,
		conditions: slices.Concat([]string{searchOverviewMatchCondition(mediaSearchOverviewVector)}, b.ownText("mi", fieldOverviewLocked), conditions),
	}}
	if !b.limited {
		return sources
	}
	return append(sources, overviewSource{
		from: `media_items mi JOIN (
				SELECT DISTINCT ON (be.work_content_id) be.work_content_id, edition.search_overview_vector
				FROM media_items edition
				JOIN book_editions be ON be.edition_content_id = edition.content_id
				WHERE ` + searchOverviewMatchCondition("edition.search_overview_vector") + ` AND ` + b.editions + `
				ORDER BY be.work_content_id, ` + overviewRankSQL("edition.search_overview_vector") + ` DESC
			) described ON described.work_content_id = mi.content_id`,
		vector:     "described.search_overview_vector",
		conditions: append([]string{fmt.Sprintf("NOT (%d = ANY(mi.locked_fields))", fieldOverviewLocked)}, conditions...),
	})
}

// bookText is what a search engine's document of a book says, by whether the viewer
// may read it. The document has the text of every edition.
type bookText struct {
	// SourceShown says that the viewer may see the edition the book's text is from.
	SourceShown *bool
	// Shown and Hidden are the texts of the editions the viewer may see, and of the
	// others. Both are empty when they may see all of them.
	Shown, Hidden []string
}

// joinBookTexts joins the bookText of the item hydrated_mi, as book. It reads the texts
// only for a book with an edition that the viewer may not see.
func (b bookSearch) joinBookTexts() string {
	if !b.limited {
		return ` CROSS JOIN (SELECT NULL::boolean AS source_shown, NULL::text[] AS shown, NULL::text[] AS hidden) book`
	}
	text := func(alias string, more ...string) string {
		return fmt.Sprintf(`concat_ws(' ', %[1]s.title, %[1]s.original_title, %[1]s.sort_title, %[1]s.year,
					array_to_string(%[1]s.genres, ' '), array_to_string(%[1]s.studios, ' '), array_to_string(%[1]s.networks, ' '), array_to_string(%[1]s.keywords, ' '),
					(SELECT string_agg(mia.title, ' ') FROM media_item_aliases mia WHERE mia.content_id = %[1]s.content_id)%[2]s)`, alias, strings.Join(more, ""))
	}
	people := func(alias string) string {
		return `(SELECT string_agg(p.name, ' ') FROM item_people ip JOIN people p ON p.id = ip.person_id WHERE ip.content_id = ` + alias + `.content_id)`
	}
	const editionsOf = `FROM book_editions be JOIN media_items edition ON edition.content_id = be.edition_content_id
				WHERE be.work_content_id = hydrated_mi.content_id`
	source := b.showsSource("hydrated_mi.content_id")
	return `
		LEFT JOIN LATERAL (
			SELECT bool_or(said.source_shown) AS source_shown,
				array_agg(said.text) FILTER (WHERE said.shown) AS shown,
				array_agg(said.text) FILTER (WHERE NOT said.shown) AS hidden
			FROM (
				SELECT (` + b.editions + `) IS TRUE AS shown, FALSE AS source_shown, ` + text("edition", ", ", people("edition")) + ` AS text
				` + editionsOf + `
				UNION ALL
				SELECT source.shown, source.shown, ` + text("hydrated_mi") + `
				FROM (SELECT ` + source + ` AS shown) source
				UNION ALL
				SELECT TRUE, FALSE, concat_ws(' ', hydrated_mi.title, hydrated_mi.original_title) WHERE ` + fmt.Sprintf("%d = ANY(hydrated_mi.locked_fields)", fieldNameLocked) + `
				UNION ALL
				SELECT TRUE, FALSE, ` + people("hydrated_mi") + ` WHERE ` + fmt.Sprintf("hydrated_mi.locked_fields && ARRAY[%d, %d]", fieldCastLocked, fieldCrewLocked) + `
			) said
			WHERE hydrated_mi.type = '` + bookItemType + `'
			  AND EXISTS (SELECT 1 ` + editionsOf + ` AND (` + b.editions + `) IS NOT TRUE)
		) book ON TRUE`
}

// findsByMeaning reports whether a search by meaning may find the book. A book's
// embedding is made of the text on its row.
func (t bookText) findsByMeaning() bool {
	return len(t.Hidden) == 0 || t.SourceShown != nil && *t.SourceShown
}

// finds reports whether a search for terms finds the book by what the viewer may read
// of it. A term that is in no text did not find it, since a search engine can leave out
// words, so it says nothing. One that only a hidden text has means that the viewer
// would not have found the book, or not as well.
func (t bookText) finds(terms [][]rune) bool {
	if len(t.Hidden) == 0 {
		return true
	}
	shown, hidden := textTokens(t.Shown), textTokens(t.Hidden)
	required := fuzzyRequiredWords(terms)
	found := false
	for i, term := range terms {
		switch {
		case !required[i]:
		case shown.have(term):
			found = true
		case hidden.have(term):
			return false
		}
	}
	return found
}

// searchTokens are the words of a text, and its adjacent words joined.
type searchTokens struct{ words, joined [][]rune }

func textTokens(texts []string) searchTokens {
	var tokens searchTokens
	for _, text := range texts {
		words := searchTerms(text)
		tokens.words = append(tokens.words, words...)
		tokens.joined = append(tokens.joined, joinAdjacentFuzzyTokens(words)...)
	}
	return tokens
}

// have reports whether a word of the text is term, starts with it or is a typo away
// from it, which is how a search engine matches words.
func (t searchTokens) have(term []rune) bool {
	return beginsFuzzyToken(term, t.words) || bestFuzzyTokenMatch(term, t.words, t.joined).ok
}

// searchTerms are the words of a text as search compares them.
func searchTerms(text string) [][]rune {
	var terms [][]rune
	for _, word := range strings.Fields(normalizeTitleForComparison(text)) {
		terms = append(terms, []rune(word))
	}
	return terms
}
