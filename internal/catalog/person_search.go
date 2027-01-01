package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/database/readtx"
	"github.com/Silo-Server/silo-server/internal/models"
)

const (
	// maxPersonSearchWords caps the distinct query words people search matches
	// on, so a long query cannot add predicates without bound.
	maxPersonSearchWords = 8

	// maxRankedPersonMatches is the most name matches people search ranks by
	// credits. Ranking counts the visible credits of every match, where name
	// order stops at the limit, so its cost grows with the number of matches.
	maxRankedPersonMatches = 1000

	// maxPersonTypoWords is the longest query people search looks for typos
	// in. Clients send every title search here too, and few names are longer.
	maxPersonTypoWords = 5

	// maxPersonTypoCandidates bounds the names one query's typo pass scores.
	// Among 1.2 million people only contrived queries read more, such as one
	// that repeats a word starting with "mar" and ending with "son".
	maxPersonTypoCandidates = 50000
)

// normalizedPersonNameSQL is the expression idx_people_name_normalized_trgm
// indexes: accents folded, lowercase, one space for each run of other
// characters, and a space at both ends.
const normalizedPersonNameSQL = "public.normalize_person_name(name)"

const personSearchColumns = `id, name, sort_name, bio, birth_date, death_date, birthplace, homepage,
		photo_path, photo_source_path, photo_thumbhash, tmdb_id, imdb_id, tvdb_id, plex_guid, created_at, updated_at,
		metadata_refresh_attempted_at`

// personMatch is a person whose name matches a query, with the number of typos
// between the two.
type personMatch struct {
	id    int64
	typos int
}

// SearchScoped finds people by name, among those with a credit the viewer can
// see in the media scope. Exact names come first, then the people with the
// most such credits. A query that matches more than maxRankedPersonMatches
// names keeps name order after the exact names. Empty scope includes accessible
// credits across all media types. Every query word must start a word of the
// name, so "hacks" finds "Lark Hackshaw" but not "Chad Thackston", while a
// partial last word still serves typeahead. Accents, case and punctuation are
// ignored on both sides.
//
// When that finds nobody, the people whose names are a typo away are returned
// instead (see personTypoQuery). They never join people found as typed: a
// half-typed name would pick up strangers on the way to the right one.
func (r *PersonRepository) SearchScoped(ctx context.Context, query string, limit int, mediaScope string, filter AccessFilter) ([]models.Person, error) {
	if limit <= 0 {
		limit = 20
	}
	return r.searchByName(ctx, query, limit, personAudience{
		types: MediaScopeItemTypes(mediaScope), scope: personCreditScope{Listed: true}, filter: filter,
	})
}

// personAudience is whom a people search may return: the people with a credit
// the viewer can see, on an item of the given types and inside scope.
type personAudience struct {
	types  []string
	scope  personCreditScope
	filter AccessFilter
}

func (r *PersonRepository) searchByName(ctx context.Context, query string, limit int, audience personAudience) ([]models.Person, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return r.peopleInNameOrder(ctx, query, limit, audience)
	}
	people, err := r.peopleAsTyped(ctx, query, limit, audience)
	if err != nil || len(people) > 0 {
		return people, err
	}
	// Matches the viewer cannot see do not hold the typo pass back, or its
	// absence would reveal them.
	matches, err := r.matchPersonTypos(ctx, query)
	if err != nil {
		return nil, err
	}
	return r.rankPeople(ctx, query, matches, limit, audience)
}

// peopleAsTyped finds the people whose names hold query as spelled, apart from
// accents, case and punctuation. A query that matches too many names to rank
// lists them by name, but the people who have its accents and punctuation still
// come first, ranked: "léa" leads with Léa Seydoux, not Abby Leamon.
func (r *PersonRepository) peopleAsTyped(ctx context.Context, query string, limit int, audience personAudience) ([]models.Person, error) {
	matches, err := r.matchPersonNames(ctx, query, nil)
	if err != nil {
		return nil, err
	}
	if len(matches) <= maxRankedPersonMatches {
		return r.rankPeople(ctx, query, matches, limit, audience)
	}
	var people []models.Person
	if spellings := typedSpellings(query); len(spellings) > 0 {
		if matches, err = r.matchPersonNames(ctx, query, spellings); err != nil {
			return nil, err
		}
		if len(matches) <= maxRankedPersonMatches {
			people, err = r.rankPeople(ctx, query, matches, limit, audience)
			if err != nil || len(people) == limit {
				return people, err
			}
		}
	}
	rest, err := r.peopleInNameOrder(ctx, query, limit, audience)
	if err != nil {
		return nil, err
	}
	spelled := len(people)
	for _, person := range rest {
		if len(people) < limit && !slices.ContainsFunc(people[:spelled], func(p models.Person) bool { return p.ID == person.ID }) {
			people = append(people, person)
		}
	}
	return people, nil
}

