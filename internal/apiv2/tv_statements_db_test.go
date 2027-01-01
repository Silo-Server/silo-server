package apiv2

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/imagesize"
	"github.com/Silo-Server/silo-server/internal/scanner"
	"github.com/Silo-Server/silo-server/internal/settingscontract"
	"github.com/Silo-Server/silo-server/internal/tv"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// countedStatements is a pgx tracer that counts the statements a pool runs,
// the opening and the commit of a transaction included.
type countedStatements struct{ n atomic.Int64 }

func (c *countedStatements) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	c.n.Add(1)
	return ctx
}

func (*countedStatements) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// tvViewerAs is the real viewer handler answering for one stored profile:
// the test routes resolve a profile the database does not hold.
type tvViewerAs struct {
	*handlers.TVViewerHandler
	scope access.Scope
}

func (v tvViewerAs) TVChannelPage(ctx context.Context, _ access.Scope, query tv.ChannelQuery, at tv.ListPosition, limit int) ([]tv.VisibleChannel, int, int, tv.PageRevision, error) {
	return v.TVViewerHandler.TVChannelPage(ctx, v.scope, query, at, limit)
}

func (v tvViewerAs) TVGuidePage(ctx context.Context, _ access.Scope, query tv.GuideQuery) (tv.GuidePage, error) {
	return v.TVViewerHandler.TVGuidePage(ctx, v.scope, query)
}

func (v tvViewerAs) TVOnNow(ctx context.Context, _ access.Scope, query tv.OnNowQuery) (tv.OnNowPage, error) {
	return v.TVViewerHandler.TVOnNow(ctx, v.scope, query)
}

func (v tvViewerAs) TVProgramSummaries(ctx context.Context, _ access.Scope, ids []string, art imagesize.Request) (map[string]tv.ProgramSummary, error) {
	return v.TVViewerHandler.TVProgramSummaries(ctx, v.scope, ids, art)
}

func (v tvViewerAs) TVTimezone(ctx context.Context, _ access.Scope) string {
	return v.TVViewerHandler.TVTimezone(ctx, v.scope)
}

// seedTVCostLineup stores a profile and four channels, one of films, one of
// episodes, one with nothing scheduled and one whose files are all missing,
// each in a collection of its own ("films", "episodes", "empty", "gone") and
// the first three in one ("all"). It returns the
// profile, the collections by name, and when the first slots start.
func seedTVCostLineup(t *testing.T, pool *pgxpool.Pool) (access.Scope, map[string]string, time.Time) {
	t.Helper()
	ctx := context.Background()
	prefix := fmt.Sprintf("tv-cost-%d-", time.Now().UnixNano())
	library := seedLibrary(t, pool, prefix+"library")
	film, series, episode := prefix+"film", prefix+"series", prefix+"episode"
	var userID int
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role, live_access) VALUES ($1, 'user', 'all') RETURNING id`, prefix+"user").Scan(&userID); err != nil {
		t.Fatalf("seed account: %v", err)
	}
	profile := access.Scope{UserID: userID, ProfileID: prefix + "profile"}
	mustExec(t, pool, `INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'viewer')`, profile.ProfileID, userID)
	mustExec(t, pool, `INSERT INTO media_items (content_id, type, title, content_rating) VALUES ($1, 'movie', 'Film', ''), ($2, 'series', 'Series', '')`, film, series)
	mustExec(t, pool, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $3), ($2, $3)`, film, series, library)
	mustExec(t, pool, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title) VALUES ($1, $2, 1, 1, 'Pilot')`, episode, series)
	repo := tv.NewRepository(pool)
	start := time.Now().UTC().Truncate(time.Hour)
	collections := map[string]string{}
	t.Cleanup(func() {
		for name, id := range collections {
			if strings.HasPrefix(name, "channel:") {
				continue
			}
			mustExec(t, pool, `DELETE FROM tv_collections WHERE id = $1`, id)
		}
		mustExec(t, pool, `DELETE FROM tv_channels WHERE starts_with(name, $1)`, prefix)
		mustExec(t, pool, `DELETE FROM media_files WHERE starts_with(file_path, $1)`, "/"+prefix)
		mustExec(t, pool, `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{film, series})
		mustExec(t, pool, `DELETE FROM users WHERE id = $1`, userID)
	})
	channel := func(name string, column, item string) string {
		created, err := repo.CreateChannel(ctx, tv.Channel{SourceID: tv.ScheduledSourceID, Name: prefix + name, Enabled: true, Present: true})
		if err != nil {
			t.Fatalf("create channel: %v", err)
		}
		for hour := 0; item != "" && hour < 6; hour++ {
			var fileID int
			if err := pool.QueryRow(ctx, `INSERT INTO media_files (`+column+`, media_folder_id, file_path, duration, file_size)
				VALUES ($1, $2, $3 || nextval(pg_get_serial_sequence('media_files', 'id')), 3600, 1) RETURNING id`, item, library, "/"+prefix).Scan(&fileID); err != nil {
				t.Fatalf("seed file: %v", err)
			}
			if _, err := repo.CreateProgram(ctx, tv.Program{ChannelID: created.ID, StartAt: start.Add(time.Duration(hour) * time.Hour),
				EndAt: start.Add(time.Duration(hour+1) * time.Hour), Title: name, Origin: tv.ProgramOriginScheduled, FileID: &fileID}); err != nil {
				t.Fatalf("create slot: %v", err)
			}
		}
		return created.ID
	}
	films, episodes, empty := channel("films", "content_id", film), channel("episodes", "episode_id", episode), channel("empty", "", "")
	// A channel whose slots are scheduled and whose files have all gone
	// missing: there is something to decide and nothing the profile may play.
	gone := channel("gone", "content_id", film)
	mustExec(t, pool, `UPDATE media_files SET missing_since = now() WHERE id IN (SELECT file_id FROM tv_epg_programs WHERE channel_id = $1)`, gone)
	for name, ids := range map[string][]string{"films": {films}, "episodes": {episodes}, "empty": {empty}, "gone": {gone}, "all": {films, episodes, empty}} {
		collection, err := repo.CreateCollection(ctx, tv.Collection{Name: prefix + name, DefaultVisible: true})
		if err != nil {
			t.Fatalf("create collection: %v", err)
		}
		collections[name] = collection.ID
		// A collection of one channel also names that channel.
		if len(ids) == 1 {
			collections["channel:"+name] = ids[0]
		}
		if _, err := repo.ReplaceCollectionChannels(ctx, collection.ID, collection.Revision, ids); err != nil {
			t.Fatalf("fill collection: %v", err)
		}
	}

	return profile, collections, start
}

