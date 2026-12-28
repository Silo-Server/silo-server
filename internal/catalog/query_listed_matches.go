package catalog

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// listedMatchesName is the CTE that holds the titles a definition can match.
const listedMatchesName = "listed_matches"

// maxListingRows bounds the rows listingMatches weighs. To read more, PostgreSQL
// can read each rule's files once instead of once per title, and listing a
// common language is slower than that.
const maxListingRows = 2000

// maxSkippedRows bounds the rows before a page that listingMatches weighs.
// Weighing all of them lists up to 22,000 titles for a jump deep into a list,
// which took up to five times as long as walking there.
const maxSkippedRows = 250

// maxListingFiles bounds the files listingReadsLess weighs, so a page of 60
// lists about 4,000 titles at most. A list costs up to 35 microseconds a title,
// so a needless one costs 0.1 s, where a needless walk takes seconds.
const maxListingFiles = 125_000

// analyzedFilesSQL selects the number of media files without an episode, and
// with one. It selects no row while a column or index that estimateListing has
// PostgreSQL estimate from is without statistics.
const analyzedFilesSQL = `SELECT files.reltuples * stats.no_episode, files.reltuples * (1 - stats.no_episode)
	FROM pg_class files, (
		SELECT COUNT(*) AS analyzed, MAX(null_frac) FILTER (WHERE attname = 'episode_id') AS no_episode FROM pg_stats
		WHERE schemaname = ANY(current_schemas(false)) AND (tablename, attname) IN (
			('media_files', 'episode_id'), ('media_files', 'audio_language_codes'), ('media_files', 'subtitle_language_codes'),
			('idx_media_files_subtitle_lang_all_gin', 'expr'), ('media_items', 'original_language')
		)
	) stats
	WHERE files.oid = 'media_files'::regclass AND stats.analyzed = 5`

// listingMatches returns the executor to read the rows titles of def that follow
// the first skipped ones with: a copy of e that first lists the titles def can
// match from the media file indexes and pages only those, or e itself when that
// would not read less.
//
// PostgreSQL cannot estimate an OR of file rules (countAlternatives). It
// expects most titles to match, so it walks the catalog in the page's order and
// checks each title's files until the page fills. For a language few files have,
// that checks every title.
//
// The list may hold titles def does not match. The page keeps every rule and
// access condition, so the list decides only what it reads.
func (e *QueryExecutor) listingMatches(ctx context.Context, def QueryDefinition, access AccessFilter, rows, skipped int) (*QueryExecutor, error) {
	list, args, err := e.listMatchesSQL(def, access, false)
	if err != nil || list == "" {
		return e, err
	}
	readsLess, err := e.listingReadsLess(ctx, def, access, rows+min(skipped, maxSkippedRows))
	if err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		slog.WarnContext(ctx, "catalog: estimating rule matches failed; reading the page without listing them", "component", "catalog", "error", err)
	}
	if !readsLess {
		return e, nil
	}
	return e.withListedMatches(list, args), nil
}

// listingReadsLess reports whether listing the titles def can match should read
// less than checking titles in the page's order until rows of them match.
func (e *QueryExecutor) listingReadsLess(ctx context.Context, def QueryDefinition, access AccessFilter, rows int) (bool, error) {
	loose, args, err := e.listMatchesSQL(def, access, true)
	if err != nil {
		return false, err
	}
	libraryIDs, _ := access.LibraryScope(def.LibraryIDs)
	load := func(ctx context.Context) (listingEstimate, error) {
		return e.estimateListing(ctx, loose, args, libraryIDs)
	}
	var estimate listingEstimate
	if key, ok := queryCacheKey(loose, append(slices.Clone(args), libraryIDs)); ok {
		estimate, err = e.ListingEstimates.get(ctx, key, load)
	} else {
		estimate, err = load(ctx)
	}
	if err != nil {
		return false, err
	}
	scope := e.Scope
	if scope == "" {
		scope = def.MediaScope
	}
	files := estimate.libraryFiles
	switch scope {
	case "", MediaScopeVideo:
	case "series", "episode":
		files = min(files, estimate.episodeFiles)
	default:
		files = min(files, estimate.otherFiles)
	}
	// Evenly spread, one file in files/matches matches, so the page checks
	// rows*files/matches files, and never more than there are. Listing reads
	// every match. The factor makes up for the estimate, which counts a subtitle
	// match once for each of the two subtitle indexes.
	checked := min(float64(min(rows, maxListingRows)), files) * min(files, maxListingFiles)
	return estimate.matches*estimate.matches <= 2*checked, nil
}

