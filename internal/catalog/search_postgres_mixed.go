package catalog

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/models"
)

// Search selectivity varies by term and library. Cache the description while
// using an unnamed statement, so PostgreSQL plans each execution for its bound
// values instead of eventually choosing one generic plan for rare and broad
// terms alike.
func searchPlanArgs(args []any) []any {
	return append([]any{pgx.QueryExecModeCacheDescribe}, args...)
}

func buildSearchItemsByIDsWithAccessSQL(
	contentIDs []string,
	filter AccessFilter,
	mediaSelect string,
	episodeSelect string,
) (string, []any) {
	args := []any{contentIDs}
	argIdx := 2
	mediaConditions := []string{"hydrated_mi.content_id = ANY($1)"}
	ApplyListedLibraryAccessFilter("hydrated_mi.content_id", filter, &mediaConditions, &args, &argIdx)
	applyAccessFilter("hydrated_mi", AccessFilter{
		MaturityLimits:     filter.MaturityLimits,
		ExcludedMediaTypes: filter.ExcludedMediaTypes,
	}, &mediaConditions, &args, &argIdx)

	episodeConditions := []string{"mi.content_id = ANY($1)"}
	ApplyEpisodeLibraryAccessFilter("mi.content_id", filter, &episodeConditions, &args, &argIdx)
	appendEpisodeParentLibraryAccessByEpisodeID("mi.content_id", filter, &episodeConditions, &args, &argIdx)
	applyEpisodeRelationAccessFilter("mi", AccessFilter{
		MaturityLimits:     filter.MaturityLimits,
		ExcludedMediaTypes: filter.ExcludedMediaTypes,
	}, &episodeConditions, &args, &argIdx)

	query := fmt.Sprintf(`
		SELECT %s
		FROM media_items hydrated_mi
		WHERE %s
		UNION ALL
		SELECT %s
		FROM %s
		WHERE %s`,
		mediaSelect, strings.Join(mediaConditions, " AND "),
		episodeSelect, episodeCatalogBaseRelation, strings.Join(episodeConditions, " AND "))
	return query, args
}

// GetSearchItemsByIDsWithAccess hydrates mixed search hits in one round trip.
// Meilisearch IDs are only candidates: both branches reapply the effective
// access filter, and callers restore provider order after this method returns.
func (r *ItemRepository) GetSearchItemsByIDsWithAccess(
	ctx context.Context,
	contentIDs []string,
	filter AccessFilter,
) ([]*models.MediaItem, error) {
	if len(contentIDs) == 0 || (filter.AllowedLibraryIDs != nil && len(filter.AllowedLibraryIDs) == 0) {
		return []*models.MediaItem{}, nil
	}

	query, args := buildSearchItemsByIDsWithAccessSQL(
		contentIDs,
		filter,
		qualifiedItemColumns("hydrated_mi"),
		qualifiedItemColumns("mi"),
	)
	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("hydrating mixed search items: %w", err)
	}
	defer rows.Close()
	return scanItems(rows)
}

// FilterAccessibleSearchIDs returns the subset of mixed media-item and episode
// content IDs that pass filter, projecting only content_id.
func (r *ItemRepository) FilterAccessibleSearchIDs(
	ctx context.Context,
	contentIDs []string,
	filter AccessFilter,
) (map[string]bool, error) {
	if len(contentIDs) == 0 || (filter.AllowedLibraryIDs != nil && len(filter.AllowedLibraryIDs) == 0) {
		return map[string]bool{}, nil
	}

	query, args := buildSearchItemsByIDsWithAccessSQL(
		contentIDs,
		filter,
		"hydrated_mi.content_id",
		"mi.content_id",
	)
	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("filtering accessible search ids: %w", err)
	}
	defer rows.Close()

	available := make(map[string]bool, len(contentIDs))
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scanning accessible search id: %w", err)
		}
		available[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating accessible search ids: %w", err)
	}
	return available, nil
}

const episodeSearchTitleExpr = `ece.title`

const episodeSearchTitleVector = `ece.search_title_vector`

const episodeSearchOverviewVector = `ece.search_overview_vector`

// episodeSearchParentIsSeries checks the parent row joined as si.
const episodeSearchParentIsSeries = `si.type = 'series'`

const mediaSearchTitleVector = `mi.search_title_vector`

const mediaSearchOverviewVector = `mi.search_overview_vector`

// mixedSearchOrder leads with media_rank, so every series, movie, and other
// catalog item ranks above every episode. An episode often carries its show's
// name: Dexter's pilot is titled "Dexter", and its one-title document outranked
// the series on every key after exact title.
func mixedSearchOrder(prefix string) string {
	return fmt.Sprintf(`%[1]smedia_rank DESC, %[1]sexact_title_match DESC, %[1]scontiguous_title_match DESC, %[1]syear_match DESC,
	%[1]sphrase_rank DESC, %[1]stitle_prefix_rank DESC, %[1]soverview_rank DESC,
	%[1]stitle_word_match DESC, %[1]stitle_key ASC, %[1]scontent_id ASC`, prefix)
}

// titleRankNormalization divides ts_rank_cd by the document length (PostgreSQL
// normalization flag 2), so among titles holding the query's words apart, the
// shorter title ranks first. It also keeps a one-alias vector comparable with a
// media title vector, which concatenates title, original title, and sort title.
const titleRankNormalization = 2

// titlePrefixQuery is the title query bound to $2 (buildTitlePrefixTsQuery).
const titlePrefixQuery = `to_tsquery('simple', $2)`

