package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/sections"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/storetest"
)

// TestSaveAccountProfileOverridesCountsEverySectionOnThePage is the set of
// admin sections an administrator's scoped save for another account's profile
// counts for the collision refusal: every section on the page, because the
// admin editor lists them all. The admin section on the page is limited to
// library B, and each case hides B from one party: the account, the profile's
// own library limit, or the administrator. It catches a save that counts only
// the sections one of them may see, which would drop the profile-built row
// sharing the section's id instead of refusing the save. It needs a database:
// the account's policy is read through the concrete user repository.
func TestSaveAccountProfileOverridesCountsEverySectionOnThePage(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := time.Now().UnixNano()
	libA := insertTestLibrary(t, pool, fmt.Sprintf("collision-a-%d", suffix))
	libB := insertTestLibrary(t, pool, fmt.Sprintf("collision-b-%d", suffix))
	page := &stubSectionScopeLister{all: []*sections.PageSection{{
		ID: "s-lib-b", Scope: "home", SectionType: sections.SectionRecentlyAdded, Title: "Library B",
		Config: json.RawMessage(fmt.Sprintf(`{"library_ids":[%d]}`, libB)), Enabled: true,
	}}}

	tests := []struct {
		name        string
		accountLibs []int
		profileLibs []int
		adminLibs   []int
	}{
		{name: "the account may not see the section", accountLibs: []int{libA}, adminLibs: []int{libB}},
		{name: "the profile's limit hides the section", accountLibs: []int{libA, libB}, profileLibs: []int{libA}, adminLibs: []int{libB}},
		{name: "the administrator may not see the section", accountLibs: []int{libB}, adminLibs: []int{libA}},
	}
	for i, tc := range tests {
		// The user store is named by position: a subtest's own name holds spaces and
		// slashes, which the in-memory database name cannot. p-main is the primary
		// profile, which never has a library limit of its own.
		store := newAccountProfileStore(t, strconv.Itoa(i), "p-main", "p-kid")
		userName := fmt.Sprintf("collision-%d-%d", suffix, i)
		t.Run(tc.name, func(t *testing.T) {
			userID := insertTestUser(t, pool, userName, tc.accountLibs)
			if tc.profileLibs != nil {
				limited, libs := true, tc.profileLibs
				if err := store.UpdateProfile(t.Context(), "p-kid", userstore.UpdateProfileInput{LibraryRestrictionsEnabled: &limited, AllowedLibraryIDs: &libs}); err != nil {
					t.Fatalf("limit profile: %v", err)
				}
			}
			built := []userstore.SectionOverride{{ID: "s-lib-b", IsUserAdded: true, UserSectionType: "recently_added", UserTitle: "Built"}}
			if err := storetest.SaveSectionOverrides(t.Context(), store, "p-kid", "home", "", nil, built); err != nil {
				t.Fatalf("seed built row: %v", err)
			}
			h := &SectionHandler{StoreProvider: accountStores{userID: store}, UserRepo: auth.NewUserRepository(pool), sectionLister: page}
			ctx := access.SetScope(adminContext(), access.Scope{LibrariesRestricted: true, AllowedLibraryIDs: tc.adminLibs})
			q := SectionOverridesQuery{UserID: userID, ProfileID: "p-kid", Scope: "home"}

			err := h.SaveAccountProfileOverrides(ctx, q, access.Scope{}, []string{"s-lib-b"}, nil)
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest || apiErr.Code != listedIDCollisionCode {
				t.Fatalf("SaveAccountProfileOverrides = %v, want a 400 %s APIError", err, listedIDCollisionCode)
			}
			rows, listErr := store.ListSectionOverrides(t.Context(), "p-kid", "home", "")
			if listErr != nil || len(rows) != 1 || rows[0].ID != "s-lib-b" {
				t.Errorf("stored set = %+v, %v, want the built row kept", rows, listErr)
			}
		})
	}
}

// insertTestLibrary adds a library and removes it when the test ends.
func insertTestLibrary(t *testing.T, pool *pgxpool.Pool, name string) int {
	t.Helper()
	var id int
	if err := pool.QueryRow(t.Context(), `INSERT INTO media_folders (type, name) VALUES ('movies', $1) RETURNING id`, name).Scan(&id); err != nil {
		t.Fatalf("insert library: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, id) })
	return id
}

// insertTestUser adds a non-admin account whose own library list is libraryIDs
// and removes it when the test ends, before the libraries it names.
func insertTestUser(t *testing.T, pool *pgxpool.Pool, name string, libraryIDs []int) int {
	t.Helper()
	var id int
	if err := pool.QueryRow(t.Context(),
		`INSERT INTO users (username, email, password_hash, role, library_ids) VALUES ($1, $2, 'x', 'user', $3) RETURNING id`,
		name, name+"@example.invalid", libraryIDs,
	).Scan(&id); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, id) })
	return id
}
