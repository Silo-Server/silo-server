package autoscan

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/secret"
)

// newRepositoryDBTest connects to SILO_TEST_DATABASE_URL and returns a
// repository over it. It skips when the URL is unset or the database lacks
// requiredTable, so an unmigrated local database skips instead of failing.
func newRepositoryDBTest(t *testing.T, requiredTable string) (context.Context, *Repository) {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	var tableName *string
	if err := pool.QueryRow(ctx, `SELECT to_regclass('public.' || $1)::text`, requiredTable).Scan(&tableName); err != nil {
		t.Fatalf("check %s table: %v", requiredTable, err)
	}
	if tableName == nil || *tableName == "" {
		t.Skipf("test database has no %s table; apply migrations first", requiredTable)
	}

	cipher, err := secret.New([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatalf("new cipher: %v", err)
	}
	return ctx, NewRepository(pool, cipher)
}

// newSourceMarkerDBTest connects to SILO_TEST_DATABASE_URL (skipping when unset)
// and returns a repository, two connections, and a poll source bound to the
// first one with a stored marker.
func newSourceMarkerDBTest(t *testing.T) (context.Context, *Repository, Source, Connection) {
	t.Helper()
	ctx, repo := newRepositoryDBTest(t, "autoscan_sources")

	sonarr, err := repo.CreateConnection(ctx, Connection{Name: "marker-test-sonarr", Kind: "sonarr", BaseURL: "http://sonarr.invalid", APIKeyRef: "k1"})
	if err != nil {
		t.Fatalf("create sonarr connection: %v", err)
	}
	radarr, err := repo.CreateConnection(ctx, Connection{Name: "marker-test-radarr", Kind: "radarr", BaseURL: "http://radarr.invalid", APIKeyRef: "k2"})
	if err != nil {
		t.Fatalf("create radarr connection: %v", err)
	}

	interval := 300
	src, err := repo.CreateSource(ctx, Source{
		PluginID:            "silo.autoscan.arr",
		CapabilityID:        "arr",
		ConnectionID:        &sonarr.ID,
		Enabled:             true,
		DeliveryMode:        DeliveryModePoll,
		PollIntervalSeconds: &interval,
		PathRewrites:        []PathRewrite{{From: "/tv", To: "/mnt/tv"}},
		SourceConfig:        map[string]string{"scope": "all"},
		Label:               "Sonarr",
	})
	if err != nil {
		t.Fatalf("create source: %v", err)
	}
	// Cleanups run last-in first-out: the source goes before the connections
	// it references (ON DELETE RESTRICT).
	t.Cleanup(func() {
		_ = repo.DeleteConnection(ctx, sonarr.ID)
		_ = repo.DeleteConnection(ctx, radarr.ID)
	})
	t.Cleanup(func() { _ = repo.DeleteSource(ctx, src.ID) })

	if !advanceFrom(ctx, t, repo, pollSnapshot(ctx, t, repo, src), "2026-10-04T16:46:02Z|44") {
		t.Fatal("seed marker advance was skipped")
	}
	src, err = repo.GetSource(ctx, src.ID)
	if err != nil {
		t.Fatalf("get source: %v", err)
	}
	if src.Marker == nil {
		t.Fatal("expected a stored marker before the update")
	}
	return ctx, repo, src, radarr
}

// A marker is a continuation token into one upstream. Updates that change
// which upstream (or which slice of it) the plugin reads must drop it, so the
// next poll starts from now instead of replaying or skipping history.
func TestUpdateSourceMarkerReset(t *testing.T) {
	for name, tc := range map[string]struct {
		edit      func(s *Source, other Connection)
		wantReset bool
	}{
		"connection switch clears marker": {
			edit:      func(s *Source, other Connection) { s.ConnectionID = &other.ID },
			wantReset: true,
		},
		"source config change clears marker": {
			edit:      func(s *Source, _ Connection) { s.SourceConfig = map[string]string{"scope": "movies"} },
			wantReset: true,
		},
		"label change keeps marker": {
			edit: func(s *Source, _ Connection) { s.Label = "Renamed" },
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, repo, src, other := newSourceMarkerDBTest(t)
			before := *src.Marker

			edited := src
			tc.edit(&edited, other)
			updated, err := repo.UpdateSource(ctx, edited)
			if err != nil {
				t.Fatalf("update source: %v", err)
			}

			if tc.wantReset {
				// The source polls at the next cycle instead of waiting out
				// its interval from a run that read the old upstream.
				if updated.Marker != nil || updated.LastRunAt != nil {
					t.Fatalf("marker = %v, last run = %v, want both cleared", updated.Marker, updated.LastRunAt)
				}
				return
			}
			if updated.Marker == nil || *updated.Marker != before {
				t.Fatalf("marker = %v, want %q kept", updated.Marker, before)
			}
			if updated.LastRunAt == nil || !updated.LastRunAt.Equal(*src.LastRunAt) {
				t.Fatalf("last run = %v, want %v kept", updated.LastRunAt, src.LastRunAt)
			}
		})
	}
}