// titleRankSQL ranks a simple title vector against a tsquery expression.
func titleRankSQL(vector, tsquery string) string {
	return fmt.Sprintf("ts_rank_cd(%s, %s, %d)", vector, tsquery, titleRankNormalization)
}

// yearSuffixedTitleSQL matches a title that is the query followed by the
// item's own year. Providers disambiguate remakes and reboots that way, so
// "Castle (2009)" is the exact title for a "Castle" search.
func yearSuffixedTitleSQL(normalizedTitle, year string, exactIdx int) string {
	return fmt.Sprintf("(%[2]s > 0 AND %[1]s = $%[3]d || ' ' || %[2]s::text)", normalizedTitle, year, exactIdx)
}

// buildMixedSearchSQLFromParsed builds one ranked candidate set from the two
// physical catalog sources. The scored CTE deliberately carries only ranking
// fields; the wide MediaItem projection is hydrated after LIMIT/OFFSET so a
// broad match never sorts posters, arrays, or metadata blobs for every hit.
func (r *ItemRepository) buildMixedSearchSQLFromParsed(
	parsed parsedSearchQuery,
	itemTypes []string,
	limit, offset int,
	filter AccessFilter,
	includeTotal bool,
) (dataSQL, countSQL string, args []any) {
	return r.buildMixedSearchCursorSQL(parsed, itemTypes, limit, offset, filter, includeTotal, nil)
}
func (r *ItemRepository) buildMixedSearchCursorSQL(parsed parsedSearchQuery, itemTypes []string, limit, offset int, filter AccessFilter, includeTotal bool, cursor *searchCursorSQL) (dataSQL, countSQL string, args []any) {
	searchText := searchTextFromParsed(parsed)
	if searchText == "" {
		return "", "", nil
	}

	mediaTypes, includeEpisodes := splitSearchItemTypes(itemTypes)
	includeMediaItems := len(itemTypes) == 0 || len(mediaTypes) > 0
	if !includeMediaItems && !includeEpisodes {
		return "", "", nil
	}

	args = []any{searchText, buildTitlePrefixTsQuery(searchText)}
	argIdx := 3
	var titleBranches []string
	var overviewBranches []string
	lookup := searchTitleLookup{
		exactShort:   useExactShortTitleSearch(parsed),
		leadingShort: useLeadingShortTitleSearch(parsed),
		wholeWord:    matchesShortWord(parsed.NormalizedText),
	}
	narrowTitleLookup := lookup.exactShort || lookup.leadingShort || lookup.wholeWord
	lookup.singleWordPrefix = !narrowTitleLookup && parsed.NormalizedText != "" && !strings.Contains(parsed.NormalizedText, " ")

	mediaConditions := []string{}
	if includeMediaItems {
		if len(itemTypes) > 0 {
			mediaConditions = append(mediaConditions, fmt.Sprintf("mi.type = ANY($%d)", argIdx))
			args = append(args, mediaTypes)
			argIdx++
		}
		var libraryConditions []string
		ApplyListedLibraryAccessFilter("mi.content_id", filter, &libraryConditions, &args, &argIdx)
		if len(libraryConditions) > 0 {
			// Keep membership checks on the indexed title/alias identities. A
			// hoisted semi-join can hash an entire allowed library for a rare hit.
			mediaConditions = append(mediaConditions, "COALESCE((SELECT "+strings.Join(libraryConditions, " AND ")+" OFFSET 0), FALSE)")
		}
		applyAccessFilter("mi", AccessFilter{
			MaturityLimits:     filter.MaturityLimits,
			ExcludedMediaTypes: filter.ExcludedMediaTypes,
		}, &mediaConditions, &args, &argIdx)
		mediaConditions = append(mediaConditions, MangaChapterExclusionWhere("mi"))
	}

	var episodeLibraries, episodePolicy []string
	if includeEpisodes {
		appendEpisodeCatalogSearchAccess("ece", filter, &episodeLibraries, &episodePolicy, &args, &argIdx)
		ApplyEpisodeMaturityLimits("ece", AccessFilter{
			MaturityLimits: filter.MaturityLimits,
		}, &episodePolicy, &args, &argIdx)
		if len(filter.ExcludedMediaTypes) > 0 {
			episodePolicy = append(episodePolicy, fmt.Sprintf("NOT ('episode' = ANY($%d))", argIdx))
			args = append(args, filter.ExcludedMediaTypes)
			argIdx++
		}
	}

	if includeMediaItems {
		r.appendSearchCursorDefinition(cursor, false, filter, &mediaConditions, &args, &argIdx)
	}
	if includeEpisodes {
		r.appendSearchCursorDefinition(cursor, true, filter, &episodePolicy, &args, &argIdx)
	}
	if cursor != nil && cursor.err != nil {
		return "", "", nil
	}
	exactIdx := argIdx
	args = append(args, parsed.ExactTitleHint)
	argIdx++
	lookup.exactIdx, lookup.titleLookupIdx = exactIdx, exactIdx
	if lookup.leadingShort {
		lookup.titleLookupIdx = argIdx
		args = append(args, parsed.NormalizedText)
		argIdx++
	}
	var yearArg any
	if parsed.Year != nil {
		yearArg = *parsed.Year
	}
	yearIdx := argIdx
	args = append(args, yearArg)
	argIdx++
	phraseIdx := argIdx
	args = append(args, parsed.Phrase)
	argIdx++

	var mediaTitleConditions, mediaOverviewConditions []string
	firstMixedPage := cursor != nil && cursor.firstMixedPage
	mediaTitleFrom := "media_items mi"
	if includeMediaItems {
		titleMatch := lookup.condition("title_mi.title_normalized", "title_mi.search_title_vector")
		if lookup.exactShort {
			// This lookup admits only whole titles, so also admit the title
			// followed by its year. A positive year's text starts with a digit,
			// so the arm reads only the byte range "<word> 0" to "<word> :" (':'
			// follows '9') of the text_pattern_ops title_normalized index. A
			// "<word> %" prefix rechecked every title that starts with the word,
			// tens of thousands for "the", to keep the few followed by a year.
			titleMatch = fmt.Sprintf("(%[1]s OR (title_mi.title_normalized ~>=~ ($%[2]d || ' 0') AND title_mi.title_normalized ~<~ ($%[2]d || ' :') AND %[3]s))",
				titleMatch, exactIdx, yearSuffixedTitleSQL("title_mi.title_normalized", "title_mi.year", exactIdx))
		}
		if firstMixedPage {
			// Score title hits directly. Only hits found by alias alone need a
			// lookup. alias_scores has one row per content ID, so the two
			// branches return each title once, even when both match.
			mediaTitleFrom = `(
				SELECT title_mi.* FROM media_items title_mi WHERE ` + titleMatch + `
				UNION ALL
				SELECT title_mi.* FROM alias_scores a JOIN media_items title_mi ON title_mi.content_id = a.content_id
				WHERE (` + titleMatch + `) IS NOT TRUE
			) mi`
			mediaTitleConditions = mediaConditions
		} else {
			// Index each source separately and deduplicate identity before policy
			// and ranking. A runtime alias array inside OR forces generic prepared
			// plans to recheck that array per row, making broad alias queries quadratic.
			mediaMatch := "mi.content_id IN (SELECT title_mi.content_id FROM media_items title_mi WHERE " +
				titleMatch + " UNION SELECT alias_scores.content_id FROM alias_scores)"
			mediaTitleConditions = append([]string{mediaMatch}, mediaConditions...)
		}
		if !narrowTitleLookup {
			mediaOverviewConditions = append([]string{searchOverviewMatchCondition(mediaSearchOverviewVector)}, mediaConditions...)
		}
	}
	var episodeTitle, episodeOverview *episodeSearchSource
	if includeEpisodes {
		fenced := filter.AllowedLibraryIDs != nil || len(filter.DisabledLibraryIDs) > 0 ||
			(cursor != nil && searchDefinitionNeedsPredicate(cursor.request.Definition))
		// The primary key is (media_folder_id, episode_id). A single allowed
		// library therefore yields each episode once without sorting its full
		// relevance tuple for DISTINCT; broader scopes still need deduplication.
		episodeTitle = &episodeSearchSource{
			match:     lookup.condition("ece.search_title_normalized", episodeSearchTitleVector),
			libraries: episodeLibraries, policy: episodePolicy, fenced: fenced,
			distinct: len(filter.AllowedLibraryIDs) != 1,
		}
		if !narrowTitleLookup {
			overview := *episodeTitle
			overview.match, overview.overview = searchOverviewMatchCondition(episodeSearchOverviewVector), true
			episodeOverview = &overview
		}
	}

	if includeMediaItems {
		mediaAliasArms := mixedSearchAliasArms{
			exactArm:        "COALESCE(search_alias.exact_title_match, 0) > 0",
			contiguousRank:  "COALESCE(search_alias.contiguous_title_match, 0)",
			prefixRank:      "COALESCE(search_alias.title_prefix_rank, 0)",
			contiguousWords: "search_alias.contiguous_title_words",
		}
		titleBranches = append(titleBranches, buildMixedSearchCandidateBranch(
			"mi.content_id", "mi.type", "mi.title", "mi.year",
			mediaSearchTitleVector, mediaSearchOverviewVector,
			[]string{`mi.title_normalized`, `mi.original_title_normalized`, `mi.sort_title_normalized`}, `mi.title_normalized`,
			mediaTitleFrom+" LEFT JOIN alias_scores search_alias ON search_alias.content_id = mi.content_id",
			mediaTitleConditions, lookup, yearIdx, phraseIdx,
			&mediaAliasArms, false, false,
		))
		if !narrowTitleLookup {
			overviewBranches = append(overviewBranches, buildMixedSearchCandidateBranch(
				"mi.content_id", "mi.type", "mi.title", "mi.year",
				mediaSearchTitleVector, mediaSearchOverviewVector,
				[]string{`mi.title_normalized`, `mi.original_title_normalized`, `mi.sort_title_normalized`}, `mi.title_normalized`,
				"media_items mi", mediaOverviewConditions, lookup, yearIdx, phraseIdx,
				nil, true, false,
			))
		}
	}
	if episodeTitle != nil {
		titleBranches = append(titleBranches, episodeTitle.branch(lookup, yearIdx, phraseIdx))
	}
	if episodeOverview != nil {
		overviewBranches = append(overviewBranches, episodeOverview.branch(lookup, yearIdx, phraseIdx))
	}

	innerCTEs := make([]string, 0, 2)
	if includeMediaItems {
		innerCTEs = append(innerCTEs, buildMixedSearchAliasScoresCTE(lookup))
	}
	var fullMediaPage string
	if firstMixedPage {
		// Media titles rank ahead of all episodes. If they fill the page
		// including its lookahead, no episode can change the order. Count
		// matching episodes by ID only when an exact total was requested.
		// Without a seek, prefix or grouping the next argument is LIMIT.
		innerCTEs = append(innerCTEs, "media_titles AS MATERIALIZED ("+titleBranches[0]+")")
		fullMediaPage = fmt.Sprintf("EXISTS (SELECT 1 FROM media_titles WHERE media_rank = 1 OFFSET $%d - 1)", argIdx)
		titleBranches[0] = "SELECT * FROM media_titles"
		titleBranches[1] = "SELECT * FROM (" + titleBranches[1] + ") episodes WHERE NOT " + fullMediaPage
	}
	titleScoredBody := strings.Join(titleBranches, "\nUNION ALL\n")
	var scoredBody string
	if len(overviewBranches) > 0 {
		// Overview is a true fallback: it is useful only when the complete
		// accessible catalog contains no title (or alias) hit. Keeping the two
		// candidate paths separate lets PostgreSQL gate the overview branch with
		// a one-time NOT EXISTS test. Broad overview terms can otherwise create
		// thousands of episode/library probes that are ranked and then discarded
		// whenever even one title match exists.
		innerCTEs = append(innerCTEs, "title_scored AS MATERIALIZED (\n"+titleScoredBody+"\n)")
		scoredBody = fmt.Sprintf(`SELECT * FROM title_scored
		UNION ALL
		SELECT *
		FROM (
			%s
		) overview_scored
		WHERE NOT EXISTS (SELECT 1 FROM title_scored)
		  AND overview_scored.overview_rank >= %g`, strings.Join(overviewBranches, "\nUNION ALL\n"), overviewMatchFloor)
	} else {
		scoredBody = titleScoredBody
	}
	if firstMixedPage && includeTotal {
		// A full media page needs only the other matches' episode IDs.
		// Otherwise the ranked rows include every hit once.
		innerCTEs = append(innerCTEs, "hits AS MATERIALIZED ("+scoredBody+")")
		scoredBody = `SELECT hits.*, CASE WHEN ` + fullMediaPage + `
			THEN (SELECT COUNT(*) FROM media_titles) +
			     (SELECT COUNT(*) FROM (` + episodeTitle.candidateIDs() + `) episodes)
			ELSE (SELECT COUNT(*) FROM hits)
		END AS total_count FROM hits`
	}
	if len(innerCTEs) > 0 {
		scoredBody = "WITH " + strings.Join(innerCTEs, ",\n") + "\n" + scoredBody
	}
	scoredCTE := "WITH scored AS (\n" + scoredBody + "\n)"
	// The alphabetical jump narrows the ranked rows only. Applying it while
	// matching would let a letter with no title hits fall back to overview
	// matches the unfiltered search never returns.
	grouped := cursor != nil && cursor.request.GroupByWork
	prefixCondition := ""
	if prefix := strings.TrimSpace(filter.NamePrefix); prefix != "" {
		relation := "scored"
		if grouped {
			relation = "source_scored"
		}
		var arg any
		prefixCondition, arg = searchNamePrefixCondition(relation, prefix, argIdx)
		args = append(args, arg)
		argIdx++
	}
	if grouped {
		if prefixCondition != "" || cursor.request.Definition.Limit != nil {
			// Like the combined path: prefix, then cap, then work representative.
			scoredBody = "SELECT * FROM (" + scoredBody + ") source_scored"
			if prefixCondition != "" {
				scoredBody += " WHERE " + prefixCondition
			}
		}
		if cap := cursor.request.Definition.Limit; cap != nil {
			scoredBody += fmt.Sprintf(" ORDER BY %s LIMIT $%d", mixedSearchOrder(""), argIdx)
			args = append(args, *cap)
			argIdx++
		}
		scoredCTE = "WITH raw_scored AS (" + scoredBody + "), work_scored AS (SELECT raw_scored.*, ROW_NUMBER() OVER (PARTITION BY CASE WHEN raw_scored.type IN ('ebook','audiobook') AND work_link.work_id IS NOT NULL THEN 'work:' || work_link.work_id ELSE 'item:' || raw_scored.content_id END ORDER BY " + mixedSearchOrder("raw_scored.") + ") AS work_rank FROM raw_scored LEFT JOIN literary_work_items work_link ON work_link.content_id=raw_scored.content_id), scored AS (SELECT * FROM work_scored WHERE work_rank=1)"
	}
	postFilter := `FROM scored`
	if narrowTitleLookup {
		// Narrow title searches intentionally skip the overview branch. That
		// branch is normally what gives $1 (searchText) its PostgreSQL type;
		// without it, queries such as "Breaking Bad" reference $2 and later
		// placeholders but fail at parse time with SQLSTATE 42P18 because $1 is
		// untyped. This parameter-only guard is always true for a built search
		// (empty input returned above), types $1 explicitly, and is planned as a
		// one-time filter without widening either indexed title lookup.
		postFilter += ` WHERE $1::text IS NOT NULL`
	}
	if prefixCondition != "" && !grouped {
		// Grouped rows already passed the prefix in source_scored.
		if narrowTitleLookup {
			postFilter += " AND " + prefixCondition
		} else {
			postFilter += " WHERE " + prefixCondition
		}
	}

	if cursor != nil && !firstMixedPage {
		cursor.relation = scoredCTE + " SELECT content_id " + postFilter
		cursor.relationArgs = append([]any(nil), args...)
	}
	countPostFilter := postFilter
	if cursor != nil && !firstMixedPage {
		cursor.countArgs = append([]any(nil), args...)
		if cursor.after != nil && len(cursor.after.Keys) > 0 {
			seek, seekArgs, err := cursorSeekSQL(searchFTSTerms(), &QueryCursor{Keys: cursor.after.Keys}, argIdx)
			if err != nil {
				cursor.err = err
				return "", "", nil
			}
			if strings.Contains(postFilter, " WHERE ") {
				postFilter += " AND " + seek
			} else {
				postFilter += " WHERE " + seek
			}
			args = append(args, seekArgs...)
			argIdx += len(seekArgs)
		}
	}
	pageTotalColumn := ""
	finalTotalColumn := ""
	if includeTotal {
		if !firstMixedPage {
			pageTotalColumn = ", COUNT(*) OVER () AS total_count"
		}
		finalTotalColumn = ", page.total_count"
	}
	limitIdx, offsetIdx := argIdx, argIdx+1
	args = append(args, limit)
	offsetClause := ""
	if cursor == nil || cursor.jump {
		args = append(args, offset)
		offsetClause = fmt.Sprintf(" OFFSET $%d", offsetIdx)
	}

	pageCTE := fmt.Sprintf(`, page AS (
		SELECT scored.*%s
		%s
		ORDER BY %s
		LIMIT $%d%s
	)`, pageTotalColumn, postFilter, mixedSearchOrder(""), limitIdx, offsetClause)

	hydratedRelation := fmt.Sprintf(`LATERAL (
		SELECT %s
		FROM media_items hydrated_mi
		WHERE page.type <> 'episode'
		  AND hydrated_mi.content_id = page.content_id
		UNION ALL
		SELECT %s
		FROM %s
		WHERE page.type = 'episode'
		  AND mi.content_id = page.content_id
	) hydrated`, qualifiedItemColumns("hydrated_mi"), qualifiedItemColumns("mi"), episodeCatalogBaseRelation)

	if cursor != nil {
		finalTotalColumn += searchCursorKeyColumns()
	}
	dataSQL = scoredCTE + pageCTE + fmt.Sprintf(`
		SELECT %s%s
		FROM page
		JOIN %s ON true
		ORDER BY %s`, qualifiedItemColumns("hydrated"), finalTotalColumn, hydratedRelation, mixedSearchOrder("page."))
	if firstMixedPage {
		return dataSQL, "", args
	}
	countSQL = scoredCTE + fmt.Sprintf("\nSELECT COUNT(*)\n%s", countPostFilter)
	if !grouped && prefixCondition == "" {
		countSQL = buildMixedSearchCountSQL(mediaTitleConditions, mediaOverviewConditions, includeMediaItems,
			episodeTitle, episodeOverview, lookup, yearIdx, phraseIdx)
	}
	if cursor != nil && episodeTitle != nil && !includeMediaItems && prefixCondition == "" {
		cursor.exactSQL, cursor.exactArgs = buildEpisodeExactTierSQL(parsed, filter, cursor, episodeTitle, lookup, yearIdx, phraseIdx, limit)
	}
	return dataSQL, countSQL, args
}

