package tv

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// Options lists sources and rule values for the requesting profile. A facet
// such as an actor's name needs the same access check as the title itself.
func (s *PersonalService) Options(ctx context.Context, scope access.Scope, q PersonalOptionsQuery) ([]PersonalOption, bool, error) {
	v, err := s.repo.personalViewer(ctx, scope)
	if err != nil {
		return nil, false, err
	}
	if !utf8.ValidString(q.Search) || strings.ContainsRune(q.Search, 0) || utf8.RuneCountInString(q.Search) > MaxSearchRunes {
		return nil, false, &FieldError{Field: "q", Detail: fmt.Sprintf("must be valid text of at most %d characters", MaxSearchRunes)}
	}
	q.Search = strings.TrimSpace(q.Search)
	if q.Limit == 0 {
		q.Limit = 25
	}
	if q.Limit < 1 || q.Limit > 100 {
		return nil, false, &FieldError{Field: "limit", Detail: "must be between 1 and 100"}
	}
	if q.Offset < 0 {
		return nil, false, &FieldError{Field: "cursor", Detail: "invalid offset"}
	}
	// One budget covers the whole page, including all Smart rule checks.
	ctx, cancel := context.WithTimeoutCause(ctx, 10*time.Second, ErrPersonalBusy)
	defer cancel()
	var page []PersonalOption
	switch q.Kind {
	case "library_collection", "personal_collection":
		page, err = s.collectionOptions(ctx, v, q)
	case "library":
		page, err = s.libraryOptions(ctx, v.filter, q)
	case "season":
		page, err = s.seasonOptions(ctx, v.filter, q)
	default:
		page, err = s.titleOptions(ctx, v.filter, q)
	}
	if errors.Is(context.Cause(ctx), ErrPersonalBusy) {
		return nil, false, ErrPersonalBusy
	}
	if err != nil {
		return nil, false, err
	}
	if len(page) > q.Limit {
		return page[:q.Limit], true, nil
	}
	return page, false, nil
}

func (s *PersonalService) libraryOptions(ctx context.Context, filter catalog.AccessFilter, q PersonalOptionsQuery) ([]PersonalOption, error) {
	ids, none := filter.LibraryScope(nil)
	if none {
		return nil, nil
	}
	return queryAll(ctx, s.repo.db, scanPersonalOption(q.Kind), `
		SELECT id::text, name FROM media_folders
		WHERE enabled AND lower(btrim(type, `+catalog.SQLTrimSpaceChars+`)) IN ('movie','movies','tv','series','show','tvshows','mixed')
			AND ($1::int[] IS NULL OR id = ANY($1))
			AND NOT (id = ANY(COALESCE($2::int[], '{}')))
			AND (id::text = $3 OR strpos(lower(name),lower($3)) > 0)
		ORDER BY (id::text = $3) DESC, lower(name), id LIMIT $4 OFFSET $5`,
		ids, filter.DisabledLibraryIDs, q.Search, q.Limit+1, q.Offset)
}

// A series alone is not sufficient to advertise every season. Check a
// schedulable version of a listed episode in each season, including zero.
func (s *PersonalService) seasonOptions(ctx context.Context, filter catalog.AccessFilter, q PersonalOptionsQuery) ([]PersonalOption, error) {
	if !validSelectorText(q.SeriesID) {
		return nil, &FieldError{Field: "series_id", Detail: "required for seasons"}
	}
	where, args := candidateFileAccess(filter, []any{q.SeriesID, q.Search, q.Limit + 1, q.Offset, maxSeasonNumber})
	predicates := []string{where}
	optionTitleAccess(filter, &predicates, &args)
	page, err := queryAll(ctx, s.repo.db, scanPersonalOption(q.Kind), `
		SELECT DISTINCT e.season_number
		FROM media_items mi JOIN episodes e ON e.series_id = mi.content_id
		JOIN media_files mf ON mf.episode_id = e.content_id
		WHERE mi.content_id = $1 AND mi.type = 'series' AND NOT e.unlisted
			AND e.season_number BETWEEN 0 AND $5 AND strpos(e.season_number::text, $2) > 0
			AND `+strings.Join(predicates, " AND ")+`
		ORDER BY e.season_number LIMIT $3 OFFSET $4`, args...)
	if err == nil && len(page) == 0 {
		// An empty search result on a valid series is still a successful page.
		err = s.checkPersonalReferences(ctx, Content{Sources: ContentSources{SeriesIDs: []string{q.SeriesID}}}, filter)
	}
	return page, err
}

