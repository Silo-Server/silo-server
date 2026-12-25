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

// hitText is what the viewer may read of a hit of a search engine, which knows the text
// of every edition of a book. Whether the hit stays depends on this text alone. If a
// word in a hidden text made a difference, a viewer could try out words to learn it.
type hitText struct {
	// Partly is set for a book with an edition that the viewer may not see.
	Partly bool
	// SourceShown says that they may see the edition the text of such a book is from.
	SourceShown *bool
	// Shown are the texts they may read. It is empty unless Partly is set, or the texts
	// of all hits were asked for.
	Shown []string
}

// joinHitTexts joins seen and book, which have the hitText of the item hydrated_mi. With
// every, that has the text of each item, and not just of a book that is shown in part.
func (b bookSearch) joinHitTexts(every bool) string {
	text := func(alias string) string {
		return fmt.Sprintf(`concat_ws(' ', %[1]s.title, %[1]s.original_title, %[1]s.sort_title, %[1]s.year,
					array_to_string(%[1]s.genres, ' '), array_to_string(%[1]s.studios, ' '), array_to_string(%[1]s.networks, ' '), array_to_string(%[1]s.keywords, ' '),
					(SELECT string_agg(mia.title, ' ') FROM media_item_aliases mia WHERE mia.content_id = %[1]s.content_id))`, alias)
	}
	people := func(alias string) string {
		return `(SELECT string_agg(p.name, ' ') FROM item_people ip JOIN people p ON p.id = ip.person_id WHERE ip.content_id = ` + alias + `.content_id)`
	}
	wanted, editions, partly := "seen.partly", b.editions, "FALSE"
	if every {
		wanted = "TRUE"
	}
	if editions == "" {
		editions = "TRUE" // The search returns no books.
	}
	const editionsOf = `FROM book_editions be JOIN media_items edition ON edition.content_id = be.edition_content_id
				WHERE be.work_content_id = hydrated_mi.content_id`
	if b.limited {
		partly = "hydrated_mi.type = '" + bookItemType + "' AND EXISTS (SELECT 1 " + editionsOf + " AND (" + editions + ") IS NOT TRUE)"
	}
	return `
		CROSS JOIN LATERAL (SELECT ` + partly + ` AS partly OFFSET 0) seen
		CROSS JOIN LATERAL (
			SELECT bool_or(said.of_source) AS source_shown, array_agg(said.text) AS shown
			FROM (
				SELECT FALSE AS of_source, concat_ws(' ', ` + text("edition") + `, ` + people("edition") + `) AS text
				` + editionsOf + ` AND ` + editions + `
				UNION ALL
				SELECT TRUE, ` + text("hydrated_mi") + ` WHERE NOT seen.partly OR ` + bookSearch{editions: editions}.showsSource("hydrated_mi.content_id") + `
				UNION ALL
				SELECT FALSE, concat_ws(' ', hydrated_mi.title, hydrated_mi.original_title) WHERE ` + fmt.Sprintf("%d = ANY(hydrated_mi.locked_fields)", fieldNameLocked) + `
				UNION ALL
				SELECT FALSE, ` + people("hydrated_mi") + ` WHERE NOT seen.partly OR ` + fmt.Sprintf("hydrated_mi.locked_fields && ARRAY[%d, %d]", fieldCastLocked, fieldCrewLocked) + `
			) said
			WHERE ` + wanted + ` AND said.text IS NOT NULL
		) book`
}

// findsByMeaning reports whether a search by meaning may find the hit. A book's
// embedding is made of the text on its row.
func (t hitText) findsByMeaning() bool {
	return !t.Partly || t.SourceShown != nil && *t.SourceShown
}

// finds reports whether a search for terms may find the hit. A book that is shown in part
// needs every term, save words like "the", in a text the viewer may read. A search engine
// can leave out words of a long search. Here it would then have to say which.
func (t hitText) finds(terms [][]rune) bool {
	if !t.Partly {
		return true
	}
	shown := textTokens(t.Shown)
	for i, required := range fuzzyRequiredWords(terms) {
		if required && !shown.have(terms[i]) {
			return false
		}
	}
	return len(terms) > 0
}

// says reports whether a text the viewer may read has one of phrases, word for word.
func (t hitText) says(phrases []string) bool {
	return slices.ContainsFunc(t.Shown, func(text string) bool {
		text = " " + normalizeTitleForComparison(text) + " "
		return slices.ContainsFunc(phrases, func(phrase string) bool { return strings.Contains(text, " "+phrase+" ") })
	})
}

// splitExclusions returns a search without its exclusions (-word, -"some words"), and the
// words that those leave out.
func splitExclusions(query string) (rest string, excluded []string) {
	for _, token := range splitCatalogSearchQuery(query) {
		if phrase := normalizeTitleForComparison(token.text); token.excluded && phrase != "" {
			excluded = append(excluded, phrase)
		}
	}
	return normalizeCatalogSearchQueryForVector(query), excluded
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