func splitSearchItemTypes(itemTypes []string) (mediaTypes []string, includeEpisodes bool) {
	if len(itemTypes) == 0 {
		return nil, true
	}
	seen := make(map[string]struct{}, len(itemTypes))
	for _, itemType := range itemTypes {
		itemType = strings.ToLower(strings.TrimSpace(itemType))
		if itemType == "" {
			continue
		}
		if itemType == "episode" {
			includeEpisodes = true
			continue
		}
		if _, ok := seen[itemType]; ok {
			continue
		}
		seen[itemType] = struct{}{}
		mediaTypes = append(mediaTypes, itemType)
	}
	return mediaTypes, includeEpisodes
}

func searchTitleMatchCondition(titleVector string, extraArms ...string) string {
	arms := []string{
		fmt.Sprintf(`($2 <> '' AND (%s) @@ %s)`, titleVector, titlePrefixQuery),
	}
	arms = append(arms, extraArms...)
	return "(" + strings.Join(arms, " OR ") + ")"
}

func searchOverviewMatchCondition(overviewVector string) string {
	return fmt.Sprintf(`(%s) @@ websearch_to_tsquery('english', $1)`, overviewVector)
}

// searchTitleLookup selects title admission for every search source: equality
// for one very short or common word, a leading-title lookup while the final word
// is short, and FTS on $2 otherwise. titleLookupIdx equals exactIdx unless leadingShort.
type searchTitleLookup struct {
	exactShort, leadingShort, wholeWord bool
	singleWordPrefix                    bool
	exactIdx, titleLookupIdx            int
}

