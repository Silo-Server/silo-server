package apiv2

import (
	"context"
	"net/http"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
)

// These tests drive the real v1 seams (handlers.SectionHandler and
// handlers.LibraryCollectionHandler) through the v2 router, so they prove the
// authorization both listeners share rather than a fake's answer.

// scopedViewerDeps wires the real seams behind a viewer whose access policy the
// test controls.
func scopedViewerDeps(t *testing.T, policy *access.Scope, sectionsSvc LibrarySectionService, collectionsSvc LibraryCollectionService) Dependencies {
	t.Helper()
	deps, _ := libraryDeps(t)
	deps.ViewerAccess = apimw.NewViewerAccessMiddleware(policyResolver{scope: policy})
	deps.LibrarySections = sectionsSvc
	deps.LibraryCollections = collectionsSvc
	return deps
}

// TestLibraryViewsRefuseLibraryOutsideViewerScope: a profile whose library
// allowlist excludes the library gets not_found from every profile-scoped
// library read before any repository is consulted, so the seams are built on
// nil repositories here and would panic if the check were skipped.
func TestLibraryViewsRefuseLibraryOutsideViewerScope(t *testing.T) {
	policy := &access.Scope{AllowedLibraryIDs: []int{2}, LibrariesRestricted: true}
	h := newTestHandler(t, scopedViewerDeps(t, policy, handlers.NewSectionHandler(nil, nil), handlers.NewLibraryCollectionHandler(nil, nil, nil, nil)))
	for _, path := range []string{
		"/api/v2/library/1/layout",
		"/api/v2/library/1/sections",
		"/api/v2/library/1/sections/continue_watching/items",
	} {
		requireProblem(t, do(t, h, http.MethodGet, path, "", viewerHeaders()), TypeNotFound)
	}
}

func viewerAccessTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)
	var table *string
	if err := pool.QueryRow(context.Background(), `SELECT to_regclass('public.library_collection_items')::text`).Scan(&table); err != nil {
		t.Fatalf("check schema: %v", err)
	}
	if table == nil || *table == "" {
		t.Skip("test database has not applied the base schema")
	}
	return pool
}

func mustExec(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("exec (%s): %v", sql, err)
	}
}

func seedLibrary(t *testing.T, pool *pgxpool.Pool, name string) int {
	t.Helper()
	return seedLibraryEnabled(t, pool, name, true)
}

func seedLibraryEnabled(t *testing.T, pool *pgxpool.Pool, name string, enabled bool) int {
	t.Helper()
	var id int
	if err := pool.QueryRow(context.Background(), `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, $2) RETURNING id`, name, enabled).Scan(&id); err != nil {
		t.Fatalf("seed folder: %v", err)
	}
	t.Cleanup(func() { mustExec(t, pool, `DELETE FROM media_folders WHERE id = $1`, id) })
	return id
}
