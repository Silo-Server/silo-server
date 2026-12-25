package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// listedMatchesName is the CTE that holds the titles a definition can match.
const listedMatchesName = "listed_matches"

// maxListingRows bounds the rows listingMatches weighs. To read more, PostgreSQL
// can read each rule's files once instead of once per title, and listing a
// common language is slower than that.
const maxListingRows = 2000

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
	list, args, err := e.listMatchesSQL(def, access)
	if err != nil || list == "" {
		return e, err
	}
	matches, err := estimatedRows(ctx, e.Pool, list, args)
	if err != nil {
		return nil, fmt.Errorf("estimating rule matches: %w", err)
	}
	// Evenly spread, one file in files/matches matches, so a walk checks
	// rows*files/matches files to fill the page. Listing reads every match.
	rows = min(rows, maxListingRows)
	if matches > float64(rows) {
		files, err := estimatedRows(ctx, e.Pool, "SELECT 1 FROM media_files", nil)
		if err != nil {
			return nil, fmt.Errorf("estimating media files: %w", err)
		}
		if matches*matches > float64(rows)*files {
			return e, nil
		}
	}

	listed := *e
	listed.SourceCTE = fmt.Sprintf("%s AS MATERIALIZED (%s)", listedMatchesName, rebindSQLPlaceholders(list, len(e.SourceArgs)))
	// An array reaches the primary key inside the episode relation, where a
	// semi-join against the list would read every episode first.
	listed.SourceWhere = fmt.Sprintf("mi.content_id = ANY(ARRAY(SELECT content_id FROM %s))", listedMatchesName)
	if e.SourceWhere != "" {
		listed.SourceWhere = "(" + e.SourceWhere + ") AND " + listed.SourceWhere
	}
	listed.SourceArgs = slices.Concat(e.SourceArgs, args)
	return &listed, nil
}

// listMatchesSQL selects the content ID of every title def can match, and maybe
// others, with an index scan for each alternative that has a file rule. It
// returns "" where the OR should stay whole (alternativeDefinitions), where an
// alternative names no file that must exist, so no index lists its titles, and
// where one is about the viewer: PostgreSQL's estimate for that can be far below
// what a long watch history matches.
func (e *QueryExecutor) listMatchesSQL(def QueryDefinition, access AccessFilter) (string, []any, error) {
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
	arms := make([]string, len(alternatives))
	var args []any
	for i, alternative := range alternatives {
		var arm string
		var armArgs []any
		var err error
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

// matchingFilesSQL selects the content ID of each present file that passes the
// rules group needs one file to pass, or "" when no index holds those files.
func matchingFilesSQL(group QueryGroup, scope string) (string, []any, error) {
	builder := NewQueryBuilder("mi")
	sql := fmt.Sprintf("SELECT %s AS content_id FROM media_files mf WHERE mf.missing_since IS NULL", catalogMediaFileGroupExprForScope(scope, "mf"))
	indexed := false
	for _, rule := range group.Rules {
		if !isSameFileTechnicalRule(rule) {
			continue
		}
		predicate, err := builder.buildTechnicalMediaFilePredicate(rule, "mf")
		if err != nil {
			return "", nil, err
		}
		sql += " AND " + predicate
		indexed = indexed || rule.hasMediaFileIndex()
	}
	if !indexed {
		return "", nil, nil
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