func (l searchTitleLookup) condition(normalizedTitle, titleVector string) string {
	switch {
	case l.exactShort:
		return fmt.Sprintf("%s = $%d", normalizedTitle, l.exactIdx)
	case l.leadingShort:
		return fmt.Sprintf("%s LIKE $%d || '%%'", normalizedTitle, l.titleLookupIdx)
	}
	return searchTitleMatchCondition(titleVector)
}

// episodeSearchSource keeps one episode family's predicates by role. Fenced
// searches admit entries by match and library inside a planning boundary, then
// check the parent and policy; unrestricted searches flatten all of them.
type episodeSearchSource struct {
	match     string   // title or overview admission over ece
	overview  bool     // match reads ece.search_overview_vector
	libraries []string // allowed-library admission; empty when unrestricted
	policy    []string // membership, parent-library, maturity, type, and definition checks
	fenced    bool
	distinct  bool // entries can repeat an episode across allowed libraries
}

// Keep FTS admission ahead of parent policy joins. Otherwise PostgreSQL can
// start at the allowed series and read every episode in those series, applying
// a selective title match only as a filter. OFFSET 0 preserves this narrow
// streaming relation as a planning boundary without materializing its rows.
// Unrestricted queries keep a flattenable join so PostgreSQL can parallelize
// admission and DISTINCT sorting for broad matches.
func (s *episodeSearchSource) relation() string {
	if !s.fenced {
		return "episode_catalog_entries ece JOIN media_items si ON si.content_id = ece.series_id"
	}
	columns := `ece.episode_id, ece.series_id, ece.media_folder_id, ece.title, ece.year,
		       ece.search_title_normalized, ece.search_title_vector`
	if s.overview {
		columns += ", ece.search_overview_vector"
	}
	columns += ", ece.content_rating_age, ece.advisory_age"
	admission := append([]string{s.match}, s.libraries...)
	return `(
		SELECT ` + columns + `, si.content_id AS search_series_parent_id
		FROM (
		SELECT ` + columns + `
		FROM episode_catalog_entries ece WHERE ` + strings.Join(admission, " AND ") + ` OFFSET 0
		) ece LEFT JOIN media_items si ON si.content_id = ece.series_id AND si.type = 'series'
		OFFSET 0
	) ece`
}

