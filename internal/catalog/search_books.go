package catalog

import (
	"fmt"
	"slices"
	"strings"
	"unicode"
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
	return sourceShownSQL(bookID, b.editions)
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
			LEFT JOIN book_works book ON book.work_content_id = mia.content_id
			WHERE ` + match + ` AND CASE WHEN link.work_content_id IS NOT NULL THEN EXISTS (
				SELECT 1 FROM media_items edition
				JOIN book_editions be ON be.edition_content_id = edition.content_id
				WHERE edition.content_id = link.edition_content_id AND ` + b.editions + ` OFFSET 0)
			WHEN book.work_content_id IS NOT NULL THEN ` + b.showsSource("mia.content_id") + ` ELSE TRUE END`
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

// itemTexts are texts of an item, an SQL array. An admin who locks a book on one of locks
// writes them for everyone.
type itemTexts struct {
	texts string
	locks []int
	// ofEveryEdition is set when a book's row has more than the texts of its source edition.
	ofEveryEdition bool
}

func aliasesOf(alias string) itemTexts {
	return itemTexts{texts: "ARRAY(SELECT mia.title FROM media_item_aliases mia WHERE mia.content_id = " + alias + ".content_id)"}
}

func titlesOf(alias string) itemTexts {
	return itemTexts{texts: fmt.Sprintf("ARRAY[%[1]s.title, %[1]s.original_title, %[1]s.sort_title]", alias), locks: []int{fieldNameLocked}}
}

// databaseTexts are the texts that a search in PostgreSQL finds an item by.
func databaseTexts(alias string) []itemTexts {
	return []itemTexts{titlesOf(alias), aliasesOf(alias), {texts: "ARRAY[" + alias + ".overview]", locks: []int{fieldOverviewLocked}}}
}

// indexedTexts are the texts that the document of an item in a search engine has.
func indexedTexts(alias string) []itemTexts {
	return []itemTexts{
		titlesOf(alias), aliasesOf(alias),
		{texts: "ARRAY[" + alias + ".year::text]", locks: []int{fieldReleaseDatesLocked}},
		{texts: "COALESCE(" + alias + ".genres, '{}')", locks: []int{fieldGenresLocked}},
		{texts: fmt.Sprintf("COALESCE(%[1]s.studios, '{}') || COALESCE(%[1]s.networks, '{}') || COALESCE(%[1]s.keywords, '{}')", alias)},
		{texts: "ARRAY(SELECT p.name FROM item_people ip JOIN people p ON p.id = ip.person_id WHERE ip.content_id = " + alias + ".content_id)", locks: []int{fieldCastLocked, fieldCrewLocked}, ofEveryEdition: true},
	}
}

// readable selects as text each of the texts of the item alias that the viewer may read,
// on its own: a phrase, or the words of a name, must not come from two of them. Of a book
// those are the texts of the editions they may see, and what an admin wrote.
func (b bookSearch) readable(alias string, textsOf func(alias string) []itemTexts) string {
	var ofEdition, own []string
	for _, of := range textsOf("edition") {
		ofEdition = append(ofEdition, of.texts)
	}
	for _, of := range textsOf(alias) {
		written := "source.shown"
		if of.ofEveryEdition {
			written = alias + ".type <> '" + bookItemType + "'"
		}
		if len(of.locks) > 0 {
			written += " OR " + alias + ".locked_fields && ARRAY[" + sqlInts(of.locks) + "]"
		}
		own = append(own, "CASE WHEN "+written+" THEN "+of.texts+" ELSE '{}' END")
	}
	if b.editions == "" { // The search returns no books.
		return "SELECT unnest(" + strings.Join(own, " || ") + ") AS text FROM (SELECT TRUE AS shown) source"
	}
	return "SELECT unnest(" + strings.Join(ofEdition, " || ") + ") AS text " + editionsOf(alias) + " AND " + b.editions + `
				UNION ALL
				SELECT unnest(` + strings.Join(own, " || ") + ") FROM (SELECT " + alias + ".type <> '" + bookItemType + "' OR " + b.showsSource(alias+".content_id") + " AS shown) source"
}

func editionsOf(alias string) string {
	return "FROM book_editions be JOIN media_items edition ON edition.content_id = be.edition_content_id WHERE be.work_content_id = " + alias + ".content_id"
}

// operatorConditions keep to the items mi of types that have the quoted phrases of a
// search, and none of its exclusions, in what the viewer may read of them.
func operatorConditions(parsed parsedSearchQuery, types []string, filter AccessFilter, args *[]any, argIdx *int) []string {
	if len(parsed.Quoted) == 0 && len(parsed.Excluded) == 0 {
		return nil
	}
	return saysAsAsked(parsed, newBookSearch(types, filter, args, argIdx).readable("mi", databaseTexts), args, argIdx)
}

// saysAsAsked is operatorConditions for an item whose texts are given. The conditions are
// tested row by row, on what the words of the search found. Normalizing a text costs thirty
// times as much as looking for a word in it, so that comes first.
func saysAsAsked(parsed parsedSearchQuery, texts string, args *[]any, argIdx *int) []string {
	var conditions []string
	for _, asked := range []struct {
		phrases []string
		missing string
	}{{parsed.Quoted, "NOT "}, {parsed.Excluded, ""}} {
		if len(asked.phrases) == 0 {
			continue
		}
		words := make([]string, len(asked.phrases))
		for i, phrase := range asked.phrases {
			words[i] = longestPlainWord(phrase)
		}
		conditions = append(conditions, fmt.Sprintf(`NOT EXISTS (SELECT 1 FROM unnest($%d::text[], $%d::text[]) asked(phrase, word) WHERE %sEXISTS (
				SELECT 1 FROM (%s) said WHERE CASE WHEN strpos(lower(public.fold_search_diacritics(said.text)), asked.word) > 0
					THEN strpos(' ' || public.normalize_search_text(said.text) || ' ', ' ' || asked.phrase || ' ') > 0 END))`, *argIdx, *argIdx+1, asked.missing, texts))
		*args = append(*args, asked.phrases, words)
		*argIdx += 2
	}
	return fenced(conditions)
}

// longestPlainWord is the longest word of a normalized phrase that a text with the phrase
// has too, "" for none. A number can be a word there: "7" is also "seven".
func longestPlainWord(phrase string) string {
	longest := ""
	for word := range strings.FieldsSeq(phrase) {
		if len(word) > len(longest) && !strings.ContainsFunc(word, unicode.IsDigit) {
			longest = word
		}
	}
	return longest
}

// hitText is what the viewer may read of a hit of a search engine, which knows the text
// of every edition of a book. Whether the hit stays depends on this text alone. If a
// word in a hidden text made a difference, a viewer could try out words to learn it.
type hitText struct {
	// Partly is set for a book with an edition that the viewer may not see.
	Partly bool
	// SourceShown says that they may see the edition the text of such a book is from.
	SourceShown bool
	// Shown are the texts of such a book that they may read.
	Shown []string
}

// joinHitTexts joins seen and book, which have the hitText of the item hydrated_mi.
func (b bookSearch) joinHitTexts() string {
	partly, sourceShown := "FALSE", "FALSE"
	if b.limited && b.editions != "" {
		partly = "hydrated_mi.type = '" + bookItemType + "' AND EXISTS (SELECT 1 " + editionsOf("hydrated_mi") + " AND (" + b.editions + ") IS NOT TRUE)"
		sourceShown = "seen.partly AND " + b.showsSource("hydrated_mi.content_id")
	}
	return `
		CROSS JOIN LATERAL (SELECT ` + partly + ` AS partly OFFSET 0) seen
		CROSS JOIN LATERAL (
			SELECT ` + sourceShown + ` AS source_shown, CASE WHEN seen.partly THEN ARRAY(
				SELECT said.text FROM (` + b.readable("hydrated_mi", indexedTexts) + `) said WHERE said.text <> ''
			) END AS shown
		) book`
}

// findsByMeaning reports whether a search by meaning may find the hit. A book's
// embedding is made of the text on its row.
func (t hitText) findsByMeaning() bool {
	return !t.Partly || t.SourceShown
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
