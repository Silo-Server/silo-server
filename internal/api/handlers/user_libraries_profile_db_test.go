package handlers

import (
	"context"
	"maps"
	"os"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
)

// ListProfileLibraries leaves out the libraries a profile hid for a
// restricted and an unrestricted scope alike, and lists them, marked, only
// when asked.
func TestListProfileLibrariesAppliesHiddenLibrariesDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	ids := make([]int, 3)
	for i, name := range []string{"profile libraries shown", "profile libraries hidden", "profile libraries other"} {
		if err := pool.QueryRow(t.Context(), `INSERT INTO media_folders(name,type) VALUES($1,'movies') RETURNING id`, name).Scan(&ids[i]); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.WithoutCancel(t.Context()), `DELETE FROM media_folders WHERE id = ANY($1)`, ids)
	})
	shown, hidden, other := ids[0], ids[1], ids[2]
	h := NewLibraryHandler(catalog.NewFolderRepository(pool), nil, nil, pool, nil)

	// As the resolver fills them: a restricted scope moves hidden libraries
	// out of AllowedLibraryIDs into HiddenLibraryIDs, an unrestricted one
	// names them in DisabledLibraryIDs.
	restricted := access.Scope{LibrariesRestricted: true, AllowedLibraryIDs: []int{shown}, HiddenLibraryIDs: []int{hidden}}
	unrestricted := access.Scope{DisabledLibraryIDs: []int{hidden}}
	for _, c := range []struct {
		name          string
		scope         access.Scope
		includeHidden bool
		want          map[int]bool // seeded library id -> hidden_by_profile
	}{
		{"restricted", restricted, false, map[int]bool{shown: false}},
		{"restricted with hidden", restricted, true, map[int]bool{shown: false, hidden: true}},
		{"unrestricted", unrestricted, false, map[int]bool{shown: false, other: false}},
		{"unrestricted with hidden", unrestricted, true, map[int]bool{shown: false, hidden: true, other: false}},
	} {
		views, err := h.ListProfileLibraries(t.Context(), c.scope, c.includeHidden)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		got := map[int]bool{}
		for _, v := range views {
			if slices.Contains(ids, v.ID) {
				got[v.ID] = v.HiddenByProfile
			}
		}
		if !maps.Equal(got, c.want) {
			t.Errorf("%s: libraries = %v, want %v", c.name, got, c.want)
		}
	}
}