// listingEstimate holds how many files and titles PostgreSQL expects a
// definition's rules to match, and how many files it could check for them: those
// in the viewer's libraries, and all those with and without an episode. Without
// statistics PostgreSQL expects every language to be rare, so matches is then
// infinite.
type listingEstimate struct {
	matches, libraryFiles, episodeFiles, otherFiles float64
}

type listingEstimateCache = queryCache[listingEstimate]

// newListingEstimateCache keeps estimates for a minute, so the pages of a list
// and a jump into it share one.
func newListingEstimateCache() *listingEstimateCache {
	return newQueryCache(time.Minute, 4096, 8, 10*time.Second, func(listingEstimate) int { return 1 })
}

// estimateListing reads a listingEstimate in one round trip. A nil libraryIDs
// counts the files of every library.
func (e *QueryExecutor) estimateListing(ctx context.Context, matchesSQL string, args []any, libraryIDs []int) (listingEstimate, error) {
	batch := &pgx.Batch{}
	batch.Queue(analyzedFilesSQL)
	batch.Queue("EXPLAIN (FORMAT JSON) "+matchesSQL, args...)
	batch.Queue("EXPLAIN (FORMAT JSON) SELECT 1 FROM media_files WHERE $1::int[] IS NULL OR media_folder_id = ANY($1)", libraryIDs)
	results := e.Pool.SendBatch(ctx, batch)
	defer func() { _ = results.Close() }()
	var estimate listingEstimate
	if err := results.QueryRow().Scan(&estimate.otherFiles, &estimate.episodeFiles); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return listingEstimate{matches: math.Inf(1)}, nil
		}
		return listingEstimate{}, err
	}
	for _, rows := range []*float64{&estimate.matches, &estimate.libraryFiles} {
		var plan []byte
		err := results.QueryRow().Scan(&plan)
		if err == nil {
			*rows, err = plannedRows(plan)
		}
		if err != nil {
			return listingEstimate{}, err
		}
	}
	return estimate, nil
}

// withListedMatches returns a copy of e that reads only the titles list selects.
func (e *QueryExecutor) withListedMatches(list string, args []any) *QueryExecutor {
	listed := *e
	listed.listedTitles = true
	listed.SourceCTE = fmt.Sprintf("%s AS MATERIALIZED (%s)", listedMatchesName, rebindSQLPlaceholders(list, len(e.SourceArgs)))
	// An array reaches the primary key inside the episode relation, where a
	// semi-join against the list would read every episode first.
	listed.SourceWhere = fmt.Sprintf("mi.content_id = ANY(ARRAY(SELECT content_id FROM %s))", listedMatchesName)
	if e.SourceWhere != "" {
		listed.SourceWhere = "(" + e.SourceWhere + ") AND " + listed.SourceWhere
	}
	listed.SourceArgs = slices.Concat(e.SourceArgs, args)
	return &listed
}

