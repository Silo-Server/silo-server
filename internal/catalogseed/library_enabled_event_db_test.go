package catalogseed

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/notifications"
)

type libraryEnabledEvent struct {
	LibraryID int
	Reason    string
}

func insertSeedTestLibrary(t *testing.T, pool *pgxpool.Pool, name string, enabled bool, paths ...string) int {
	t.Helper()
	var id int
	if err := pool.QueryRow(t.Context(), `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, $2) RETURNING id`, name, enabled).Scan(&id); err != nil {
		t.Fatal(err)
	}
	for _, p := range paths {
		if _, err := pool.Exec(t.Context(), `INSERT INTO media_folder_paths (media_folder_id, path) VALUES ($1, $2)`, id, p); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

func drainLibraryEnabledEvents(t *testing.T, envelopes <-chan events.Envelope) []libraryEnabledEvent {
	t.Helper()
	var out []libraryEnabledEvent
	for {
		select {
		case env := <-envelopes:
			if env.Event != string(notifications.TypeCatalogLibraryChanged) && env.Event != string(notifications.TypeLibraryChanged) {
				continue
			}
			if !env.AdminOnly {
				t.Errorf("%s reached non-administrators", env.Event)
			}
			if env.Event == string(notifications.TypeLibraryChanged) {
				continue
			}
			var data struct {
				LibraryID              string `json:"library_id"`
				Reason                 string `json:"reason"`
				New                    int    `json:"new"`
				Updated                int    `json:"updated"`
				Missing                int    `json:"missing"`
				MatchedFiles           int    `json:"matched_files"`
				RetriedItems           int    `json:"retried_items"`
				StillUnmatchedWarnings int    `json:"still_unmatched_warnings"`
			}
			if err := json.Unmarshal(env.Data, &data); err != nil {
				t.Fatal(err)
			}
			if data.New != 0 || data.Updated != 0 || data.Missing != 0 || data.MatchedFiles != 0 || data.RetriedItems != 0 || data.StillUnmatchedWarnings != 0 {
				t.Errorf("catalog.library.changed counts = %+v, want all zero", data)
			}
			libID, err := strconv.Atoi(data.LibraryID)
			if err != nil {
				t.Fatalf("parse library_id %q: %v", data.LibraryID, err)
			}
			out = append(out, libraryEnabledEvent{LibraryID: libID, Reason: data.Reason})
		default:
			return out
		}
	}
}

func encodeLibraryBundle(t *testing.T, libraries []LibraryRecord) []byte {
	t.Helper()
	data, err := encodeBundle(Bundle{
		Manifest:  Manifest{FormatVersion: CurrentBundleVersion},
		Libraries: libraries,
	})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func assertOverwriteAfterConcurrentEnable(t *testing.T, pool *pgxpool.Pool, service *Service, libID int, libDir string, envelopes <-chan events.Envelope) {
	t.Helper()
	ctx := t.Context()
	enable, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = enable.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := enable.Exec(ctx, `UPDATE media_folders SET enabled = true WHERE id = $1`, libID); err != nil {
		t.Fatal(err)
	}
	data := encodeLibraryBundle(t, []LibraryRecord{
		{ExportedID: 1, Type: "movies", Name: "off-concurrent", Enabled: false, Paths: []string{libDir}},
	})
	done := make(chan error, 1)
	go func() {
		_, importErr := service.Import(ctx, data, ImportOptions{ConflictMode: ConflictModeOverwrite})
		done <- importErr
	}()
	for {
		var waiting int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND query ILIKE '%media_folders%'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		select {
		case importErr := <-done:
			t.Fatalf("overwrite import finished before concurrent enable committed: %v", importErr)
		default:
		}
	}
	if err := enable.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	want := []libraryEnabledEvent{{LibraryID: libID, Reason: "library_disabled"}}
	if got := drainLibraryEnabledEvents(t, envelopes); !slices.Equal(got, want) {
		t.Errorf("overwrite import after concurrent enable published %+v, want %+v", got, want)
	}
}

func TestOverwriteImportPublishesLibraryEnabledChangesDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	dirOff, dirOn, dirUnchangedA, dirUnchangedB, dirNew := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	suffix := time.Now().UnixNano()
	libOff := insertSeedTestLibrary(t, pool, fmt.Sprintf("seed-off-%d", suffix), true, dirOff)
	libOn := insertSeedTestLibrary(t, pool, fmt.Sprintf("seed-on-%d", suffix), false, dirOn)
	libUnchanged := insertSeedTestLibrary(t, pool, fmt.Sprintf("seed-unchanged-%d", suffix), true, dirUnchangedA, dirUnchangedB)
	t.Cleanup(func() {
		bg := context.WithoutCancel(ctx)
		_, _ = pool.Exec(bg, `DELETE FROM media_folders WHERE id IN (
			SELECT media_folder_id FROM media_folder_paths WHERE path = $1
		)`, dirNew)
		_, _ = pool.Exec(bg, `DELETE FROM media_folders WHERE id = ANY($1)`, []int{libOff, libOn, libUnchanged})
	})

	hub := notifications.NewHub("api", &cache.NoopEventBus{})
	envelopes, unsubscribe := hub.EventsHub().Subscribe()
	t.Cleanup(unsubscribe)
	service := NewService(pool, nil, nil).WithRealtimeHub(hub)

	// ConflictModeSkipExisting leaves matched libraries untouched and publishes nothing.
	skipData := encodeLibraryBundle(t, []LibraryRecord{
		{ExportedID: 1, Type: "movies", Name: "off-skip", Enabled: false, Paths: []string{dirOff}},
	})
	if _, err := service.Import(ctx, skipData, ImportOptions{ConflictMode: ConflictModeSkipExisting}); err != nil {
		t.Fatal(err)
	}
	if got := drainLibraryEnabledEvents(t, envelopes); len(got) != 0 {
		t.Errorf("skip_existing import published %+v, want none", got)
	}

	// ConflictModeOverwrite publishes once per existing library whose net enabled
	// state changed, ignores a library mapped twice whose net state is unchanged,
	// and ignores a library created within the same import transaction.
	overwriteData := encodeLibraryBundle(t, []LibraryRecord{
		{ExportedID: 1, Type: "movies", Name: "off", Enabled: false, Paths: []string{dirOff}},
		{ExportedID: 2, Type: "movies", Name: "on", Enabled: true, Paths: []string{dirOn}},
		{ExportedID: 3, Type: "movies", Name: "unchanged-1", Enabled: false, Paths: []string{dirUnchangedA}},
		{ExportedID: 4, Type: "movies", Name: "unchanged-2", Enabled: true, Paths: []string{dirUnchangedB}},
		{ExportedID: 5, Type: "movies", Name: "new-1", Enabled: true, Paths: []string{dirNew}},
		{ExportedID: 6, Type: "movies", Name: "new-2", Enabled: false, Paths: []string{dirNew}},
	})
	if _, err := service.Import(ctx, overwriteData, ImportOptions{ConflictMode: ConflictModeOverwrite}); err != nil {
		t.Fatal(err)
	}
	want := []libraryEnabledEvent{
		{LibraryID: libOff, Reason: "library_disabled"},
		{LibraryID: libOn, Reason: "library_enabled"},
	}
	if got := drainLibraryEnabledEvents(t, envelopes); !slices.Equal(got, want) {
		t.Errorf("overwrite import published %+v, want %+v", got, want)
	}

	// A rolled-back overwrite import must not publish events.
	rollbackData := encodeLibraryBundle(t, []LibraryRecord{
		{ExportedID: 1, Type: "movies", Name: "off-reenable", Enabled: true, Paths: []string{dirOff}},
		{ExportedID: 2, Type: "movies", Name: "ambiguous", Enabled: false, Paths: []string{dirOff, dirOn}},
	})
	if _, err := service.Import(ctx, rollbackData, ImportOptions{ConflictMode: ConflictModeOverwrite}); err == nil {
		t.Fatal("ambiguous overwrite import succeeded, want error")
	}
	if got := drainLibraryEnabledEvents(t, envelopes); len(got) != 0 {
		t.Errorf("rolled-back overwrite import published %+v, want none", got)
	}

	assertOverwriteAfterConcurrentEnable(t, pool, service, libOff, dirOff, envelopes)
	assertOverwritePublishesAfterCancel(t, pool)
}

type ctxCheckingEventBus struct {
	mu          sync.Mutex
	events      []cache.Event
	hadDeadline []bool
}

func (b *ctxCheckingEventBus) Publish(ctx context.Context, _ string, event cache.Event) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, ok := ctx.Deadline()
	b.mu.Lock()
	b.events = append(b.events, event)
	b.hadDeadline = append(b.hadDeadline, ok)
	b.mu.Unlock()
	return nil
}

func (b *ctxCheckingEventBus) Subscribe(context.Context, string, cache.EventHandler) error {
	return nil
}

func (b *ctxCheckingEventBus) Close() error { return nil }

func assertOverwritePublishesAfterCancel(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	dirExisting, dirTrigger := t.TempDir(), t.TempDir()
	libID := insertSeedTestLibrary(t, pool, fmt.Sprintf("seed-cancel-%d", time.Now().UnixNano()), true, dirExisting)
	t.Cleanup(func() {
		bg := context.WithoutCancel(t.Context())
		_, _ = pool.Exec(bg, `DELETE FROM media_folders WHERE id IN (
			SELECT media_folder_id FROM media_folder_paths WHERE path = $1
		)`, dirTrigger)
		_, _ = pool.Exec(bg, `DELETE FROM media_folders WHERE id = $1`, libID)
	})

	reqCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	bus := &ctxCheckingEventBus{}
	hub := notifications.NewHub("api", bus)
	service := NewService(pool, nil, nil).
		WithRealtimeHub(hub).
		WithLibraryCreated(func(context.Context, int, string, string) error {
			cancel()
			return nil
		})

	data := encodeLibraryBundle(t, []LibraryRecord{
		{ExportedID: 1, Type: "movies", Name: "cancel-off", Enabled: false, Paths: []string{dirExisting}},
		{ExportedID: 2, Type: "movies", Name: "cancel-trigger", Enabled: true, Paths: []string{dirTrigger}},
	})
	if _, err := service.Import(reqCtx, data, ImportOptions{ConflictMode: ConflictModeOverwrite}); err != nil {
		t.Fatal(err)
	}
	if reqCtx.Err() == nil {
		t.Fatal("expected import context to be canceled after commit")
	}

	var published []libraryEnabledEvent
	bus.mu.Lock()
	defer bus.mu.Unlock()
	if len(bus.events) == 0 {
		t.Fatal("event bus received no events after post-commit cancellation")
	}
	for i, raw := range bus.events {
		if !bus.hadDeadline[i] {
			t.Errorf("event bus publish %d had no deadline", i)
		}
		var env events.Envelope
		if err := json.Unmarshal([]byte(raw.Payload), &env); err != nil {
			t.Fatal(err)
		}
		if env.Event != string(notifications.TypeCatalogLibraryChanged) {
			continue
		}
		if !env.AdminOnly {
			t.Errorf("%s reached non-administrators", env.Event)
		}
		var payload struct {
			LibraryID string `json:"library_id"`
			Reason    string `json:"reason"`
		}
		if err := json.Unmarshal(env.Data, &payload); err != nil {
			t.Fatal(err)
		}
		gotID, err := strconv.Atoi(payload.LibraryID)
		if err != nil {
			t.Fatalf("parse library_id %q: %v", payload.LibraryID, err)
		}
		published = append(published, libraryEnabledEvent{LibraryID: gotID, Reason: payload.Reason})
	}
	want := []libraryEnabledEvent{{LibraryID: libID, Reason: "library_disabled"}}
	if !slices.Equal(published, want) {
		t.Errorf("bus published %+v after post-commit cancellation, want %+v", published, want)
	}
}