// conditions returns the WHERE predicates that accompany relation.
func (s *episodeSearchSource) conditions() []string {
	if !s.fenced {
		conditions := append([]string{s.match, episodeSearchParentIsSeries}, s.libraries...)
		return append(conditions, s.policy...)
	}
	// Preserve the left join inside its planning boundary. Its output
	// cardinality lets rare FTS terms probe a few parents while broad
	// terms choose a spillable hash join before library semi-joins.
	return append([]string{"ece.search_series_parent_id IS NOT NULL"}, s.policy...)
}

func (s *episodeSearchSource) branch(lookup searchTitleLookup, yearIdx, phraseIdx int) string {
	return buildMixedSearchCandidateBranch(
		"ece.episode_id", "'episode'::text", episodeSearchTitleExpr, "ece.year",
		episodeSearchTitleVector, episodeSearchOverviewVector,
		[]string{"ece.search_title_normalized"}, "",
		s.relation(), s.conditions(), lookup, yearIdx, phraseIdx,
		nil, s.overview, s.distinct,
	)
}

func (s *episodeSearchSource) candidateIDs() string {
	projection := "SELECT ece.episode_id AS content_id"
	if s.distinct {
		projection = "SELECT DISTINCT ece.episode_id AS content_id"
	}
	return projection + " FROM " + s.relation() + " WHERE " + strings.Join(s.conditions(), " AND ")
}

