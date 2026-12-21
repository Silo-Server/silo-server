package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/adminjob"
	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/notifications"
)

// newLibraryToggleFixture returns an enabled movie library, a handler that
// publishes to a test hub, and a drain of the catalog.library.changed reasons
// published so far, which also checks each toggle frame is admin-only.
func newLibraryToggleFixture(t *testing.T) (*pgxpool.Pool, int, *LibraryHandler, func() []string) {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	var folder int
	if err := pool.QueryRow(t.Context(), `INSERT INTO media_folders(name,type,enabled) VALUES('enabled toggle event','movies',true) RETURNING id`).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.WithoutCancel(t.Context()), `DELETE FROM media_folders WHERE id=$1`, folder)
	})

	hub := notifications.NewHub("api", &cache.NoopEventBus{})
	envelopes, unsubscribe := hub.EventsHub().Subscribe()
	t.Cleanup(unsubscribe)
	h := NewLibraryHandler(catalog.NewFolderRepository(pool), nil, nil, pool, nil)
	h.RealtimeHub = hub

	reasons := func() []string {
		var out []string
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
					Reason string `json:"reason"`
				}
				if err := json.Unmarshal(env.Data, &data); err != nil {
					t.Fatal(err)
				}
				out = append(out, data.Reason)
			default:
				return out
			}
		}
	}
	return pool, folder, h, reasons
}

// Turning a library on or off changes which items the admin catalog listing
// returns, so a catalog mirror needs a catalog.library.changed to re-list.
func TestLibraryEnabledTogglePublishesCatalogLibraryChangedDB(t *testing.T) {
	_, folder, h, reasons := newLibraryToggleFixture(t)
	for _, step := range []struct {
		enabled bool
		want    []string
	}{
		{false, []string{"library_disabled"}},
		{false, nil}, // unchanged: nothing to re-list
		{true, []string{"library_enabled"}},
	} {
		if _, err := h.UpdateLibrary(t.Context(), folder, 0, LibraryUpdateRequest{Enabled: new(step.enabled)}); err != nil {
			t.Fatal(err)
		}
		if got := reasons(); !slices.Equal(got, step.want) {
			t.Errorf("enabled=%v published %v, want %v", step.enabled, got, step.want)
		}
	}
}

// A disable that read the library as off, but commits after a concurrent
// enable, still changes what the listing returns and must publish.
func TestLibraryDisableAfterConcurrentEnablePublishesDB(t *testing.T) {
	pool, folder, h, reasons := newLibraryToggleFixture(t)
	if _, err := pool.Exec(t.Context(), `UPDATE media_folders SET enabled=false WHERE id=$1`, folder); err != nil {
		t.Fatal(err)
	}
	enable, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = enable.Rollback(context.WithoutCancel(t.Context())) }()
	if _, err := enable.Exec(t.Context(), `UPDATE media_folders SET enabled=true WHERE id=$1`, folder); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := h.UpdateLibrary(t.Context(), folder, 0, LibraryUpdateRequest{Enabled: new(false)})
		done <- err
	}()
	for {
		var waiting int
		if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND query ILIKE '%media_folders%'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("disable finished before the enable committed: %v", err)
		default:
		}
	}
	if err := enable.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := reasons(); !slices.Equal(got, []string{"library_disabled"}) {
		t.Errorf("disable committed after a concurrent enable published %v, want [library_disabled]", got)
	}
}