// TestTVReadsRunAFixedNumberOfStatementsDB pins the figures docs/tv-api.md
// gives for what a TV read costs the database, counted on the connection
// through the real routes, the real viewer handler and the real store: the
// channel list, a guide page with and without summaries, and an on-now page.
// The counts are the read's own. Every request also runs what signing in and
// resolving the profile run and one read of the server's TV settings for the
// on/off gate, which these routes are served without here.
//
// A guide page and an on-now page read the profile's time zone setting, which
// the channel list does not: one statement. Summaries add two when a page
// plays only films, four when only episodes, and five when both.
func TestTVReadsRunAFixedNumberOfStatementsDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse test database url: %v", err)
	}
	counted := &countedStatements{}
	config.ConnConfig.Tracer = counted
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	profile, collections, start := seedTVCostLineup(t, pool)
	repo := tv.NewRepository(pool)
	items, episodeRepo := catalogpkg.NewItemRepository(pool), catalogpkg.NewEpisodeRepository(pool)
	manifest, err := settingscontract.Load()
	if err != nil {
		t.Fatal(err)
	}
	viewer := handlers.NewTVViewerHandler(tv.NewProjector(repo), handlers.NewSettingValuesHandler(pgstore.NewPostgresProvider(pool), manifest))
	viewer.SetCatalog(catalogpkg.NewDetailService(items, episodeRepo, catalogpkg.NewSeasonRepository(pool), catalogpkg.NewPersonRepository(pool), scanner.NewFileRepository(pool)), episodeRepo)
	deps := fixtureDeps()
	settings := tv.DefaultSettings()
	settings.Enabled = true
	deps.TV, deps.TVViewer = fakeTV{settings: settings}, tvViewerAs{TVViewerHandler: viewer, scope: profile}
	h := newTestHandler(t, deps)

	const (
		list     = 6 // begin, the profile, collections, their channels, channels, commit
		timezone = 1 // the profile's tv.timezone setting
		page     = list + 2 + timezone
	)
	window := "&start=" + start.Format(time.RFC3339) + "&end=" + start.Add(3*time.Hour).Format(time.RFC3339)
	for _, c := range []struct {
		name, path string
		want       int64
	}{
		{"the channel list", "/tv/channels?collection_id=" + collections["all"], list},
		{"a guide page", "/tv/guide?collection_id=" + collections["all"] + window, page},
		{"a guide page of one channel", "/tv/guide?limit=1&collection_id=" + collections["all"] + window, page},
		{"a guide page with summaries of films", "/tv/guide?include=summary&collection_id=" + collections["films"] + window, page + 2},
		{"a guide page with summaries of episodes", "/tv/guide?include=summary&collection_id=" + collections["episodes"] + window, page + 4},
		{"a guide page with summaries of both", "/tv/guide?include=summary&collection_id=" + collections["all"] + window, page + 5},
		// Empty pages skip program details on the guide and file checks on On Now.
		{"an on-now page with nothing on", "/tv/on-now?collection_id=" + collections["empty"], page - 1},
		{"a guide page with nothing on", "/tv/guide?collection_id=" + collections["empty"] + window, page - 1},
		// None playable. The guide checks access as it streams slots, so
		// it skips the program details query. Neither page reads summaries.
		{"an on-now page with nothing playable", "/tv/on-now?collection_id=" + collections["gone"], page},
		{"a guide page with summaries and nothing playable", "/tv/guide?include=summary&collection_id=" + collections["gone"] + window, page - 1},
		{"an on-now page of films", "/tv/on-now?collection_id=" + collections["films"], page + 2},
		{"an on-now page of episodes", "/tv/on-now?collection_id=" + collections["episodes"], page + 4},
		{"an on-now page of both", "/tv/on-now?collection_id=" + collections["all"], page + 5},
		// One channel, with the five programs after the one on air: the
		// page's statements, whatever the length of the list.
		{"on-now of one channel of films", "/tv/on-now?upcoming=5&channel_id=" + collections["channel:films"], page + 2},
		{"on-now of one channel of episodes", "/tv/on-now?upcoming=5&channel_id=" + collections["channel:episodes"], page + 4},
		{"on-now of one channel with nothing on", "/tv/on-now?upcoming=5&channel_id=" + collections["channel:empty"], page - 1},
		{"on-now of one channel with nothing playable", "/tv/on-now?upcoming=5&channel_id=" + collections["channel:gone"], page},
		{"an on-now page of both with lists", "/tv/on-now?upcoming=5&collection_id=" + collections["all"], page + 5},
	} {
		before := counted.n.Load()
		rec := do(t, h, http.MethodGet, Prefix+c.path, "", tvTestViewer)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d: %s", c.name, rec.Code, rec.Body.String())
		}
		if got := counted.n.Load() - before; got != c.want {
			t.Errorf("%s ran %d statements, want %d", c.name, got, c.want)
		}
	}
}