// Counts need candidate identity, not relevance. Keep the same access and
// title-family gate, and rank only overview fallback rows to enforce its floor.
// Grouped work counts retain the scored path because a definition's cap applies
// before grouping and therefore depends on relevance order.
func buildMixedSearchCountSQL(
	mediaTitle, mediaOverview []string, includeMedia bool,
	episodeTitle, episodeOverview *episodeSearchSource,
	lookup searchTitleLookup, yearIdx, phraseIdx int,
) string {
	ctes := []string{fmt.Sprintf(`search_parameters AS (SELECT $1::text, $2::text, $%d::text, $%d::int, $%d::text)`, lookup.exactIdx, yearIdx, phraseIdx)}
	if includeMedia {
		ctes = append(ctes, `alias_scores AS MATERIALIZED (
			SELECT DISTINCT mia.content_id FROM media_item_aliases mia
			WHERE `+mixedSearchAliasMatchCondition(lookup)+`)`)
	}
	titles := []string{}
	overviews := []string{}
	if includeMedia {
		titles = append(titles, "SELECT mi.content_id FROM media_items mi WHERE "+strings.Join(mediaTitle, " AND "))
		if len(mediaOverview) > 0 {
			overviews = append(overviews, "SELECT mi.content_id FROM media_items mi WHERE "+strings.Join(mediaOverview, " AND ")+fmt.Sprintf(" AND ts_rank_cd(%s, websearch_to_tsquery('english', $1)) >= %g", mediaSearchOverviewVector, overviewMatchFloor))
		}
	}
	if episodeTitle != nil {
		titles = append(titles, episodeTitle.candidateIDs())
	}
	if episodeOverview != nil {
		overviews = append(overviews, episodeOverview.candidateIDs()+fmt.Sprintf(" AND ts_rank_cd(%s, websearch_to_tsquery('english', $1)) >= %g", episodeSearchOverviewVector, overviewMatchFloor))
	}
	ctes = append(ctes, "title_candidates AS MATERIALIZED ("+strings.Join(titles, " UNION ALL ")+")")
	if len(overviews) == 0 {
		return "WITH " + strings.Join(ctes, ",\n") + " SELECT COUNT(*) FROM title_candidates"
	}
	ctes = append(ctes, `candidates AS (
		SELECT content_id FROM title_candidates
		UNION ALL
		SELECT content_id FROM (`+strings.Join(overviews, " UNION ALL ")+`) overview_candidates
		WHERE NOT EXISTS (SELECT 1 FROM title_candidates)
	)`)
	return "WITH " + strings.Join(ctes, ",\n") + " SELECT COUNT(*) FROM candidates"
}

func mixedSearchAliasMatchCondition(lookup searchTitleLookup) string {
	return lookup.condition("mia.normalized_title", "to_tsvector('simple', mia.normalized_title)")
}

