package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
)

// The episode filter lists read genres and the other show columns from the
// shows, not once per episode. A show's values must still be listed only when
// the viewer can see one of its episodes.
func TestEpisodeFilterListsReadShowsDB(t *testing.T) {
	admin := newBatchEquivTestPool(t)
	ctx := t.Context()
	// The leading zero sorts these genres first, inside the lists' cap, whatever
	// else a shared database holds.
	prefix := fmt.Sprintf("0-episode-lists-%d-", time.Now().UnixNano())

	var main, other, disabled int
	for _, id := range []*int{&main, &other, &disabled} {
		if err := admin.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`, prefix).Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = admin.Exec(context.Background(), `DELETE FROM media_folders WHERE id = ANY($1)`, []int{main, other, disabled})
	})

	// Each show's one genre is its name, so a genre list names the shows it read.
	for _, show := range []struct {
		name            string
		kind            string
		age             int
		tags            []string
		shows, episodes []int // the libraries that hold the show and its episodes
	}{
		{name: "plain", shows: []int{main}, episodes: []int{main}},
		{name: "two-libraries", shows: []int{main, other}, episodes: []int{main, other}},
		{name: "no-files", shows: []int{main}},
		{name: "episodes-elsewhere", shows: []int{main}, episodes: []int{other}},
		{name: "show-elsewhere", shows: []int{other}, episodes: []int{main}},
		{name: "disabled-show", shows: []int{main, disabled}, episodes: []int{main}},
		{name: "disabled-episodes", shows: []int{main}, episodes: []int{main, disabled}},
		{name: "mature", age: 17, shows: []int{main}, episodes: []int{main}},
		{name: "mature-allowed", age: 17, shows: []int{main}, episodes: []int{main}},
		{name: "tagged", tags: []string{"gore"}, shows: []int{main}, episodes: []int{main}},
		{name: "podcast", kind: "podcast", shows: []int{main}, episodes: []int{main}},
	} {
		id, kind := prefix+show.name, "series"
		if show.kind != "" {
			kind = show.kind
		}
		batchEquivExec(t, admin, `INSERT INTO media_items (content_id, type, title, status, genres, content_rating, content_rating_age, custom_tags)
			VALUES ($1, $2, $1, 'matched', ARRAY[$1::text], 'rated', $3, COALESCE($4::text[], '{}'))`, id, kind, show.age, show.tags)
		batchEquivExec(t, admin, `INSERT INTO media_item_libraries (content_id, media_folder_id) SELECT $1, unnest($2::int[])`, id, show.shows)
		batchEquivExec(t, admin, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title) SELECT $1 || '-e' || n, $1, 1, n, 'Episode' FROM generate_series(1, 2) n`, id)
		batchEquivExec(t, admin, `INSERT INTO episode_libraries (episode_id, media_folder_id) SELECT $1 || '-e2', unnest($2::int[])`, id, show.episodes)
	}

	config := admin.Config()
	genres := &genreListTracer{}
	config.ConnConfig.Tracer = genres
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	resolver := NewCatalogResolver(NewBrowseRepository(pool), nil)

	child := access.MaturityLimits{MaxContentRating: "PG-13"}.WithExcludedTags([]string{"gore"}).WithAllowedTitles([]string{prefix + "mature-allowed", prefix + "tagged"})
	for _, tc := range []struct {
		name    string
		library int
		viewer  AccessFilter
		want    []string
	}{
		{"one library", main, AccessFilter{}, []string{"disabled-episodes", "disabled-show", "mature", "mature-allowed", "plain", "tagged", "two-libraries"}},
		{"every library", 0, AccessFilter{}, []string{"disabled-episodes", "disabled-show", "episodes-elsewhere", "mature", "mature-allowed", "plain", "show-elsewhere", "tagged", "two-libraries"}},
		{"a disabled library", 0, AccessFilter{DisabledLibraryIDs: []int{disabled}}, []string{"episodes-elsewhere", "mature", "mature-allowed", "plain", "show-elsewhere", "tagged", "two-libraries"}},
		{"one library beside a disabled one", main, AccessFilter{DisabledLibraryIDs: []int{disabled}}, []string{"mature", "mature-allowed", "plain", "tagged", "two-libraries"}},
		{"a child's libraries", 0, AccessFilter{AllowedLibraryIDs: []int{main, other}, MaturityLimits: child}, []string{"disabled-episodes", "disabled-show", "episodes-elsewhere", "mature-allowed", "plain", "show-elsewhere", "two-libraries"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := CatalogRequest{Source: CatalogSourceQuery, Query: QueryDefinition{MediaScope: "episode"}}
			if tc.library > 0 {
				req.Query.LibraryIDs = []int{tc.library}
			}
			genres.sql = ""
			lists, err := resolver.ListFiltersWithOptions(ctx, req, tc.viewer, CatalogFilterOptions{})
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, genre := range lists.Genres {
				if name, ok := strings.CutPrefix(genre, prefix); ok {
					got = append(got, name)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("genres of %v, want %v", got, tc.want)
			}
			var plan string
			if err := admin.QueryRow(ctx, "EXPLAIN (FORMAT JSON) "+genres.sql, genres.args...).Scan(&plan); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(plan, `"Relation Name": "episodes"`) {
				t.Errorf("the genre list reads episodes:\n%s", plan)
			}
		})
	}
}

// genreListTracer keeps the last genre list statement.
type genreListTracer struct {
	sql  string
	args []any
}

func (g *genreListTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "UNNEST(mi.genres)") {
		g.sql, g.args = data.SQL, data.Args
	}
	return ctx
}

func (*genreListTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