// The profile may lose a program match and gain another without a lineup
// edit or a change in the result count. The next offset would then skip or
// repeat a channel. Exercise all three cursors through the stored files.
func TestTVSearchCursorRejectsChangedMatchesDB(t *testing.T) {
	pool := viewerAccessTestPool(t)
	profile, ids, _ := seedTVCostLineup(t, pool)
	film, episode, empty, missing := ids["channel:films"], ids["channel:episodes"], ids["channel:empty"], ids["channel:gone"]
	mustExec(t, pool, `UPDATE tv_epg_programs SET title = 'Evening bulletin' WHERE channel_id = ANY($1)`, []string{film, episode})
	mustExec(t, pool, `INSERT INTO tv_epg_programs (id,channel_id,start_at,end_at,title,origin,file_id)
		SELECT gen_random_uuid()::text, $1, start_at, end_at, 'Evening bulletin', origin, file_id
		FROM tv_epg_programs WHERE channel_id=$2`, empty, missing)
	p := tv.NewProjector(tv.NewRepository(pool))
	p.EnableLineupCache()
	deps := fixtureDeps()
	settings := tv.DefaultSettings()
	settings.Enabled = true
	deps.TV, deps.TVViewer = fakeTV{settings: settings}, tvViewerAs{TVViewerHandler: handlers.NewTVViewerHandler(p, nil), scope: profile}
	deps.Now = time.Now
	h := newTestHandler(t, deps)
	type result struct {
		Revision string         `json:"lineup_revision"`
		Search   string         `json:"search_revision"`
		Partial  bool           `json:"search_partial"`
		Page     PageInfo       `json:"page"`
		Position TVListPosition `json:"position"`
	}
	read := func(route string) result {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; {
			rec := do(t, h, http.MethodGet, route, "", tvTestViewer)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s: %d %s", route, rec.Code, rec.Body)
			}
			var page result
			decodeBody(t, rec.Body, &page)
			if page.Partial && time.Now().Before(deadline) {
				continue
			}
			if page.Position.Total != 2 || page.Page.NextCursor == "" {
				t.Fatalf("expected two matches and a cursor, got %+v", page)
			}
			return page
		}
	}
	first := map[string]result{}
	for _, route := range []string{"/tv/channels", "/tv/guide", "/tv/on-now"} {
		path := Prefix + route + "?q=bulletin&limit=1&collection_id=" + ids["all"]
		first[path] = read(path)
	}
	mustExec(t, pool, `UPDATE media_files SET missing_since = CASE WHEN missing_since IS NULL THEN now() END
		WHERE id IN (SELECT file_id FROM tv_epg_programs WHERE channel_id = ANY($1))`, []string{film, missing})
	for path, old := range first {
		rec := do(t, h, http.MethodGet, path+"&cursor="+url.QueryEscape(old.Page.NextCursor), "", tvTestViewer)
		requireProblem(t, rec, TypeInvalidCursor)
		fresh := read(path)
		if old.Revision != fresh.Revision || old.Search == "" || old.Search == fresh.Search {
			t.Errorf("%s: expected only the search revision to change", path)
		}
	}
}
