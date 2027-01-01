package library

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// world is a catalog and one plugin with requests.
type world struct {
	t       *testing.T
	pool    *pgxpool.Pool
	owner   requestsystem.Owner
	who     requestsystem.Person
	watcher *Watcher
	facts   *Facts
	queries atomic.Int32 // run on pool
}

func newWorld(t *testing.T) *world {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	w := &world{t: t, owner: requestsystem.Owner{PluginID: "test." + uuid.NewString(), CapabilityID: "requests"}}
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.Tracer = w
	if w.pool, err = pgxpool.NewWithConfig(t.Context(), config); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.pool.Close)
	t.Cleanup(func() {
		for _, table := range []string{"request_system_events", "request_system_library", "request_system_turns", "request_system_records"} {
			w.exec(`DELETE FROM `+table+` WHERE plugin_id = $1`, w.owner.PluginID)
		}
	})
	w.watcher = NewWatcher(w.pool)
	w.facts = NewFacts(w.pool, access.NewResolver(auth.NewUserRepository(w.pool), pgstore.NewPostgresProvider(w.pool), nil))
	w.who = w.person()
	return w
}

func (w *world) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	w.queries.Add(1)
	return ctx
}

func (w *world) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (w *world) exec(query string, args ...any) {
	w.t.Helper()
	if _, err := w.pool.Exec(context.WithoutCancel(w.t.Context()), query, args...); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) id(query string, args ...any) int {
	w.t.Helper()
	var id int
	if err := w.pool.QueryRow(w.t.Context(), query, args...).Scan(&id); err != nil {
		w.t.Fatal(err)
	}
	return id
}

func (w *world) person() requestsystem.Person {
	w.t.Helper()
	name := "library-" + uuid.NewString()
	account := w.id(`INSERT INTO users (username, email, password_hash, role) VALUES ($1, $2, 'x', 'user') RETURNING id`, name, name+"@example.test")
	w.t.Cleanup(func() { w.exec(`DELETE FROM users WHERE id = $1`, account) })
	return w.profile(account)
}

func (w *world) profile(account int) requestsystem.Person {
	w.t.Helper()
	person := requestsystem.Person{AccountID: account, ProfileID: uuid.NewString()}
	w.exec(`INSERT INTO user_profiles (user_id, id, name) VALUES ($1, $2, $2)`, account, person.ProfileID)
	return person
}

func (w *world) library(mediaType string) int {
	w.t.Helper()
	id := w.id(`INSERT INTO media_folders (type, name, enabled) VALUES ($1, $2, true) RETURNING id`, mediaType, "library "+uuid.NewString())
	w.t.Cleanup(func() { w.exec(`DELETE FROM media_folders WHERE id = $1`, id) })
	return id
}