// listMatchesSQL selects the content ID of every title def can match, and maybe
// others, with an index scan for each alternative that has a file rule. It
// returns "" where the OR should stay whole (alternativeDefinitions), where an
// alternative names no file that must exist, so no index lists its titles, and
// where one is about the viewer: PostgreSQL's estimate for that can be far below
// what a long watch history matches.
//
// With loose it selects more of them, for PostgreSQL to estimate (loosened).
func (e *QueryExecutor) listMatchesSQL(def QueryDefinition, access AccessFilter, loose bool) (string, []any, error) {
	alternatives := e.alternativeDefinitions(def, access)
	if len(alternatives) == 0 {
		return "", nil, nil
	}
	def = def.Normalize()
	personalized := strings.TrimSpace(access.ProfileID) != ""
	if err := def.ValidateWithOptions(personalized, personalized); err != nil {
		return "", nil, err
	}
	scope := e.Scope
	if scope == "" {
		scope = def.MediaScope
	}
	// PostgreSQL has no statistics on what an edition's ID is replaced with, so the
	// estimate does without the books.
	withBooks := !loose && e.mayReadBooks(scope, access)
	if loose {
		access = AccessFilter{}
	}
	arms := make([]string, len(alternatives))
	var args []any
	for i, alternative := range alternatives {
		var arm string
		var armArgs []any
		var err error
		if loose {
			alternative = alternative.loosened()
		}
		// An alternative with a file rule comes first in its definition,
		// before the rules every title needs (countAlternatives).
		if group := alternative.Groups[0]; group.readsMediaFiles() {
			arm, armArgs, err = matchingFilesSQL(group, scope, withBooks)
		} else {
			arm, armArgs, err = e.matchingTitlesSQL(alternative, access)
		}
		if err != nil || arm == "" {
			return "", nil, err
		}
		arms[i] = "(" + rebindSQLPlaceholders(arm, len(args)) + ")"
		if args = append(args, armArgs...); len(args) > maxCountAlternativeArgs {
			return "", nil, nil
		}
	}
	return strings.Join(arms, " UNION "), args, nil
}

// loosened returns a definition that matches all that q, one of the
// alternativeDefinitions, does, and that PostgreSQL can estimate. PostgreSQL
// takes conditions as unrelated and multiplies their shares, so it expects far
// too few titles where one implies another, like a language and a country, or
// shows and a library of shows. The result keeps one condition per alternative.
func (q QueryDefinition) loosened() QueryDefinition {
	q.MediaScope, q.LibraryIDs = "", nil
	q.Groups = slices.Clone(q.Groups)
	if q.Match == "all" {
		q.Groups = q.Groups[:1]
	}
	for i, group := range q.Groups {
		if group.Match == "all" && len(group.Rules) > 1 {
			keep := max(0, slices.IndexFunc(group.Rules, QueryRule.listsFiles))
			q.Groups[i].Rules = group.Rules[keep : keep+1]
		}
	}
	return q
}

// listsFiles reports whether an index holds the files that pass the rule.
func (r QueryRule) listsFiles() bool {
	return isSameFileTechnicalRule(r) && r.hasMediaFileIndex()
}

// matchingFilesSQL selects the content ID of each present file that passes the
// rules group needs one file to pass, or "" when no index holds those files. With
// withBooks a file of an edition gives the ID of its book.
func matchingFilesSQL(group QueryGroup, scope string, withBooks bool) (string, []any, error) {
	if !slices.ContainsFunc(group.Rules, QueryRule.listsFiles) {
		return "", nil, nil
	}
	builder := NewQueryBuilder("mi")
	title := catalogMediaFileGroupExprForScope(scope, "mf")
	if withBooks {
		title = fmt.Sprintf("COALESCE((SELECT be.work_content_id FROM book_editions be WHERE be.edition_content_id = %[1]s), %[1]s)", title)
	}
	sql := fmt.Sprintf("SELECT %s AS content_id FROM media_files mf WHERE mf.missing_since IS NULL", title)
	for _, rule := range group.Rules {
		if !isSameFileTechnicalRule(rule) {
			continue
		}
		predicate, err := builder.buildTechnicalMediaFilePredicate(rule, "mf")
		if err != nil {
			return "", nil, err
		}
		sql += " AND " + predicate
	}
	return sql, builder.args, nil
}

// matchingTitlesSQL selects the content ID of each title that matches the
// alternatives without a file rule, or "" when one is about the viewer.
func (e *QueryExecutor) matchingTitlesSQL(alternative QueryDefinition, access AccessFilter) (string, []any, error) {
	// The page keeps the rules every title needs, so the list can do without
	// the ones about the viewer.
	if alternative.Match == "all" {
		alternative.Groups = append(alternative.Groups[:1:1], slices.DeleteFunc(slices.Clone(alternative.Groups[1:]), QueryGroup.isPersonalized)...)
	}
	alternative.Sort = QuerySort{}
	if alternative.IsPersonalized() {
		return "", nil, nil
	}
	plan, err := e.buildPreviewPagePlan(alternative, access, 1, 0)
	if err != nil {
		return "", nil, err
	}
	sql, args := plan.matchedIDsSQL()
	return sql, args, nil
}