// createMarkedSource adds a poll source bound to connectionID with a stored
// marker, removed again when the test ends.
func createMarkedSource(ctx context.Context, t *testing.T, repo *Repository, connectionID, marker string) Source {
	t.Helper()
	src, err := repo.CreateSource(ctx, Source{
		PluginID:     "silo.autoscan.arr",
		CapabilityID: "arr",
		ConnectionID: &connectionID,
		Enabled:      true,
		DeliveryMode: DeliveryModePoll,
	})
	if err != nil {
		t.Fatalf("create source: %v", err)
	}
	t.Cleanup(func() { _ = repo.DeleteSource(ctx, src.ID) })
	if !advanceFrom(ctx, t, repo, pollSnapshot(ctx, t, repo, src), marker) {
		t.Fatal("seed marker advance was skipped")
	}
	return src
}

// pollSnapshot is the state a poll reads before calling the plugin: the
// source row and, when bound, its connection row.
func pollSnapshot(ctx context.Context, t *testing.T, repo *Repository, src Source) MarkerAdvance {
	t.Helper()
	src, err := repo.GetSource(ctx, src.ID)
	if err != nil {
		t.Fatalf("get source: %v", err)
	}
	adv := MarkerAdvance{Source: src}
	if src.ConnectionID != nil {
		conn, err := repo.GetConnection(ctx, *src.ConnectionID)
		if err != nil {
			t.Fatalf("get connection: %v", err)
		}
		adv.Connection = &conn
	}
	return adv
}

// advanceFrom finishes a poll that read snap, reporting whether the marker
// was stored.
func advanceFrom(ctx context.Context, t *testing.T, repo *Repository, snap MarkerAdvance, next string) bool {
	t.Helper()
	snap.NextMarker = next
	advanced, err := repo.AdvanceMarker(ctx, snap)
	if err != nil {
		t.Fatalf("advance marker: %v", err)
	}
	return advanced
}