// buildMixedSearchAliasScoresCTE performs one index-backed pass over aliases
// matching the exact, leading-prefix, or FTS-prefix path, then reuses those
// scores for candidate admission and ranking. Keeping this work uncorrelated is
// critical: the former rank subqueries could scan the complete covering alias
// index once per media candidate when PostgreSQL failed to parameterize them.
// On large alias catalogs that turned a selective search into millions of
// index-entry visits and pushed the plan over the JIT threshold.
func buildMixedSearchAliasScoresCTE(lookup searchTitleLookup) string {
	weightedAliasVector := `setweight(to_tsvector('simple', mia.normalized_title), 'A')`
	matchCondition := mixedSearchAliasMatchCondition(lookup)
	position, words := lookup.titleScoresSQL([]string{"mia.normalized_title"})
	return fmt.Sprintf(`alias_scores AS MATERIALIZED (
		SELECT
			mia.content_id,
			MAX(CASE WHEN mia.normalized_title = $%[1]d THEN 1 ELSE 0 END) AS exact_title_match,
			MAX(%[2]s) AS contiguous_title_match,
			MAX(CASE WHEN $2 <> '' THEN %[3]s ELSE 0 END) AS title_prefix_rank,
			MIN(%[4]s) AS contiguous_title_words
		FROM media_item_aliases mia
		WHERE %[5]s
		GROUP BY mia.content_id
	)`,
		lookup.exactIdx,
		position,
		titleRankSQL(weightedAliasVector, titlePrefixQuery),
		words,
		matchCondition,
	)
}

// titleScoresSQL scores the best position (2 at the start, 1 elsewhere) and
// counts the words in the shortest matching title. A match in one variant
// must not give another a score for a partial word ("BTSX" for "BTS").
// Normalized titles contain only letters, digits and single spaces.
func (l searchTitleLookup) titleScoresSQL(titles []string) (position, words string) {
	leading := make([]string, len(titles))
	contiguous := make([]string, len(titles))
	counts := make([]string, len(titles))
	for i, title := range titles {
		if l.wholeWord {
			leading[i] = fmt.Sprintf("(%s || ' ') LIKE $%d || ' %%'", title, l.exactIdx)
			contiguous[i] = fmt.Sprintf("(' ' || %s || ' ') LIKE '%% ' || $%d || ' %%'", title, l.exactIdx)
		} else {
			leading[i] = fmt.Sprintf("%s LIKE $%d || '%%'", title, l.exactIdx)
			contiguous[i] = fmt.Sprintf("%s LIKE '%%' || $%d || '%%'", title, l.exactIdx)
		}
		counts[i] = fmt.Sprintf("CASE WHEN %s THEN array_length(string_to_array(%s, ' '), 1) END", contiguous[i], title)
	}
	position = fmt.Sprintf("CASE WHEN %s THEN 2 WHEN %s THEN 1 ELSE 0 END",
		strings.Join(leading, " OR "), strings.Join(contiguous, " OR "))
	words = fmt.Sprintf("CASE WHEN $%d <> '' THEN LEAST(%s) END", l.exactIdx, strings.Join(counts, ", "))
	return position, words
}

// titlePrefixRankSQL is title_prefix_rank: 0 without a title query ($2), so
// whole-title lookups rank by the other keys. Otherwise it orders titles
// containing the query by length alone: the shortest title containing it ranks
// first. Cover density adds a cover for each repeat of a query word, so even
// length-normalized it ranked the alias "The Godfather & the Lady" above "The
// Godfather 2". Titles that only contain the query's words apart keep the
// proximity rank.
func titlePrefixRankSQL(words, rank string) string {
	return fmt.Sprintf("(CASE WHEN $2 <> '' THEN COALESCE((1.0 / (1 + %s))::float8, %s) ELSE 0 END)::float8", words, rank)
}

// mixedSearchAliasArms carries the media branch's provider-alias extensions to
// the per-branch ranking SELECT. Episodes have no aliases and pass nil.
type mixedSearchAliasArms struct {
	exactArm        string // OR'd into exact_title_match
	contiguousRank  string // GREATEST'd with contiguous_title_match
	prefixRank      string // GREATEST'd with the proximity rank in title_prefix_rank
	contiguousWords string // LEAST'd with the shortest title containing the query
}

