package catalog

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

// listedMatchesName is the CTE that holds the titles a definition can match.
const listedMatchesName = "listed_matches"

// maxListingRows bounds the rows listingMatches weighs. To read more, PostgreSQL
// can read each rule's files once instead of once per title, and listing a
// common language is slower than that.
const maxListingRows = 2000

// analyzedFilesSQL selects the number of media files, or no row while a column
// that listingReadsLess has PostgreSQL estimate from is without statistics.
const analyzedFilesSQL = `SELECT reltuples::float8 FROM pg_class WHERE oid = 'media_files'::regclass AND 3 = (
	SELECT COUNT(*) FROM pg_stats
	WHERE schemaname = ANY(current_schemas(false)) AND (tablename, attname) IN (
		('media_files', 'audio_language_codes'), ('media_files', 'subtitle_language_codes'), ('media_items', 'original_language')
	)
)`

// listingMatches returns the executor to read rows titles of def with: a copy
// of e that first lists the titles def can match from the media file indexes
// and pages only those, or e itself when that would not read less.
//
// PostgreSQL cannot estimate an OR of file rules (countAlternatives). It
// expects most titles to match, so it walks the catalog in the page's order and
// checks each title's files until the page fills. For a language few files have,
// that checks every title.
//
// The list may hold titles def does not match. The page keeps every rule and
// access condition, so the list decides only what it reads.
func (e *QueryExecutor) listingMatches(ctx context.Context, def QueryDefinition, access AccessFilter, rows int) (*QueryExecutor, error) {
	list, args, err := e.listMatchesSQL(def, access, false)
	if err != nil || list == "" {
		return e, err
	}
	readsLess, err := e.listingReadsLess(ctx, def, access, rows)
	if err != nil {
		return nil, fmt.Errorf("estimating rule matches: %w", err)
	}
	if !readsLess {
		return e, nil
	}
	return e.withListedMatches(list, args), nil
}

// listingReadsLess reports whether listing the titles def can match should read
// less than checking titles in the page's order until rows of them match.
// Without statistics PostgreSQL expects every language to be rare, so then it
// reports false.
func (e *QueryExecutor) listingReadsLess(ctx context.Context, def QueryDefinition, access AccessFilter, rows int) (bool, error) {
	var files float64
	if err := e.Pool.QueryRow(ctx, analyzedFilesSQL).Scan(&files); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	loose, args, err := e.listMatchesSQL(def, access, true)
	if err != nil {
		return false, err
	}
	matches, err := estimatedRows(ctx, e.Pool, loose, args)
	if err != nil {
		return false, err
	}
	// Evenly spread, one file in files/matches matches, so the page checks
	// rows*files/matches files. Listing reads every match.
	if matches*matches > float64(min(rows, maxListingRows))*files {
		return false, nil
	}
	// The page never checks more titles than the viewer's libraries hold.
	libraryIDs, _ := access.LibraryScope(def.LibraryIDs)
	if len(libraryIDs) == 0 {
		return true, nil
	}
	members := "media_item_libraries"
	if isEpisodeCatalogScope(e.Scope) || isEpisodeCatalogScope(def.MediaScope) {
		members = "episode_libraries"
	}
	titles, err := estimatedRows(ctx, e.Pool, "SELECT 1 FROM "+members+" WHERE media_folder_id = ANY($1)", []any{libraryIDs})
	return matches <= titles, err
}

// withListedMatches returns a copy of e that reads only the titles list selects.
func (e *QueryExecutor) withListedMatches(list string, args []any) *QueryExecutor {
	listed := *e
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
			arm, armArgs, err = matchingFilesSQL(group, scope)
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
// rules group needs one file to pass, or "" when no index holds those files.
func matchingFilesSQL(group QueryGroup, scope string) (string, []any, error) {
	if !slices.ContainsFunc(group.Rules, QueryRule.listsFiles) {
		return "", nil, nil
	}
	builder := NewQueryBuilder("mi")
	sql := fmt.Sprintf("SELECT %s AS content_id FROM media_files mf WHERE mf.missing_since IS NULL", catalogMediaFileGroupExprForScope(scope, "mf"))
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