// matchPersonNames returns the people whose name has, for every word of query,
// a word starting with it, and which matches every pattern in spellings. It
// stops one past maxRankedPersonMatches.
func (r *PersonRepository) matchPersonNames(ctx context.Context, query string, spellings []string) ([]personMatch, error) {
	var args []any
	argIdx := 1
	conditions := personNameConditions(query, &args, &argIdx)
	if len(spellings) > 0 {
		conditions = append(conditions, fmt.Sprintf("name ILIKE ALL($%d::text[])", argIdx))
		args = append(args, spellings)
	}
	sql := fmt.Sprintf("SELECT id FROM people WHERE %s LIMIT %d", strings.Join(conditions, " AND "), maxRankedPersonMatches+1)
	var matches []personMatch
	err := r.readPersonNames(ctx, sql, args, func(rows pgx.Rows) error {
		var match personMatch
		if err := rows.Scan(&match.id); err != nil {
			return err
		}
		matches = append(matches, match)
		return nil
	})
	return matches, err
}

// matchPersonTypos returns the people whose name is a typo away from query.
// PostgreSQL splits both into words, because which characters it counts as
// letters depends on the database's locale.
func (r *PersonRepository) matchPersonTypos(ctx context.Context, query string) ([]personMatch, error) {
	var normalized string
	if err := r.pool.QueryRow(ctx, `SELECT public.normalize_person_name($1)`, query).Scan(&normalized); err != nil {
		return nil, fmt.Errorf("normalize person name: %w", err)
	}
	typoQuery := newPersonTypoQuery(strings.Fields(normalized))
	if len(typoQuery) == 0 {
		return nil, nil
	}
	var args []any
	sql := fmt.Sprintf("SELECT id, %s FROM people WHERE %s LIMIT %d", normalizedPersonNameSQL, typoQuery.candidateSQL(&args), maxPersonTypoCandidates)
	var matches []personMatch
	err := r.readPersonNames(ctx, sql, args, func(rows pgx.Rows) error {
		var match personMatch
		var name string
		if err := rows.Scan(&match.id, &name); err != nil {
			return err
		}
		var ok bool
		if match.typos, ok = typoQuery.typosIn(strings.Fields(name)); ok {
			matches = append(matches, match)
		}
		return nil
	})
	return matches, err
}

// readPersonNames runs a name lookup served by idx_people_name_normalized_trgm.
// PostgreSQL overestimates how many names a rare short word matches, and then
// reads the whole table expecting to reach the LIMIT early, so sequential
// scans are off. Each lookup is planned for its own words.
func (r *PersonRepository) readPersonNames(ctx context.Context, sql string, args []any, scan func(pgx.Rows) error) error {
	err := readtx.Query(ctx, r.pool, sql, args, func(rows pgx.Rows) error {
		defer rows.Close()
		for rows.Next() {
			if err := scan(rows); err != nil {
				return err
			}
		}
		return rows.Err()
	}, readtx.NoJIT, "SET LOCAL plan_cache_mode = force_custom_plan", "SET LOCAL enable_seqscan = off")
	if err != nil {
		return fmt.Errorf("match person names: %w", err)
	}
	return nil
}

// personExactSQL renders the test for a name equal to the query apart from
// accents, and a tier that ranks one with the query's accents 0, any other equal
// name 1 and the rest 2. The arguments hold the query as typed and with its
// whitespace collapsed; a name spaced either way is equal.
func personExactSQL(typedArg, collapsedArg int) (exact, tier string) {
	exact = fmt.Sprintf(`LOWER(public.fold_search_diacritics(name)) IN (LOWER(public.fold_search_diacritics($%d)), LOWER(public.fold_search_diacritics($%d)))`, typedArg, collapsedArg)
	tier = fmt.Sprintf(`CASE WHEN LOWER(name) IN (LOWER($%d), LOWER($%d)) THEN 0 WHEN %s THEN 1 ELSE 2 END`, typedArg, collapsedArg, exact)
	return exact, tier
}

