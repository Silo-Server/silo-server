package catalog

import (
	"fmt"
	"slices"
	"strings"
)

// countAlternativesAlias names the union alternativesCountSQL counts.
// ruleQueryArgs looks for it to select per-run planning.
const countAlternativesAlias = "count_alternatives"

// A split repeats the definition's other rules and libraries for each
// alternative, so a definition too large to repeat keeps its OR whole. The
// limits bound planning time and stay far below maxStatementArgs.
const (
	maxCountFileAlternatives = 16
	maxCountAlternativeArgs  = 2000
)

// readsMediaFiles reports whether buildRule answers the rule with an EXISTS
// over media_files.
func (r QueryRule) readsMediaFiles() bool {
	switch r.Field {
	case "resolution", "hdr", "bitrate", "dolby_vision", "audio_language", "subtitle_language":
		return true
	default:
		return false
	}
}

// hasMediaFileIndex reports whether an index on media_files lists the files
// that decide the rule.
func (r QueryRule) hasMediaFileIndex() bool {
	switch r.Field {
	case "audio_language":
		return true
	case "subtitle_language":
		language, ok := r.Value.(string)
		return ok && len(strings.ToLower(language)) <= maxIndexedLanguageBytes
	case "dolby_vision":
		return r.Value == true
	default:
		return false
	}
}

// readsMediaFiles reports whether any of the group's rules does.
func (g QueryGroup) readsMediaFiles() bool {
	return slices.ContainsFunc(g.Rules, QueryRule.readsMediaFiles)
}

// isSplit reports whether countAlternatives may split the group: it is an OR
// with a file rule.
func (g QueryGroup) isSplit() bool {
	return g.Match == "any" && len(g.Rules) > 1 && g.readsMediaFiles()
}

// startsFromIndex reports whether PostgreSQL can find the files that decide a
// match-all group by index: one rule names files that must exist, which its
// other rules only narrow, or every file rule has an index.
func (g QueryGroup) startsFromIndex() bool {
	allIndexed := true
	for _, rule := range g.Rules {
		switch {
		case !rule.readsMediaFiles():
		case !rule.hasMediaFileIndex():
			allIndexed = false
		case rule.Op != "is_not":
			return true
		}
	}
	return allIndexed
}

// alternatives lists groups that match, between them, what g matches: one per
// rule of a match-any group, or g itself.
func (g QueryGroup) alternatives() []QueryGroup {
	if g.Match != "any" || len(g.Rules) < 2 {
		return []QueryGroup{g}
	}
	groups := make([]QueryGroup, len(g.Rules))
	for i, rule := range g.Rules {
		groups[i] = QueryGroup{Match: "all", Rules: []QueryRule{rule}}
	}
	return groups
}

// countAlternatives returns definitions that match, between them, exactly what
// def, normalized, matches in scope, or nil when its OR should stay whole.
// PostgreSQL can plan a file rule's EXISTS as a join only where every row must
// satisfy it. Inside an OR it can run once per title instead, even for a
// language few files have. Each alternative with a file rule therefore gets a
// definition of its own, and the alternatives without one share a definition.
//
// An alternative that no index can start (startsFromIndex) would read every
// file, where the whole OR stops at the first alternative a title meets, so
// one of those keeps the OR whole.
//
// A match-all definition has only its first such OR split. Splitting several
// would multiply the definitions, and one split already gives every definition
// a condition PostgreSQL can start from.
//
// Episodes split only when every alternative has a file rule. Most other rules
// read the show, so the OR spans show and episode, and PostgreSQL then reads
// each file rule once by itself. Splitting would only repeat that join.
func countAlternatives(def QueryDefinition, scope string) []QueryDefinition {
	// A group without rules filters nothing (QueryBuilder.Build).
	groups := slices.DeleteFunc(slices.Clone(def.Groups), func(group QueryGroup) bool { return len(group.Rules) == 0 })

	matchAny := def.Match == "any"
	var alternatives, rest []QueryGroup
	if matchAny {
		for _, group := range groups {
			alternatives = append(alternatives, group.alternatives()...)
		}
	} else {
		split := slices.IndexFunc(groups, QueryGroup.isSplit)
		if split < 0 {
			return nil
		}
		alternatives = groups[split].alternatives()
		rest = slices.Delete(groups, split, split+1)
	}

	var files, others []QueryGroup
	for _, alternative := range alternatives {
		switch {
		case !alternative.readsMediaFiles():
			others = append(others, alternative)
		case alternative.startsFromIndex():
			files = append(files, alternative)
		default:
			return nil
		}
	}
	if len(alternatives) < 2 || len(files) == 0 || len(files) > maxCountFileAlternatives ||
		(len(others) > 0 && isEpisodeCatalogScope(scope)) {
		return nil
	}

	definition := func(match string, groups ...QueryGroup) QueryDefinition {
		part := def
		part.Match, part.Groups = match, slices.Concat(groups, rest)
		return part
	}
	defs := make([]QueryDefinition, 0, len(files)+1)
	switch {
	case len(others) == 0:
	case matchAny:
		defs = append(defs, definition("any", others...))
	default:
		// The split group's alternatives are single rules, so the others stay
		// one group beside the rest.
		either := QueryGroup{Match: "any"}
		for _, alternative := range others {
			either.Rules = append(either.Rules, alternative.Rules...)
		}
		defs = append(defs, definition("all", either))
	}
	for _, alternative := range files {
		defs = append(defs, definition("all", alternative))
	}
	return defs
}