// Queuing a library deletion disables the library in its transaction, so
// administrator catalog mirrors need catalog.library.changed when the library
// was enabled (including after a concurrent enable), and nothing when it was
// already disabled or when a duplicate deletion conflicts.
func TestLibraryDeletePublishesCatalogLibraryChangedDB(t *testing.T) {
	pool, enabledFolder, h, reasons := newLibraryToggleFixture(t)
	h.JobRepo = adminjob.NewRepository(pool)

	var adminUserID, disabledFolder int
	if err := pool.QueryRow(t.Context(), `INSERT INTO users(username, role) VALUES($1, 'admin') RETURNING id`, fmt.Sprintf("lib-del-%d", time.Now().UnixNano())).Scan(&adminUserID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(t.Context(), `INSERT INTO media_folders(name,type,enabled) VALUES('delete disabled event','movies',false) RETURNING id`).Scan(&disabledFolder); err != nil {
		t.Fatal(err)
	}
	var createdJobIDs []string
	t.Cleanup(func() {
		bg := context.WithoutCancel(t.Context())
		for _, jobID := range createdJobIDs {
			_, _ = pool.Exec(bg, `DELETE FROM admin_jobs WHERE id=$1`, jobID)
		}
		_, _ = pool.Exec(bg, `DELETE FROM media_folders WHERE id=$1`, disabledFolder)
		_, _ = pool.Exec(bg, `DELETE FROM users WHERE id=$1`, adminUserID)
	})

	job, err := h.DeleteLibrary(t.Context(), enabledFolder, adminUserID)
	if err != nil {
		t.Fatal(err)
	}
	createdJobIDs = append(createdJobIDs, job.ID)
	if got := reasons(); !slices.Equal(got, []string{"library_disabled"}) {
		t.Errorf("deleting enabled library published %v, want [library_disabled]", got)
	}

	// A duplicate deletion hits 409 conflict and must not publish again.
	if _, err := h.DeleteLibrary(t.Context(), enabledFolder, adminUserID); err == nil {
		t.Fatal("duplicate deletion succeeded, want conflict error")
	}
	if got := reasons(); len(got) != 0 {
		t.Errorf("conflicting deletion published %v, want none", got)
	}

	// Deleting an already-disabled library does not change enabled.
	disabledJob, err := h.DeleteLibrary(t.Context(), disabledFolder, adminUserID)
	if err != nil {
		t.Fatal(err)
	}
	createdJobIDs = append(createdJobIDs, disabledJob.ID)
	if got := reasons(); len(got) != 0 {
		t.Errorf("deleting already-disabled library published %v, want none", got)
	}

	assertDeleteAfterConcurrentEnable(t, pool, h, adminUserID, reasons)
	assertDeletePublishesAfterCancel(t, pool, adminUserID)
}

func assertDeleteAfterConcurrentEnable(t *testing.T, pool *pgxpool.Pool, h *LibraryHandler, adminUserID int, reasons func() []string) {
	t.Helper()
	var concurrentFolder int
	if err := pool.QueryRow(t.Context(), `INSERT INTO media_folders(name,type,enabled) VALUES('delete concurrent event','movies',false) RETURNING id`).Scan(&concurrentFolder); err != nil {
		t.Fatal(err)
	}
	var jobID string
	t.Cleanup(func() {
		bg := context.WithoutCancel(t.Context())
		if jobID != "" {
			_, _ = pool.Exec(bg, `DELETE FROM admin_jobs WHERE id=$1`, jobID)
		}
		_, _ = pool.Exec(bg, `DELETE FROM media_folders WHERE id=$1`, concurrentFolder)
	})

	// A deletion that read enabled=false before a concurrent enable commits
	// still disables the library and must publish.
	enable, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = enable.Rollback(context.WithoutCancel(t.Context())) }()
	if _, err := enable.Exec(t.Context(), `UPDATE media_folders SET enabled=true WHERE id=$1`, concurrentFolder); err != nil {
		t.Fatal(err)
	}
	type deleteRes struct {
		id  string
		err error
	}
	done := make(chan deleteRes, 1)
	go func() {
		j, delErr := h.DeleteLibrary(t.Context(), concurrentFolder, adminUserID)
		var id string
		if j != nil {
			id = j.ID
		}
		done <- deleteRes{id: id, err: delErr}
	}()
	for {
		var waiting int
		if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND query ILIKE '%media_folders%'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		select {
		case res := <-done:
			jobID = res.id
			t.Fatalf("delete finished before concurrent enable committed: %v", res.err)
		default:
		}
	}
	if err := enable.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	res := <-done
	jobID = res.id
	if res.err != nil {
		t.Fatal(res.err)
	}
	if got := reasons(); !slices.Equal(got, []string{"library_disabled"}) {
		t.Errorf("delete committed after concurrent enable published %v, want [library_disabled]", got)
	}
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

type cancelAfterScanCancelQueue struct {
	libraryScanQueuer
	bus               *ctxCheckingEventBus
	cancel            context.CancelFunc
	publishedBeforeMe int
}

func (q *cancelAfterScanCancelQueue) CancelAcceptedByLibrary(_ context.Context, _ int) (int, error) {
	q.bus.mu.Lock()
	q.publishedBeforeMe = len(q.bus.events)
	q.bus.mu.Unlock()
	q.cancel()
	return 0, nil
}

func assertDeletePublishesAfterCancel(t *testing.T, pool *pgxpool.Pool, adminUserID int) {
	t.Helper()
	var folderID int
	if err := pool.QueryRow(t.Context(), `INSERT INTO media_folders(name,type,enabled) VALUES('delete canceled event','movies',true) RETURNING id`).Scan(&folderID); err != nil {
		t.Fatal(err)
	}
	var jobID string
	t.Cleanup(func() {
		bg := context.WithoutCancel(t.Context())
		if jobID != "" {
			_, _ = pool.Exec(bg, `DELETE FROM admin_jobs WHERE id=$1`, jobID)
		}
		_, _ = pool.Exec(bg, `DELETE FROM media_folders WHERE id=$1`, folderID)
	})

	reqCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	bus := &ctxCheckingEventBus{}
	hub := notifications.NewHub("api", bus)
	scanQueue := &cancelAfterScanCancelQueue{bus: bus, cancel: cancel}
	h := NewLibraryHandler(catalog.NewFolderRepository(pool), nil, nil, pool, nil)
	h.RealtimeHub = hub
	h.JobRepo = adminjob.NewRepository(pool)
	h.ScanQueue = scanQueue

	job, err := h.DeleteLibrary(reqCtx, folderID, adminUserID)
	if err != nil {
		t.Fatal(err)
	}
	jobID = job.ID
	if reqCtx.Err() == nil {
		t.Fatal("expected request context to be canceled during post-commit scan cancellation")
	}
	if scanQueue.publishedBeforeMe != 0 {
		t.Errorf("published %d events before scan cancellation, want 0", scanQueue.publishedBeforeMe)
	}

	var published []string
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
		var data struct {
			Reason string `json:"reason"`
		}
		if err := json.Unmarshal(env.Data, &data); err != nil {
			t.Fatal(err)
		}
		published = append(published, data.Reason)
	}
	if !slices.Equal(published, []string{"library_disabled"}) {
		t.Errorf("bus published %v after post-commit cancellation, want [library_disabled]", published)
	}
}