// rankPeople loads the matches the viewer can see: fewest typos first, then
// names equal to query, then, when nothing is misspelled, names with the
// accents and punctuation the query has, then the most credits. Only credits the viewer can see in the media
// scope count, so the order says nothing about titles hidden from them. More
// than maxRankedPersonMatches come by typos, then name.
func (r *PersonRepository) rankPeople(ctx context.Context, query string, matches []personMatch, limit int, audience personAudience) ([]models.Person, error) {
	if len(matches) == 0 {
		return nil, nil
	}
	ids := make([]int64, len(matches))
	typos := make([]int, len(matches))
	for i, match := range matches {
		ids[i], typos[i] = match.id, match.typos
	}
	if len(matches) > maxRankedPersonMatches {
		return r.firstVisiblePeople(ctx, `SELECT id, name, typos AS rank
			FROM unnest($2::bigint[], $3::bigint[]) AS match(id, typos) JOIN people USING (id)`, []any{limit, ids, typos}, audience)
	}
	args := []any{limit, ids, typos, query, collapseSearchWhitespace(query), typedSpellings(query)}
	_, tier := personExactSQL(4, 5)
	argIdx := len(args) + 1
	credits := personVisibleCreditsSQL("match.id", audience.types, audience.scope, audience.filter, &args, &argIdx)
	return r.queryPeople(ctx, `SELECT `+personSearchColumns+` FROM (
			SELECT match.id AS match_id, match.typos, (SELECT count(*) `+credits+`) AS credits
			FROM unnest($2::bigint[], $3::bigint[]) AS match(id, typos)
		) ranked JOIN people ON people.id = ranked.match_id
		WHERE ranked.credits > 0
		ORDER BY ranked.typos, `+tier+`,
			(ranked.typos > 0 OR name ILIKE ALL($6::text[])) DESC,
			ranked.credits DESC, name, id
		LIMIT $1`, args)
}

// firstVisiblePeople lists the people the viewer can see among matched, a query
// for id, name and rank whose arguments start with the limit. They come by rank,
// then name, so credits are looked up only until the page is full.
func (r *PersonRepository) firstVisiblePeople(ctx context.Context, matched string, args []any, audience personAudience) ([]models.Person, error) {
	argIdx := len(args) + 1
	credits := personVisibleCreditsSQL("match.id", audience.types, audience.scope, audience.filter, &args, &argIdx)
	return r.queryPeople(ctx, `WITH matched AS MATERIALIZED (`+matched+`)
		SELECT `+personSearchColumns+` FROM (
			SELECT match.id AS match_id, match.rank
			FROM (SELECT id, name, rank FROM matched ORDER BY rank, name, id OFFSET 0) match
			CROSS JOIN LATERAL (SELECT 1 `+credits+` LIMIT 1) visible_credit
			LIMIT $1
		) page JOIN people ON people.id = page.match_id
		ORDER BY page.rank, name, id`, args)
}