// alternativeDefinitions returns def's countAlternatives in e's scope. It
// returns nil where the OR should stay whole: when the rows are already limited
// to candidates, which are cheaper to probe one by one than to look for among
// every match, and when they come from a relation that may repeat a content ID.
// A source that admits every row limits nothing.
func (e *QueryExecutor) alternativeDefinitions(def QueryDefinition, access AccessFilter) []QueryDefinition {
	def = def.Normalize()
	scope := e.Scope
	if scope == "" {
		scope = def.MediaScope
	}
	source := *e
	if source.SourceWhere == cursorTruePredicate {
		source.SourceWhere = ""
	}
	if (e.BaseRelationSQL != "" && e.BaseRelationSQL != catalogBaseRelationForScope(scope)) || source.limitsCandidates(access) {
		return nil
	}
	return countAlternatives(def, scope)
}

// countAlternativePlans builds a plan per alternativeDefinitions definition,
// for countSQL to count the titles any of them matches.
func (e *QueryExecutor) countAlternativePlans(def QueryDefinition, access AccessFilter) ([]previewPagePlan, error) {
	args := 0
	var plans []previewPagePlan
	for _, alternative := range e.alternativeDefinitions(def, access) {
		plan, err := e.buildPreviewPagePlan(alternative, access, 1, 0)
		if err != nil {
			return nil, err
		}
		// Books and other titles may be read apart; the union takes each part.
		parts := plan.parts
		if len(parts) == 0 {
			parts = []previewPagePlan{plan}
		}
		for _, part := range parts {
			if args += len(part.cteArgs) + len(part.args); args > maxCountAlternativeArgs {
				return nil, nil
			}
			plans = append(plans, part)
		}
	}
	return plans, nil
}

// matchedIDsSQL selects the content ID of every title the plan matches, in no
// order.
func (p previewPagePlan) matchedIDsSQL() (string, []any) {
	return fmt.Sprintf("%sSELECT mi.content_id %s %s", p.withClause(), p.fromClauseCount, p.whereClause),
		slices.Concat(p.cteArgs, p.args)
}

// alternativesCountSQL is countSQL for a plan with countAlternatives. A limit
// applies to each of them too: once one reaches it, so has the total.
//
// The whole OR stops reading at a collection's item limit. To stop as early,
// each alternative then runs only if those before it found too few titles.
func (p previewPagePlan) alternativesCountSQL() (string, []any) {
	var args []any
	arms := make([]string, len(p.countAlternatives))
	limit := ""
	if p.maxResults > 0 {
		args = append(args, p.maxResults)
		limit = " LIMIT $1"
	}
	for i, alternative := range p.countAlternatives {
		arm, armArgs := alternative.matchedIDsSQL()
		arms[i] = "(" + rebindSQLPlaceholders(arm, len(args)) + limit + ")"
		args = append(args, armArgs...)
	}
	if p.maxResults <= 0 || p.maxResults >= DefaultSmartCollectionItemLimit {
		return fmt.Sprintf("SELECT COUNT(*) FROM (%s%s) %s", strings.Join(arms, " UNION "), limit, countAlternativesAlias), args
	}
	found := []string{"found_0 AS MATERIALIZED " + arms[0]}
	for i, arm := range arms[1:] {
		found = append(found, fmt.Sprintf(
			"found_%[1]d AS MATERIALIZED (SELECT content_id FROM found_%[2]d UNION SELECT content_id FROM %[3]s arm WHERE (SELECT COUNT(*) FROM found_%[2]d) < $1)",
			i+1, i, arm))
	}
	return fmt.Sprintf("WITH %s SELECT COUNT(*) FROM (SELECT content_id FROM found_%d%s) %s",
		strings.Join(found, ", "), len(arms)-1, limit, countAlternativesAlias), args
}