func optionTitleAccess(filter catalog.AccessFilter, conditions *[]string, args *[]any) {
	next := len(*args) + 1
	catalog.ApplyLibraryAccessFilter("mi.content_id", filter, conditions, args, &next)
	catalog.ApplySectionAccessFilter("mi", filter, conditions, args, &next)
	if filter.AllowedLibraryIDs == nil {
		*conditions = append(*conditions, catalog.InSomeLibraryWhere("mi.content_id"))
	}
}

// Use the candidate selector's file policy before deduplication and paging.
// No inaccessible title can supply a filter value or advance the cursor.
func optionTitles(filter catalog.AccessFilter) (string, []any) {
	titles := personalTitles(filter)
	conditions := []string{"(" + titles.SourceWhere + ")"}
	args := titles.SourceArgs
	optionTitleAccess(filter, &conditions, &args)
	return strings.Join(conditions, " AND "), args
}

func (s *PersonalService) titleOptions(ctx context.Context, filter catalog.AccessFilter, q PersonalOptionsQuery) ([]PersonalOption, error) {
	where, args := optionTitles(filter)
	search := fmt.Sprintf("$%d", len(args)+1)
	args = append(args, q.Search, q.Limit+1, q.Offset)
	page := fmt.Sprintf(" LIMIT $%d OFFSET $%d", len(args)-1, len(args))
	var sql string
	switch q.Kind {
	case "series":
		// Exact ID matches let an editor restore a selection outside page one.
		sql = `SELECT mi.content_id, mi.title FROM media_items mi
			WHERE mi.type = 'series' AND ` + where + `
			AND (mi.content_id = ` + search + ` OR strpos(lower(mi.title), lower(` + search + `)) > 0)
			ORDER BY (mi.content_id = ` + search + `) DESC, lower(mi.title), mi.content_id`
	case "genre", "studio":
		column := "mi.genres"
		if q.Kind == "studio" {
			column = "mi.studios"
		}
		sql = `SELECT name FROM media_items mi CROSS JOIN LATERAL unnest(` + column + `) name
			WHERE ` + where + ` AND btrim(name) <> '' AND strpos(lower(name), lower(` + search + `)) > 0
			GROUP BY name ORDER BY lower(name), name`
	case "decade":
		sql = `SELECT mi.year / 10 * 10 FROM media_items mi
			WHERE ` + where + ` AND mi.year BETWEEN 10 AND 9999
			AND strpos((mi.year / 10 * 10)::text, ` + search + `) > 0
			GROUP BY mi.year / 10 ORDER BY mi.year / 10 DESC`
	case "actor", "director", "writer":
		role := map[string]models.PersonKind{"actor": models.PersonKindActor, "director": models.PersonKindDirector, "writer": models.PersonKindWriter}[q.Kind]
		args = append(args, role)
		sql = `SELECT DISTINCT ON (lower(p.name)) p.name FROM people p
			WHERE btrim(p.name) <> '' AND strpos(lower(p.name),lower(` + search + `)) > 0
			AND EXISTS (SELECT 1 FROM item_people ip JOIN media_items mi ON mi.content_id = ip.content_id
				WHERE ip.person_id = p.id AND ip.kind = ` + fmt.Sprintf("$%d", len(args)) + ` AND ` + where + `)
			ORDER BY lower(p.name), p.name`
	default:
		return nil, &FieldError{Field: "kind", Detail: "unknown option kind"}
	}
	return queryAll(ctx, s.repo.db, scanPersonalOption(q.Kind), sql+page, args...)
}

func scanPersonalOption(kind string) pgx.RowToFunc[PersonalOption] {
	return func(row pgx.CollectableRow) (PersonalOption, error) {
		option := PersonalOption{Kind: kind}
		switch kind {
		case "season", "decade":
			var number int
			err := row.Scan(&number)
			option.Label, option.Value = strconv.Itoa(number), number
			return option, err
		case "series", "library":
			err := row.Scan(&option.ID, &option.Label)
			return option, err
		default:
			err := row.Scan(&option.Label)
			option.Value = option.Label
			return option, err
		}
	}
}