// peopleInNameOrder lists the people who match query and whom the viewer can
// see by name, exact names first. It serves queries that match many names.
func (r *PersonRepository) peopleInNameOrder(ctx context.Context, query string, limit int, audience personAudience) ([]models.Person, error) {
	args := []any{limit}
	argIdx := 2
	match := strings.Join(personNameConditions(query, &args, &argIdx), " AND ")
	exact, tier := personExactSQL(argIdx, argIdx+1)
	if matchesFewNames(query) {
		// Sort the matches. Walking the names in order can pass hundreds of
		// thousands before it finds the first few.
		return r.firstVisiblePeople(ctx, `SELECT id, name, `+tier+` AS rank FROM people WHERE `+match,
			append(args, query, collapseSearchWhitespace(query)), audience)
	}
	if query == "" {
		visible := personCreditVisibleSQL("people.id", audience.types, audience.scope, audience.filter, &args, &argIdx)
		return r.queryPeople(ctx, `SELECT `+personSearchColumns+` FROM people WHERE `+visible+` ORDER BY name, id LIMIT $1`, args)
	}
	args = append(args, query, collapseSearchWhitespace(query))
	named := fmt.Sprintf("%s LIKE public.normalize_person_name($%d)", normalizedPersonNameSQL, argIdx)
	argIdx += 2
	// One ORDER BY that ranks exact names first must sort every match, and a
	// one-letter query matches a tenth of all names. So one branch finds the
	// exact names through the trigram index, and the other reads
	// idx_people_name in order and stops at the limit. UNION drops the exact
	// names both return; excluding them in the second branch would test every
	// name it passes.
	where := match + " AND " + personCreditVisibleSQL("people.id", audience.types, audience.scope, audience.filter, &args, &argIdx)
	return r.queryPeople(ctx, `SELECT `+personSearchColumns+` FROM (
			(SELECT `+personSearchColumns+`, `+tier+` AS tier FROM people WHERE `+where+` AND `+named+` AND `+exact+` ORDER BY tier, name, id LIMIT $1)
			UNION
			(SELECT `+personSearchColumns+`, `+tier+` FROM people WHERE `+where+` ORDER BY name, id LIMIT $1)
		) ranked ORDER BY tier, name, id LIMIT $1`, args)
}

