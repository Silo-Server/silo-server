package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/database"
)

const (
	// originalLanguageSearchTitles is how many titles must match for
	// listOriginalLanguages to search by language.
	originalLanguageSearchTitles = 5000
	// originalLanguageProbeTitles is how many titles of a language the search
	// checks one by one for one that matches.
	originalLanguageProbeTitles = 20
	// originalLanguageMisses is how many languages may have no match among
	// the titles checked before the search stops.
	originalLanguageMisses = 5
)

// listOriginalLanguages returns the sorted original languages of the titles
// matching filters. A catalog holds a few dozen languages over any number of
// titles, so for a viewer who can see many titles it steps through the
// languages in idx_media_items_original_language and stops at the first
// matching title of each. Listing the languages of every matching title, which
// it does for the other viewers, reads all those titles.
//
// The search gives up after a fixed number of checks, so it adds little for a
// viewer whose many titles share few of the languages, and the listing answers
// for the languages it left open.
func listOriginalLanguages(ctx context.Context, pool *pgxpool.Pool, filters BrowseFilters) ([]string, error) {
	fromClause, whereClause, args, empty := filterWhereClauseForSource(filters, "media_items mi", "")
	if empty {
		return []string{}, nil
	}
	matching := fmt.Sprintf(`FROM %s %s AND mi.original_language <> ''`, fromClause, browseFilterPrefix(whereClause))
	titles, err := estimatedRows(ctx, pool, "SELECT 1 "+matching, args)
	if err != nil {
		return nil, fmt.Errorf("estimating titles with an original language: %w", err)
	}

	var languages []string
	left := true
	if titles > originalLanguageSearchTitles {
		var open []string
		var stoppedAt *string
		languages, open, stoppedAt, err = searchOriginalLanguages(ctx, pool, filters)
		if err != nil {
			return nil, fmt.Errorf("searching original languages: %w", err)
		}
		left = len(open) > 0 || stoppedAt != nil
		matching += fmt.Sprintf(" AND (mi.original_language = ANY($%d) OR mi.original_language > $%d::text)", len(args)+1, len(args)+2)
		args = append(args, open, stoppedAt)
	}
	if left {
		listed, err := queryDistinctStrings(ctx, pool, "SELECT DISTINCT mi.original_language "+matching, args)
		if err != nil {
			return nil, fmt.Errorf("listing original languages: %w", err)
		}
		languages = append(languages, listed...)
	}

	trimmed := make([]string, 0, len(languages))
	for _, language := range languages {
		if language = strings.TrimSpace(language); language != "" {
			trimmed = append(trimmed, language)
		}
	}
	slices.Sort(trimmed)
	trimmed = slices.Compact(trimmed)
	return trimmed[:min(len(trimmed), catalogFacetMaxValues)], nil
}

// estimatedRows returns how many rows PostgreSQL expects query to return. It
// plans the query from the table statistics and reads none of its rows, so the
// answer can be off: use it to choose between plans, never as a count.
func estimatedRows(ctx context.Context, pool *pgxpool.Pool, query string, args []any) (float64, error) {
	var raw []byte
	if err := pool.QueryRow(ctx, "EXPLAIN (FORMAT JSON) "+query, database.PlanPerRunArgs(pool, args)...).Scan(&raw); err != nil {
		return 0, err
	}
	return plannedRows(raw)
}

// plannedRows reads how many rows a plan returns from EXPLAIN (FORMAT JSON).
func plannedRows(raw []byte) (float64, error) {
	var plans []struct {
		Plan struct {
			Rows float64 `json:"Plan Rows"`
		}
	}
	if err := json.Unmarshal(raw, &plans); err != nil {
		return 0, err
	}
	if len(plans) == 0 {
		return 0, errors.New("the query has no plan")
	}
	return plans[0].Plan.Rows, nil
}

// searchOriginalLanguages searches the languages of the catalog, in order, for
// a title matching filters. It returns the languages that have one, those with
// more titles than it checked, and, when it stopped for its misses, the last
// language it searched.
func searchOriginalLanguages(ctx context.Context, pool *pgxpool.Pool, filters BrowseFilters) (found, open []string, stoppedAt *string, err error) {
	query, args, empty := searchLanguagesQuery(filters)
	if empty {
		return nil, nil, nil, nil
	}
	rows, err := pool.Query(ctx, query, database.PlanPerRunArgs(pool, args)...)
	if err != nil {
		return nil, nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var language string
		var matched, more, stopped bool
		if err := rows.Scan(&language, &matched, &more, &stopped); err != nil {
			return nil, nil, nil, err
		}
		switch {
		case matched:
			found = append(found, language)
		case more:
			open = append(open, language)
		}
		if stopped {
			stoppedAt = &language
		}
	}
	return found, open, stoppedAt, rows.Err()
}

// searchLanguagesQuery builds the statement and bind args that search the
// languages of the catalog in order for a title matching filters. A row holds
// the language, whether one of its first originalLanguageProbeTitles titles
// matches, when none does whether it has more, and whether the search stopped
// there for its misses. empty reports filters no title can match.
func searchLanguagesQuery(filters BrowseFilters) (query string, args []any, empty bool) {
	probed := fmt.Sprintf(`(
				SELECT * FROM media_items
				WHERE original_language <> '' AND original_language = following.value
				LIMIT %d
			) mi`, originalLanguageProbeTitles)
	fromClause, whereClause, args, empty := filterWhereClauseForSource(filters, probed, "")
	if empty {
		return "", nil, true
	}
	return fmt.Sprintf(`
		WITH RECURSIVE languages(value, matched, misses) AS (
			SELECT ''::text, true, 0
			UNION ALL
			SELECT following.value, probe.matched, languages.misses + (NOT probe.matched)::int
			FROM languages
			CROSS JOIN LATERAL (
				SELECT original_language AS value
				FROM media_items
				WHERE original_language <> '' AND original_language > languages.value
				ORDER BY original_language
				LIMIT 1
			) following
			CROSS JOIN LATERAL (
				SELECT EXISTS (SELECT 1 FROM %s %s) AS matched
				OFFSET 0
			) probe
			WHERE languages.misses < %d
		)
		SELECT languages.value, languages.matched, NOT languages.matched AND EXISTS (
			SELECT 1 FROM media_items
			WHERE original_language <> '' AND original_language = languages.value
			OFFSET %d
		), NOT languages.matched AND languages.misses = %d
		FROM languages
		WHERE languages.value <> ''
	`, fromClause, browseFilterPrefix(whereClause), originalLanguageMisses,
		originalLanguageProbeTitles, originalLanguageMisses), args, false
}