// Repointing a connection changes the upstream behind every source bound to
// it, so their markers must restart just as if each source had switched
// connections. Credential, name or kind edits leave the upstream alone.
func TestUpdateConnectionMarkerReset(t *testing.T) {
	for name, tc := range map[string]struct {
		edit      func(c *Connection)
		wantReset bool
	}{
		"base url change clears bound markers": {
			edit:      func(c *Connection) { c.BaseURL = "http://sonarr-4k.invalid" },
			wantReset: true,
		},
		"api key change keeps bound markers": {
			edit: func(c *Connection) { c.APIKeyRef = "rotated-key" },
		},
		"trailing slash keeps bound markers": {
			edit: func(c *Connection) { c.BaseURL = "http://sonarr.invalid/" },
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, repo, bound, other := newSourceMarkerDBTest(t)
			alsoBound := createMarkedSource(ctx, t, repo, *bound.ConnectionID, "2026-10-04T17:00:00Z|7")
			unrelated := createMarkedSource(ctx, t, repo, other.ID, "2026-10-04T18:00:00Z|9")
			// A source whose first poll failed has a run time but no marker.
			failedFirst, err := repo.CreateSource(ctx, Source{
				PluginID: "silo.autoscan.arr", CapabilityID: "arr", ConnectionID: bound.ConnectionID,
				Enabled: true, DeliveryMode: DeliveryModePoll,
			})
			if err != nil {
				t.Fatalf("create source: %v", err)
			}
			t.Cleanup(func() { _ = repo.DeleteSource(ctx, failedFirst.ID) })
			recorded, err := repo.RecordError(ctx, PollFailure{Source: failedFirst, Message: "connection refused"})
			if err != nil || !recorded {
				t.Fatalf("record error = %v, %v; want true, nil", recorded, err)
			}

			conn, err := repo.GetConnection(ctx, *bound.ConnectionID)
			if err != nil {
				t.Fatalf("get connection: %v", err)
			}
			tc.edit(&conn)
			if _, err := repo.UpdateConnection(ctx, conn); err != nil {
				t.Fatalf("update connection: %v", err)
			}

			for _, id := range []string{bound.ID, alsoBound.ID} {
				got, err := repo.GetSource(ctx, id)
				if err != nil {
					t.Fatalf("get source: %v", err)
				}
				if tc.wantReset && (got.Marker != nil || got.LastRunAt != nil) {
					t.Fatalf("bound source %s marker = %v, last run = %v, want both cleared", id, got.Marker, got.LastRunAt)
				}
				if !tc.wantReset && (got.Marker == nil || got.LastRunAt == nil) {
					t.Fatalf("bound source %s marker = %v, last run = %v, want both kept", id, got.Marker, got.LastRunAt)
				}
			}
			retry, err := repo.GetSource(ctx, failedFirst.ID)
			if err != nil {
				t.Fatalf("get source: %v", err)
			}
			if (retry.LastRunAt == nil) != tc.wantReset {
				t.Fatalf("source with a failed first poll: last run = %v, want cleared %v", retry.LastRunAt, tc.wantReset)
			}
			got, err := repo.GetSource(ctx, unrelated.ID)
			if err != nil {
				t.Fatalf("get unrelated source: %v", err)
			}
			if got.Marker == nil || *got.Marker != "2026-10-04T18:00:00Z|9" {
				t.Fatalf("unrelated source marker = %v, want untouched", got.Marker)
			}
		})
	}
}

// Linking a manual connection must retire its old key. Unlinking must never
// send that key to the newly entered server, even on older rows that kept it.
func TestConnectionCredentialChangesDB(t *testing.T) {
	ctx, repo := newRepositoryDBTest(t, "autoscan_connections")
	server := uuid.NewString()
	if _, err := repo.pool.Exec(ctx, `INSERT INTO request_integrations (id, capability_id) VALUES ($1, 'requests')`, server); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = repo.pool.Exec(ctx, `DELETE FROM request_integrations WHERE id = $1`, server) })

	c, err := repo.CreateConnection(ctx, Connection{Name: "Movies", Kind: "radarr", BaseURL: "https://old.invalid", APIKeyRef: "original"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.DeleteConnection(ctx, c.ID) })

	c.RequestIntegrationID, c.BaseURL, c.APIKeyRef = &server, "", ""
	linked, err := repo.UpdateConnection(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if linked.APIKeyRef != "" {
		t.Error("linking kept the manual key")
	}

	// Simulate a link saved before manual keys were cleared on update.
	if _, err := repo.pool.Exec(ctx, `UPDATE autoscan_connections SET api_key_ref = 'retired' WHERE id = $1`, c.ID); err != nil {
		t.Fatal(err)
	}
	c.RequestIntegrationID, c.BaseURL = nil, "https://new.invalid"
	if _, err := repo.UpdateConnection(ctx, c); !errors.Is(err, ErrUnlinkNeedsAPIKey) {
		t.Fatalf("detach without a replacement key: got %v, want validation failure", err)
	}
	// Deleting the Requests server also removes the foreign key. There is
	// still no manual URL to which the old key could belong.
	if _, err := repo.pool.Exec(ctx, `DELETE FROM request_integrations WHERE id = $1`, server); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.UpdateConnection(ctx, c); !errors.Is(err, ErrUnlinkNeedsAPIKey) {
		t.Fatalf("replace deleted server without a key: got %v, want validation failure", err)
	}

	c.APIKeyRef = "replacement"
	if _, err := repo.UpdateConnection(ctx, c); err != nil {
		t.Fatal(err)
	}
	c.Name, c.APIKeyRef = "Renamed", ""
	renamed, err := repo.UpdateConnection(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if renamed.APIKeyRef != "replacement" || renamed.RequestIntegrationID != nil {
		t.Fatal("rename did not preserve the replacement credentials")
	}
}