// matchesFewNames reports whether query matches at most a few names in a
// hundred: it has a word of four letters, or two words that each narrow it.
func matchesFewNames(query string) bool {
	words := strings.FieldsFunc(strings.ToLower(foldSearchDiacritics(query)), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	slices.Sort(words)
	narrowing := 0
	for i, word := range words {
		if utf8.RuneCountInString(word) >= 4 {
			return true
		}
		// "a al" matches every name "al" does. Sorting puts a word that starts
		// others right before one of them.
		if i+1 == len(words) || !strings.HasPrefix(words[i+1], word) {
			narrowing++
		}
	}
	return narrowing > 1
}

// personNameConditions matches people whose normalized name has, for every
// distinct whitespace-separated word of query, a word starting with it: "luc"
// finds "Jean-Luc", "o'brien" finds "O'Brien" and "penelope" finds "Penélope".
// PostgreSQL normalizes both sides, so they cannot drift apart. A query word
// with no letter or digit adds nothing, and a query of only such words matches
// nobody. An empty query adds no conditions.
func personNameConditions(query string, args *[]any, argIdx *int) []string {
	words := personQueryWords(query)
	if len(words) == 0 {
		return nil
	}
	conditions := []string{fmt.Sprintf("public.normalize_person_name($%d) <> '  '", *argIdx)}
	*args = append(*args, strings.Join(words, " "))
	*argIdx++
	for _, word := range words {
		conditions = append(conditions, fmt.Sprintf("%s LIKE '%%' || RTRIM(public.normalize_person_name($%d)) || '%%'", normalizedPersonNameSQL, *argIdx))
		*args = append(*args, word)
		*argIdx++
	}
	return conditions
}

// personQueryWords returns the distinct whitespace-separated words of query, at
// most maxPersonSearchWords.
func personQueryWords(query string) []string {
	var words []string
	for _, word := range strings.Fields(query) {
		if len(words) < maxPersonSearchWords && !slices.Contains(words, word) {
			words = append(words, word)
		}
	}
	return words
}

// typedSpellings returns an ILIKE pattern for each word of query that has an
// accent or punctuation. Matching ignores both, so the patterns tell the names
// spelled as typed from the rest.
func typedSpellings(query string) []string {
	patterns := []string{}
	for _, word := range personQueryWords(query) {
		if strings.ContainsFunc(word, func(r rune) bool { return r >= 0x80 || !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
			patterns = append(patterns, "%"+escapeLikeLiteral(word)+"%")
		}
	}
	return patterns
}

// personTypoQuery finds names a typo away from a query. A typo is one letter
// added, left out or replaced, two neighboring letters swapped, or a space
// missing or added. Each query word must match its own word of the name, in
// the same order; one spelled right may be partial, as in the exact search.
//
//   - A word of one or two letters, a stopword, or a word with a digit takes no
//     typo.
//   - A word of three or four letters takes one if the rest of the query is
//     whole words spelled right, one of them this long too: "eba" alone is close
//     to hundreds of names, "idris eba" to one.
//   - A word of five to seven letters takes one, a longer one two.
//   - A one-word query needs six letters for one typo, twelve for two, and the
//     right first letter, or a title search for "alien" would list every Allen.
//
// It holds the ways the typos can fall; a name matches when any of them does.
type personTypoQuery []personTypoWay

// personTypoWay is a reading of the query that says which words are
// misspelled.
type personTypoWay struct {
	words []personTypoWord
	// typos already counts the space this reading takes out of the query.
	typos int
}

type personTypoWord struct {
	runes []rune
	// typos is the most typos the word takes. A word that takes none matches
	// the start of a name's word, or all of it when whole is set.
	typos      int
	whole      bool
	firstRight bool
}

// newPersonTypoQuery takes a query's normalized words. It is empty when no
// reading of them takes a typo, or when there are more than maxPersonTypoWords.
func newPersonTypoQuery(texts []string) personTypoQuery {
	if len(texts) > maxPersonTypoWords {
		return nil
	}
	alone := len(texts) == 1
	words := make([]personTypoWord, len(texts))
	long := false
	for i, text := range texts {
		words[i] = personTypoWord{runes: []rune(text), whole: fuzzyStopwords[text], firstRight: alone}
		if !canMisspell(text) {
			continue
		}
		switch n := len(words[i].runes); {
		case n >= 12 || n >= 8 && !alone:
			words[i].typos = 2
		case n >= 6 || n == 5 && !alone:
			words[i].typos = 1
		}
		long = long || words[i].typos > 0
	}

	var ways personTypoQuery
	if long {
		ways = append(ways, personTypoWay{words: words})
	}
	for i, text := range texts {
		if n := len(words[i].runes); n < 3 || n > 4 || !canMisspell(text) {
			continue
		}
		// The rest must be spelled right, with a word that says something.
		way, anchored := make([]personTypoWord, len(words)), false
		for j, word := range words {
			anchored = anchored || j != i && len(word.runes) >= 3 && !fuzzyStopwords[texts[j]]
			way[j] = personTypoWord{runes: word.runes, whole: true}
		}
		if anchored {
			way[i] = personTypoWord{runes: words[i].runes, typos: 1}
			ways = append(ways, personTypoWay{words: way})
		}
	}
	// "di caprio" for "DiCaprio". Shorter pairs are mostly initials.
	for i := 0; i+1 < len(texts); i++ {
		if len(words[i].runes)+len(words[i+1].runes) < 5 {
			continue
		}
		joined := personTypoWord{runes: slices.Concat(words[i].runes, words[i+1].runes)}
		way := slices.Concat(words[:i], []personTypoWord{joined}, words[i+2:])
		for j := range way {
			way[j].typos = 0
		}
		ways = append(ways, personTypoWay{words: way, typos: 1})
	}
	return ways
}

// canMisspell reports whether a query word may hold a typo at all.
func canMisspell(word string) bool {
	return !fuzzyStopwords[word] && !strings.ContainsFunc(word, unicode.IsDigit) &&
		utf8.RuneCountInString(word) <= fuzzyRerankMaxTokenRunes
}

// candidateSQL renders a predicate that finds every name typosIn may accept.
// Each way ANDs one condition per word, so the index intersects them.
func (q personTypoQuery) candidateSQL(args *[]any) string {
	ways := make([]string, len(q))
	for i, way := range q {
		words := make([]string, len(way.words))
		for j, word := range way.words {
			var terms []string
			for _, pattern := range word.likePatterns() {
				*args = append(*args, pattern)
				terms = append(terms, fmt.Sprintf("%s LIKE $%d", normalizedPersonNameSQL, len(*args)))
			}
			words[j] = "(" + strings.Join(terms, " OR ") + ")"
		}
		ways[i] = "(" + strings.Join(words, " AND ") + ")"
	}
	return strings.Join(ways, " OR ")
}

// likePatterns returns LIKE patterns that together match every normalized name
// with a word that word accepts. For a misspelled word they hold the parts a
// typo leaves alone, because runs of letters are what the trigram index can
// look up.
func (w personTypoWord) likePatterns() []string {
	n := len(w.runes)
	part := func(from, to int) string { return string(w.runes[from:to]) }
	swapped := func(i int) string {
		return "% " + part(0, i) + part(i+1, i+2) + part(i, i+1) + part(i+2, n) + " %"
	}
	switch {
	case w.typos == 0 && w.whole:
		return []string{"% " + part(0, n) + " %"}
	case w.typos == 0:
		return []string{"% " + part(0, n) + "%"}
	case w.typos == 2:
		// Two typos may hit both ends of the word; those names are missed.
		third := max(3, n/3)
		return []string{"% " + part(0, third) + "%", "%" + part(n-third, n) + " %"}
	case n < 5:
		// Either the first letter is right or the rest is.
		return []string{"% " + part(0, 1) + "%", "%" + part(1, n) + " %", swapped(0)}
	default:
		// One typo leaves two of three parts alone, unless it swaps the
		// letters where two parts meet.
		end := (n - 1) / 2
		return []string{
			"% " + part(0, n-end) + "%",
			"%" + part(end, n) + " %",
			"% " + part(0, end) + "%" + part(n-end, n) + " %",
			swapped(end - 1),
			swapped(n - end - 1),
		}
	}
}

// typosIn returns the fewest typos between the query and a name's normalized
// words, and false when they are too many.
func (q personTypoQuery) typosIn(name []string) (int, bool) {
	nameWords := make([][]rune, len(name))
	for i, word := range name {
		nameWords[i] = []rune(word)
	}
	fewest, found := 0, false
	for _, way := range q {
		if typos, ok := way.typosIn(nameWords); ok && (!found || typos < fewest) {
			fewest, found = typos, true
		}
	}
	return fewest, found
}

func (w personTypoWay) typosIn(name [][]rune) (int, bool) {
	const none = 1 << 16
	// rest[j] is the fewest typos that match the words after this one to the
	// name from its word j on.
	rest := make([]int, len(name)+1)
	for i := len(w.words) - 1; i >= 0; i-- {
		word, best := w.words[i], make([]int, len(name)+1)
		best[len(name)] = none
		for j := len(name) - 1; j >= 0; j-- {
			best[j] = best[j+1]
			if typos := word.typosFor(name[j]); typos <= word.typos {
				best[j] = min(best[j], typos+rest[j+1])
			}
			// "deniro" for "De Niro".
			if word.typos > 0 && j+1 < len(name) && len(name[j])+len(name[j+1]) == len(word.runes) &&
				slices.Equal(word.runes, slices.Concat(name[j], name[j+1])) {
				best[j] = min(best[j], 1+rest[j+2])
			}
		}
		rest = best
	}
	return w.typos + rest[0], rest[0] < none
}

// typosFor returns how many typos turn w into a name's word, or more than
// w.typos when that takes too many.
func (w personTypoWord) typosFor(nameWord []rune) int {
	n := len(w.runes)
	if len(nameWord) >= n && slices.Equal(w.runes, nameWord[:n]) && (!w.whole || len(nameWord) == n) {
		return 0
	}
	if w.typos == 0 || w.firstRight && nameWord[0] != w.runes[0] {
		return w.typos + 1
	}
	return personWordTypos(w.runes, nameWord, w.typos)
}

// personWordTypos is the number of letters to add, leave out, replace or swap
// with a neighbor to turn a into b, changing none of them twice, or limit+1 when
// it is higher. The title search's boundedLevenshteinRunes counts a swap as two.
func personWordTypos(a, b []rune, limit int) int {
	if absInt(len(a)-len(b)) > limit {
		return limit + 1
	}
	// Row i holds the distances between a[:i] and each b[:j]. Only the last
	// three are kept, in an array because this runs for every word of every
	// candidate name: canMisspell caps a, and b is at most two letters longer.
	var rows [3][fuzzyRerankMaxTokenRunes + 3]int
	beforeLast, last, row := &rows[0], &rows[1], &rows[2]
	for j := range len(b) + 1 {
		last[j] = j
	}
	for i := 1; i <= len(a); i++ {
		row[0] = i
		for j := 1; j <= len(b); j++ {
			replace := last[j-1]
			if a[i-1] != b[j-1] {
				replace++
			}
			row[j] = min(replace, last[j]+1, row[j-1]+1)
			if i > 1 && j > 1 && a[i-1] == b[j-2] && a[i-2] == b[j-1] {
				row[j] = min(row[j], beforeLast[j-2]+1)
			}
		}
		beforeLast, last, row = last, row, beforeLast
	}
	return min(last[len(b)], limit+1)
}