// item adds a movie or series to a library and returns its content ID.
func (w *world) item(library int, title *pluginv1.RequestTitle) string {
	w.t.Helper()
	id := "test-" + uuid.NewString()
	ids := title.GetExternalIds()
	w.exec(`INSERT INTO media_items (content_id, type, title, tmdb_id, tvdb_id, imdb_id, status) VALUES ($1, $2, 'x', $3, $4, $5, 'matched')`,
		id, title.GetMediaType(), ids["tmdb"], ids["tvdb"], ids["imdb"])
	w.t.Cleanup(func() { w.exec(`DELETE FROM media_items WHERE content_id = $1`, id) })
	if kind := title.GetMediaType(); kind != mediaMovie && kind != mediaSeries {
		for provider, value := range ids {
			w.exec(`INSERT INTO media_item_provider_ids (content_id, item_type, provider, provider_id) VALUES ($1, $2, $3, $4)`, id, kind, provider, value)
		}
	}
	w.exec(`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, id, library)
	return id
}

// file adds a file of a movie.
func (w *world) file(library int, item, resolution string, languages ...string) int {
	w.t.Helper()
	tracks := []map[string]string{}
	for _, language := range languages {
		tracks = append(tracks, map[string]string{"language": language})
	}
	return w.id(`INSERT INTO media_files (media_folder_id, content_id, file_path, resolution, audio_tracks)
		VALUES ($1, $2, $3, $4, $5) RETURNING id`, library, item, "/media/"+uuid.NewString()+".mkv", resolution, tracks)
}

// episode adds an episode, aired days from today, and a file for each
// resolution. It returns the files.
func (w *world) episode(library int, series string, season, number, days int, resolutions ...string) []int {
	w.t.Helper()
	id := fmt.Sprintf("%s-s%de%d", series, season, number)
	w.exec(`INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, air_date)
		VALUES ($1, $2, $3, $4, 'x', current_date + $5::int)`, id, series, season, number, days)
	var out []int
	for _, resolution := range resolutions {
		file := w.file(library, series, resolution)
		w.exec(`UPDATE media_files SET episode_id = $2 WHERE id = $1`, file, id)
		out = append(out, file)
	}
	return out
}

func (w *world) gone(files ...int) {
	w.t.Helper()
	w.exec(`UPDATE media_files SET missing_since = now() WHERE id = ANY($1)`, files)
}

func (w *world) back(files ...int) {
	w.t.Helper()
	w.exec(`UPDATE media_files SET missing_since = NULL WHERE id = ANY($1)`, files)
}

func (w *world) enable(library int, enabled bool) {
	w.t.Helper()
	w.exec(`UPDATE media_folders SET enabled = $2 WHERE id = $1`, library, enabled)
}

// request stores a request for the title in this phase.
func (w *world) request(title *pluginv1.RequestTitle, phase string) string {
	w.t.Helper()
	keys := []string{}
	for provider, id := range title.GetExternalIds() {
		keys = append(keys, title.GetMediaType()+":"+provider+":"+id)
	}
	slices.Sort(keys)
	id := uuid.NewString()
	w.exec(`INSERT INTO request_system_records (id, plugin_id, capability_id, user_id, profile_id, media_type, external_ids, title_keys,
			name, year, seasons, permissions, approval, approved_permissions, phase, label, detail, reason, content, unique_keys, data)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, '{}', '{request}', 'not_needed', '{}', $11, '', '', '', '{}', '{}', '')`,
		id, w.owner.PluginID, w.owner.CapabilityID, w.who.AccountID, w.who.ProfileID, title.GetMediaType(), title.GetExternalIds(), keys,
		title.GetName(), title.GetYear(), phase)
	return id
}

var titleNumber atomic.Int64

func init() { titleNumber.Store(time.Now().UnixNano() / 1000) }

// newTitle is a title no other test uses.
func newTitle(mediaType string) *pluginv1.RequestTitle {
	n := strconv.FormatInt(titleNumber.Add(1), 10)
	return &pluginv1.RequestTitle{MediaType: mediaType, ExternalIds: map[string]string{"tmdb": n}, Name: "Title " + n, Year: 2026}
}

// pass moves everything the watcher has timed into the past, as if it had
// been sweeping all along.
func (w *world) pass(d time.Duration) {
	w.t.Helper()
	const shift = `COALESCE((SELECT jsonb_object_agg(key, value::bigint - $2::bigint) FROM jsonb_each(%s)), '{}')`
	w.exec(`UPDATE request_system_library SET arrived = `+fmt.Sprintf(shift, "arrived")+`, missed = `+fmt.Sprintf(shift, "missed")+`
		WHERE plugin_id = $1`, w.owner.PluginID, int64(d.Seconds()))
	w.exec(`UPDATE request_system_turns SET watching_since = watching_since - make_interval(secs => $2) WHERE plugin_id = $1`,
		w.owner.PluginID, d.Seconds())
}

// sweep runs the next sweep and returns the titles the plugin is told about.
func (w *world) sweep() []string {
	w.t.Helper()
	w.exec(`UPDATE request_system_turns SET swept_at = swept_at - make_interval(secs => $2) WHERE plugin_id = $1`,
		w.owner.PluginID, SweepInterval.Seconds())
	if _, err := w.watcher.Sweep(w.t.Context(), w.owner); err != nil {
		w.t.Fatal(err)
	}
	return w.told()
}

// told takes the events that wait for the plugin.
func (w *world) told() []string {
	w.t.Helper()
	rows, err := w.pool.Query(w.t.Context(), `DELETE FROM request_system_events WHERE plugin_id = $1 RETURNING title->>'name'`, w.owner.PluginID)
	if err != nil {
		w.t.Fatal(err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		w.t.Fatal(err)
	}
	return names
}

func (w *world) quiet(when string) {
	w.t.Helper()
	if told := w.sweep(); len(told) != 0 {
		w.t.Fatalf("%s: the plugin was told about %q", when, told)
	}
}

func (w *world) news(when string, title *pluginv1.RequestTitle) {
	w.t.Helper()
	if told := w.sweep(); !slices.Equal(told, []string{title.GetName()}) {
		w.t.Fatalf("%s: the plugin was told about %q, want %q", when, told, title.GetName())
	}
}