// buildMixedSearchCandidateBranch emits the ranks as float8: a cursor carries
// each key as text and seeks with it cast to numeric, which PostgreSQL compares
// with a real rank as float8, so a real key such as 1/3 never equals itself and
// its ties are skipped on the next page. float8 text round-trips exactly.
func buildMixedSearchCandidateBranch(
	contentIDExpr, typeExpr, titleExpr, yearExpr, titleVector, overviewVector string,
	exactTitleExprs []string,
	mediaTitle string, // normalized display title, empty for episodes
	fromClause string,
	conditions []string,
	lookup searchTitleLookup, yearIdx, phraseIdx int,
	aliasArms *mixedSearchAliasArms,
	rankOverview bool,
	distinctEpisodes bool,
) string {
	exactIdx := lookup.exactIdx
	exactArms := make([]string, 0, len(exactTitleExprs)+1)
	for _, expr := range exactTitleExprs {
		exactArms = append(exactArms, fmt.Sprintf("%s = $%d", expr, exactIdx))
	}
	if mediaTitle != "" {
		exactArms = append(exactArms, yearSuffixedTitleSQL(mediaTitle, yearExpr, exactIdx))
	}
	// A prefix in an alias can tie a complete word in the displayed title
	// on both position and length. Break that tie before alphabetical order.
	wordMatch := "0"
	if mediaTitle != "" && lookup.singleWordPrefix && !rankOverview {
		wordMatch = fmt.Sprintf("CASE WHEN strpos(' ' || %s || ' ', ' ' || $%d || ' ') > 0 THEN 1 ELSE 0 END", mediaTitle, exactIdx)
	}
	positionExpr, wordsExpr := lookup.titleScoresSQL(exactTitleExprs)
	rankExpr := titleRankSQL(titleVector, titlePrefixQuery)
	if aliasArms != nil {
		// The shared alias_scores join supplies exact/position scores, word
		// counts, and prefix rank for matched identities alongside the stored
		// title vector.
		exactArms = append(exactArms, aliasArms.exactArm)
		positionExpr = fmt.Sprintf("GREATEST(%s, %s)", positionExpr, aliasArms.contiguousRank)
		wordsExpr = fmt.Sprintf("LEAST(%s, %s)", wordsExpr, aliasArms.contiguousWords)
		rankExpr = fmt.Sprintf("GREATEST(%s, %s)", rankExpr, aliasArms.prefixRank)
	}
	prefixRankExpr := titlePrefixRankSQL(wordsExpr, rankExpr)
	overviewRankExpr := "0::real"
	if rankOverview {
		overviewRankExpr = fmt.Sprintf("ts_rank_cd(%s, websearch_to_tsquery('english', $1))", overviewVector)
	}
	scored := fmt.Sprintf(`
		SELECT
			%s AS content_id,
			%s AS type,
			LOWER(%s) AS title_key,
			CASE WHEN %s = 'episode' THEN 0 ELSE 1 END AS media_rank,
			CASE WHEN $%d <> '' AND (%s) THEN 1 ELSE 0 END AS exact_title_match,
			CASE WHEN $%d <> '' THEN %s ELSE 0 END AS contiguous_title_match,
			CASE WHEN $%d::int IS NOT NULL AND (%s) = $%d::int THEN 1 ELSE 0 END AS year_match,
			%s AS title_prefix_rank,
			(%s)::float8 AS overview_rank,
			%s AS title_word_match,
			(CASE WHEN $%d <> '' THEN %s ELSE 0 END)::float8 AS phrase_rank
		FROM %s
		WHERE %s`,
		contentIDExpr, typeExpr, titleExpr,
		typeExpr,
		exactIdx, strings.Join(exactArms, " OR "),
		exactIdx, positionExpr,
		yearIdx, yearExpr, yearIdx,
		prefixRankExpr,
		overviewRankExpr,
		wordMatch,
		phraseIdx, titleRankSQL(titleVector, fmt.Sprintf("phraseto_tsquery('simple', public.normalize_search_text($%d))", phraseIdx)),
		fromClause, strings.Join(conditions, " AND "))
	if !distinctEpisodes {
		return scored
	}
	// Copies of an episode in different libraries can have different
	// titles during a refresh. Keep the best eligible row for each ID
	// before the cursor can split the copies across pages. Both sorts
	// and the cursor use the same lowercase title key.
	floor := ""
	if rankOverview {
		floor = fmt.Sprintf(" WHERE overview_rank >= %g", overviewMatchFloor)
	}
	return "(SELECT DISTINCT ON (content_id) * FROM (" + scored + ") copies" + floor +
		" ORDER BY content_id, " + mixedSearchOrder("") + ")"
}

// searchNamePrefixCondition matches a scored search row against the key title
// sorting orders by: the sort title (or title) for media items, and
// episodeSortKeySQL for episodes. It returns the condition with its bind
// argument for $argIdx.
// Each key is read by a scalar subquery, which runs per matched row on the
// primary key. PostgreSQL may turn an EXISTS here into a hashed subplan, which
// reads all of episodes and media_items however few rows matched.
func searchNamePrefixCondition(alias, prefix string, argIdx int) (string, any) {
	episode, arg := namePrefixCondition(episodeSortKeySQL, prefix, argIdx)
	media, _ := sortTitlePrefixCondition(prefix, argIdx)
	return fmt.Sprintf(`COALESCE(CASE WHEN %[1]s.type = 'episode'
		THEN (SELECT %[2]s FROM episodes e WHERE e.content_id = %[1]s.content_id)
		ELSE (SELECT %[3]s FROM media_items mi WHERE mi.content_id = %[1]s.content_id) END, FALSE)`,
		alias, episode, media), arg
}

// appendEpisodeCatalogSearchAccess applies episode-library policy directly to
// the maintained episode_catalog_entries relation. Each row is already proof
// that an episode is available in one library, so the common unrestricted path
// needs no per-candidate lookup into episode_libraries. DISTINCT in the episode
// candidate branch collapses the uncommon episode linked to multiple folders.
// The allowed-library predicate goes to libraries, which can admit entries
// before the parent join; membership and parent checks go to policy.
func appendEpisodeCatalogSearchAccess(
	alias string,
	filter AccessFilter,
	libraries, policy *[]string,
	args *[]any,
	argIdx *int,
) {
	if filter.AllowedLibraryIDs != nil {
		*libraries = append(*libraries, fmt.Sprintf("%s.media_folder_id = ANY($%d)", alias, *argIdx))
		*args = append(*args, filter.AllowedLibraryIDs)
		*argIdx++
	}
	if len(filter.DisabledLibraryIDs) > 0 {
		*policy = append(*policy, fmt.Sprintf(
			"NOT EXISTS (SELECT 1 FROM episode_catalog_entries disabled_ece WHERE disabled_ece.episode_id = %s.episode_id AND disabled_ece.media_folder_id = ANY($%d))",
			alias, *argIdx))
		*args = append(*args, filter.DisabledLibraryIDs)
		*argIdx++
	}
	// The parent series can be library-restricted independently of its episode
	// files, so retain that policy check even though availability is denormalized.
	appendEpisodeParentLibraryAccess(alias+".series_id", filter, policy, args, argIdx)
}
