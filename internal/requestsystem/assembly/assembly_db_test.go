package assembly

import (
	"maps"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
)

// A watchlist leaves out the people their own request tells about the title.
func TestWaitersDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	waiters := Waiters{Repository: mediarequests.NewRepository(pool, nil)}

	const plugin, title = "test.requests", 603
	for name, tc := range map[string]struct {
		phase  string
		age    string
		tmdb   string
		active string
		plugin string // what became of it, as SQL
		want   bool
	}{
		"waiting":               {phase: "waiting", want: true},
		"ordered":               {phase: "working", want: true},
		"stuck":                 {phase: "attention", want: true},
		"just arrived":          {phase: "done", want: true},
		"arrived days ago":      {phase: "done", age: "2 days"},
		"ordered long ago":      {phase: "working", age: "90 days", want: true},
		"declined":              {phase: "ended"},
		"deleted":               {phase: "removed"},
		"another title":         {phase: "working", tmdb: "604"},
		"another active system": {phase: "working", active: "test.other"},
		"plugin turned off":     {phase: "working", plugin: `UPDATE plugin_installations SET enabled = false WHERE plugin_id = 'test.requests'`},
		"plugin removed":        {phase: "working", plugin: `DELETE FROM plugin_installations WHERE plugin_id = 'test.requests'`},
		"plugin not set up":     {phase: "working", plugin: `UPDATE request_system_settings SET ready = false`},
	} {
		t.Run(name, func(t *testing.T) {
			tx, err := pool.BeginTx(t.Context(), pgx.TxOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(t.Context()) //nolint:errcheck // nothing is kept
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := tx.Exec(t.Context(), query, args...); err != nil {
					t.Fatal(err)
				}
			}
			unique := uuid.NewString()
			requester := mediarequests.Follower{ProfileID: "requester-" + unique}
			other := mediarequests.Follower{ProfileID: "other-" + unique}
			if err := tx.QueryRow(t.Context(), `INSERT INTO users (username, email, password_hash, role) VALUES ($1, $2, 'x', 'user') RETURNING id`,
				"waiters-"+unique, unique+"@example.test").Scan(&requester.UserID); err != nil {
				t.Fatal(err)
			}
			other.UserID = requester.UserID
			for _, profile := range []mediarequests.Follower{requester, other} {
				exec(`INSERT INTO user_profiles (user_id, id, name) VALUES ($1, $2, $2)`, profile.UserID, profile.ProfileID)
			}
			active, tmdb, age := tc.active, tc.tmdb, tc.age
			if active == "" {
				active = plugin
			}
			if tmdb == "" {
				tmdb = "603"
			}
			if age == "" {
				age = "0"
			}
			exec(`INSERT INTO plugin_installations (plugin_id, version, install_path) VALUES ($1, '1.0.0', '/x')`, plugin)
			exec(`INSERT INTO request_system_settings (id, plugin_id, capability_id, ready) VALUES (true, $1, 'requests', true)
				ON CONFLICT (id) DO UPDATE SET plugin_id = $1, capability_id = 'requests', ready = true`, active)
			if tc.plugin != "" {
				exec(tc.plugin)
			}
			exec(`INSERT INTO request_system_records (id, plugin_id, capability_id, user_id, profile_id, media_type, external_ids, title_keys,
					name, year, seasons, permissions, approval, approved_permissions, phase, label, detail, reason, content, unique_keys, data, updated_at)
				VALUES ($1, $2, 'requests', $3, $4, 'movie', jsonb_build_object('tmdb', $5::text), ARRAY['movie:tmdb:' || $5::text],
					'Title', 1999, '{}', '{}', 'not_needed', '{}', $6, 'Label', '', '', '{}', '{}', '', now() - $7::interval)`,
				uuid.NewString(), plugin, requester.UserID, requester.ProfileID, tmdb, tc.phase, age)

			got, err := waiters.AwaitingFulfillment(t.Context(), tx, "movie", []int{title}, []mediarequests.Follower{requester, other})
			if err != nil {
				t.Fatal(err)
			}
			want := map[mediarequests.Follower]bool{}
			if tc.want {
				want[requester] = true
			}
			if !maps.Equal(got, want) {
				t.Fatalf("told by their request: %v, want %v", got, want)
			}
		})
	}
}
