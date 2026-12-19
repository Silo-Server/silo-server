package metadata

import (
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/webhooksync/webhooksynctest"
)

func TestPersistRecoversMultipleProviderIDOwnersPostgres(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	items := catalog.NewItemRepository(pool)
	providers := catalog.NewProviderIDRepository(pool)
	service := &MetadataService{dbPool: pool, itemRepo: items, providerIDRepo: providers}

	for _, status := range []string{"pending", "matched"} {
		t.Run(status, func(t *testing.T) {
			ctx := t.Context()
			suffix := uuid.NewString()
			source, first, second := "source-"+suffix, "first-"+suffix, "second-"+suffix
			tmdb, tvdb := "tmdb-"+suffix, "tvdb-"+suffix
			t.Cleanup(func() {
				_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{source, first, second})
			})
			if _, err := pool.Exec(ctx, `
				INSERT INTO media_items (content_id, type, title, status, tmdb_id)
				VALUES ($1, 'movie', 'Source', 'pending', ''),
				       ($2, 'movie', 'Same Title', $4, $5),
				       ($3, 'movie', 'Other Title', $4, $6)`,
				source, first, second, status, tmdb, "other-"+tmdb); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `
				INSERT INTO media_item_provider_ids (content_id, item_type, provider, provider_id)
				VALUES ($1, 'movie', 'tmdb', $3), ($2, 'movie', 'tvdb', $4)`,
				first, second, tmdb, tvdb); err != nil {
				t.Fatal(err)
			}

			item := &models.MediaItem{ContentID: source, Type: "movie", Title: "Same Title", Status: "matched", TmdbID: tmdb, TvdbID: tvdb}
			got, err := service.persistItemAndProviderIDs(ctx, item, map[string]string{"tmdb": tmdb, "tvdb": tvdb}, false, nil, false, "movie", itemWriteSteps{})
			if err != nil {
				t.Fatal(err)
			}
			want, wantTVDBOwner, wantTVDBColumn := source, source, tvdb
			if status == "matched" {
				want, wantTVDBOwner, wantTVDBColumn = first, second, ""
			}
			if got != want {
				t.Fatalf("persisted under %q, want %q", got, want)
			}
			for key, value := range map[string]string{"tmdb": tmdb, "tvdb": tvdb} {
				wantOwner := want
				if key == "tvdb" {
					wantOwner = wantTVDBOwner
				}
				owner, err := providers.FindContentIDByProviderIDs(ctx, map[string]string{key: value}, "movie", "")
				if err != nil || owner != wantOwner {
					t.Fatalf("%s owner = %q, %v, want %q", key, owner, err, wantOwner)
				}
			}
			saved, err := items.GetByID(ctx, got)
			if err != nil {
				t.Fatal(err)
			}
			if saved.TvdbID != wantTVDBColumn {
				t.Fatalf("saved TVDB column = %q, want %q", saved.TvdbID, wantTVDBColumn)
			}
		})
	}
}

// Conflict recovery neither merges the source into a title whose stored
// provider IDs contradict it nor releases a provisional owner's IDs for a
// merge it then refuses.
func TestPersistRecoveryLeavesOtherTitlesAlonePostgres(t *testing.T) {
	db := newRecoveryTestDB(t)

	// A matched movie whose TMDB column still names the requested ID while its
	// stored row has moved on is another title, not a merge target.
	t.Run("column owner of another title", func(t *testing.T) {
		suffix := uuid.NewString()
		source, pending, other := "source-"+suffix, "pending-"+suffix, "other-"+suffix
		tmdb := "tmdb-" + suffix
		t.Cleanup(func() {
			_, _ = db.pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{source, pending, other})
		})
		db.exec(t, `
			INSERT INTO media_items (content_id, type, title, status, tmdb_id)
			VALUES ($1, 'movie', 'Source', 'pending', ''),
			       ($2, 'movie', 'Same Title', 'pending', $4),
			       ($3, 'movie', 'Other Title', 'matched', $4)`,
			source, pending, other, tmdb)
		db.exec(t, `
			INSERT INTO media_item_provider_ids (content_id, item_type, provider, provider_id)
			VALUES ($1, 'movie', 'tmdb', $3), ($2, 'movie', 'tmdb', $4)`,
			pending, other, tmdb, "moved-"+tmdb)

		item := &models.MediaItem{ContentID: source, Type: "movie", Title: "Same Title", Status: "matched", TmdbID: tmdb}
		got, err := db.service().persistItemAndProviderIDs(t.Context(), item, map[string]string{"tmdb": tmdb}, false, nil, false, "movie", itemWriteSteps{})
		if err != nil {
			t.Fatal(err)
		}
		if got != source {
			t.Fatalf("persisted under %q, want the source %q", got, source)
		}
		if owner := db.ownerOf(t, "tmdb", tmdb); owner != source {
			t.Fatalf("tmdb owner = %q, want %q", owner, source)
		}
		if owner := db.ownerOf(t, "tmdb", "moved-"+tmdb); owner != other {
			t.Fatalf("other title's tmdb owner = %q, want %q", owner, other)
		}
	})

	// Only the durable owner blocks the write. A provisional item with the
	// same TMDB column has no claim to release and keeps its unrelated IMDb ID.
	t.Run("provisional column match", func(t *testing.T) {
		suffix := uuid.NewString()
		source, pending, other := "source-"+suffix, "pending-"+suffix, "other-"+suffix
		tmdb, imdb := "tmdb-"+suffix, "imdb-"+suffix
		t.Cleanup(func() {
			_, _ = db.pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{source, pending, other})
		})
		db.exec(t, `
			INSERT INTO media_items (content_id, type, title, status, tmdb_id)
			VALUES ($1, 'movie', 'Source', 'pending', ''),
			       ($2, 'movie', 'Owner', 'pending', ''),
			       ($3, 'movie', 'Other Title', 'pending', $4)`,
			source, pending, other, tmdb)
		db.exec(t, `
			INSERT INTO media_item_provider_ids (content_id, item_type, provider, provider_id)
			VALUES ($1, 'movie', 'tmdb', $3), ($2, 'movie', 'imdb', $4)`,
			pending, other, tmdb, imdb)

		item := &models.MediaItem{ContentID: source, Type: "movie", Title: "Source", Status: "matched", TmdbID: tmdb}
		got, err := db.service().persistItemAndProviderIDs(t.Context(), item, map[string]string{"tmdb": tmdb}, false, nil, false, "movie", itemWriteSteps{})
		if err != nil || got != source || db.ownerOf(t, "tmdb", tmdb) != source {
			t.Fatalf("persisted under %q, %v, want the source %q to own TMDB", got, err, source)
		}
		if owner := db.ownerOf(t, "imdb", imdb); owner != other {
			t.Fatalf("unrelated IMDb owner = %q, want %q", owner, other)
		}
	})

	// Two matched editions that both have content refuse to merge; the
	// pending owner of the other ID keeps it.
	t.Run("refused merge", func(t *testing.T) {
		suffix := uuid.NewString()
		source, first, pending := "source-"+suffix, "first-"+suffix, "pending-"+suffix
		tmdb, tvdb := "tmdb-"+suffix, "tvdb-"+suffix
		var folder int
		if err := db.pool.QueryRow(t.Context(), `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`, "recovery-"+suffix).Scan(&folder); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = db.pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{source, first, pending})
			_, _ = db.pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folder)
		})
		db.exec(t, `
			INSERT INTO media_items (content_id, type, title, status, tmdb_id)
			VALUES ($1, 'movie', 'Same Title', 'matched', ''),
			       ($2, 'movie', 'Same Title', 'matched', $4),
			       ($3, 'movie', 'Pending', 'pending', '')`,
			source, first, pending, tmdb)
		db.exec(t, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $3), ($2, $3)`, source, first, folder)
		db.exec(t, `
			INSERT INTO media_item_provider_ids (content_id, item_type, provider, provider_id)
			VALUES ($1, 'movie', 'tmdb', $3), ($2, 'movie', 'tvdb', $4)`,
			first, pending, tmdb, tvdb)

		item := &models.MediaItem{ContentID: source, Type: "movie", Title: "Same Title", Status: "matched", TmdbID: tmdb, TvdbID: tvdb}
		if _, err := db.service().persistItemAndProviderIDs(t.Context(), item, map[string]string{"tmdb": tmdb, "tvdb": tvdb}, false, nil, false, "movie", itemWriteSteps{}); err == nil {
			t.Fatal("persist merged two matched editions that both have content")
		}
		if owner := db.ownerOf(t, "tvdb", tvdb); owner != pending {
			t.Fatalf("tvdb owner = %q after the refused merge, want %q", owner, pending)
		}
	})
}

func TestRecoveryPrefersSeriesAnchorColumnPostgres(t *testing.T) {
	db := newRecoveryTestDB(t)
	suffix := uuid.NewString()
	tmdb, tvdb := "tmdb-"+suffix, "tvdb-"+suffix
	t.Cleanup(func() {
		_, _ = db.pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{tmdb, tvdb})
	})
	db.exec(t, `
		INSERT INTO media_items (content_id, type, title, status, tmdb_id, tvdb_id)
		VALUES ($1, 'series', 'First', 'matched', $1, ''),
		       ($2, 'series', 'Second', 'matched', '', $2)`, tmdb, tvdb)
	ids := map[string]string{"tmdb": tmdb, "tvdb": tvdb}
	got, err := db.service().findProviderIDOwner(t.Context(), ids, "series", "", &providerIDConflicts{})
	if err != nil || got == nil || got.ContentID != tvdb {
		t.Fatalf("series column owner = %v, %v, want %q", got, err, tvdb)
	}
}

func TestPersistRecoverySkipsUnrelatedHolderPostgres(t *testing.T) {
	db := newRecoveryTestDB(t)
	owner, current := "owner-"+uuid.NewString(), "current-"+uuid.NewString()
	t.Cleanup(func() {
		_, _ = db.pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, owner)
	})
	db.exec(t, `INSERT INTO media_items (content_id, type, title, status)
		VALUES ($1, 'movie', 'Other', 'pending')`, owner)
	db.exec(t, `INSERT INTO media_item_provider_ids (content_id, item_type, provider, provider_id)
		VALUES ($1, 'movie', 'tmdb', $2)`, owner, current)
	ctx := access.WithMetadataCurationAuthorizer(t.Context(), func(context.Context, []int) error {
		return errors.New("holder is outside curation scope")
	})
	kept, err := clearProvisionalProviderIDsLocked(ctx, db.pool, owner, "movie", []providerIDEntry{{Provider: "tmdb", ProviderID: "old"}})
	if err != nil || len(kept) != 0 || db.ownerOf(t, "tmdb", current) != owner {
		t.Fatalf("unrelated holder should keep its current ID and leave the request intact, got %v, %v", kept, err)
	}
}

// Recovery looks up the owner after the first transaction rolls back. Make
// the source's state at that boundary explicit, without concurrent writers.
type recoveryLookupRepo struct {
	*catalog.ItemRepository
	onLookup func()
}

func (r *recoveryLookupRepo) GetByID(ctx context.Context, id string) (*models.MediaItem, error) {
	if r.onLookup != nil {
		r.onLookup()
		r.onLookup = nil
	}
	return r.ItemRepository.GetByID(ctx, id)
}

func TestPersistRecoveryChecksSourcePostgres(t *testing.T) {
	db := newRecoveryTestDB(t)
	for _, state := range []string{"edited", "created", "absent"} {
		t.Run(state, func(t *testing.T) {
			suffix := uuid.NewString()
			source, holder := "source-"+suffix, "holder-"+suffix
			tmdb, tvdb := "tmdb-"+suffix, "tvdb-"+suffix
			t.Cleanup(func() {
				_, _ = db.pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{source, holder})
			})
			db.exec(t, `INSERT INTO media_items (content_id, type, title, status, tmdb_id)
				VALUES ($1, 'movie', 'Other', 'matched', $2)`, holder, "other-"+tmdb)
			db.exec(t, `INSERT INTO media_item_provider_ids (content_id, item_type, provider, provider_id)
				VALUES ($1, 'movie', 'tvdb', $2)`, holder, tvdb)
			insertSource := func() {
				db.exec(t, `INSERT INTO media_items (content_id, type, title, status)
					VALUES ($1, 'movie', 'Original', 'pending')`, source)
			}
			repo := &recoveryLookupRepo{ItemRepository: db.items}
			switch state {
			case "edited":
				insertSource()
				repo.onLookup = func() {
					db.exec(t, `INSERT INTO media_item_provider_ids (content_id, item_type, provider, provider_id)
						VALUES ($1, 'movie', 'imdb', $2)`, source, "imdb-"+suffix)
				}
			case "created":
				repo.onLookup = insertSource
			}
			svc := db.service()
			svc.itemRepo = repo
			item := &models.MediaItem{ContentID: source, Type: "movie", Title: "Replacement", Status: "matched", TmdbID: tmdb, TvdbID: tvdb}
			got, err := svc.persistItemAndProviderIDsTx(t.Context(), db.items, db.providers, item,
				map[string]string{"tmdb": tmdb, "tvdb": tvdb}, state != "edited", nil, false, "movie", itemWriteSteps{})
			if got != source || (err == nil) != (state == "absent") {
				t.Fatalf("retry returned %q, %v, want source %q and success only if still absent", got, err, source)
			}
			if state == "edited" && !strings.Contains(err.Error(), "provider identity of "+source+" changed during conflict recovery") {
				t.Fatalf("retry error = %v, want source identity change", err)
			}
			wantTitle := "Original"
			if state == "absent" {
				wantTitle = "Replacement"
			}
			saved, err := db.items.GetByID(t.Context(), source)
			if err != nil || saved.Title != wantTitle || saved.TvdbID != "" {
				t.Fatalf("source = %v, %v, want %q without the contested TVDB ID", saved, err, wantTitle)
			}
			if state == "edited" && db.ownerOf(t, "imdb", "imdb-"+suffix) != source {
				t.Fatal("retry discarded the source's new provider ID")
			}
		})
	}
}

func TestPersistRecoveryChecksMergeSourcePostgres(t *testing.T) {
	db := newRecoveryTestDB(t)
	for _, tc := range []struct {
		name, status, change string
	}{
		{"provisional source edited", "pending", "edit"},
		{"canonical source edited", "matched", "edit"},
		{"source disappeared", "pending", "delete"},
		{"source appeared", "", "insert"},
		{"rolled back insert redirects", "", ""},
		{"unchanged source wins", "matched", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			suffix := uuid.NewString()
			source, target := "source-"+suffix, "target-"+suffix
			tmdb := "tmdb-" + suffix
			t.Cleanup(func() {
				_, _ = db.pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{source, target})
			})
			db.exec(t, `INSERT INTO media_items (content_id, type, title, status, tmdb_id)
				VALUES ($1, 'movie', 'Owner', 'matched', $2)`, target, tmdb)
			db.exec(t, `INSERT INTO media_item_provider_ids (content_id, item_type, provider, provider_id)
				VALUES ($1, 'movie', 'tmdb', $2)`, target, tmdb)
			// The older source wins when both items are matched.
			insertSource := func(status string) {
				db.exec(t, `INSERT INTO media_items (content_id, type, title, status, created_at)
					VALUES ($1, 'movie', 'Original', $2, now() - interval '1 day')`, source, status)
			}
			if tc.status != "" {
				insertSource(tc.status)
			}
			svc := db.service()
			svc.itemRepo = &recoveryLookupRepo{ItemRepository: db.items, onLookup: func() {
				switch tc.change {
				case "edit":
					db.exec(t, `INSERT INTO media_item_provider_ids (content_id, item_type, provider, provider_id)
						VALUES ($1, 'movie', 'imdb', $2)`, source, "imdb-"+suffix)
				case "delete":
					db.exec(t, `DELETE FROM media_items WHERE content_id = $1`, source)
				case "insert":
					insertSource("pending")
				}
			}}
			item := &models.MediaItem{ContentID: source, Type: "movie", Title: "Replacement", Status: "matched", TmdbID: tmdb}
			got, err := svc.persistItemAndProviderIDsTx(ctx, db.items, db.providers, item,
				map[string]string{"tmdb": tmdb}, tc.status == "", nil, false, "movie", itemWriteSteps{})
			if tc.change == "" {
				want := target
				if tc.status != "" {
					want = source
				}
				if err != nil || got != want || db.ownerOf(t, "tmdb", tmdb) != want {
					t.Fatalf("retry returned %q, %v, want success under %q", got, err, want)
				}
				return
			}
			if err == nil || got != "" || db.ownerOf(t, "tmdb", tmdb) != target {
				t.Fatalf("recovery returned %q, %v, want refusal before merging", got, err)
			}
			saved, err := db.items.GetByID(ctx, target)
			if err != nil || saved == nil || saved.Title != "Owner" {
				t.Fatalf("owner after refusal = %v, %v", saved, err)
			}
			if tc.change != "delete" {
				saved, err = db.items.GetByID(ctx, source)
				if err != nil || saved == nil || saved.Title != "Original" {
					t.Fatalf("source after refusal = %v, %v", saved, err)
				}
			}
		})
	}
}

func TestPersistRecoveryPreservesEditedSurvivorPostgres(t *testing.T) {
	db := newRecoveryTestDB(t)
	suffix := uuid.NewString()
	source, target := "source-"+suffix, "target-"+suffix
	tmdb, tvdb := "tmdb-"+suffix, "tvdb-"+suffix
	t.Cleanup(func() {
		_, _ = db.pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{source, target})
	})
	db.exec(t, `
		INSERT INTO media_items (content_id, type, title, status, tmdb_id)
		VALUES ($1, 'movie', 'Source', 'pending', ''),
		       ($2, 'movie', 'Original', 'matched', $3)`, source, target, tmdb)
	db.exec(t, `INSERT INTO media_item_provider_ids (content_id, item_type, provider, provider_id)
		VALUES ($1, 'movie', 'tmdb', $2)`, target, tmdb)

	// The rebound callback runs after the merge commits. Give the survivor
	// a secondary ID before the retry starts, keeping the same TMDB anchor.
	steps := itemWriteSteps{rebound: func(ctx context.Context, id string) error {
		_, err := db.pool.Exec(ctx, `INSERT INTO media_item_provider_ids (content_id, item_type, provider, provider_id)
			VALUES ($1, 'movie', 'tvdb', $2)`, id, tvdb)
		return err
	}}
	item := &models.MediaItem{ContentID: source, Type: "movie", Title: "Replacement", Status: "matched", TmdbID: tmdb}
	got, err := db.service().persistItemAndProviderIDs(t.Context(), item, map[string]string{"tmdb": tmdb}, false, nil, false, "movie", steps)
	if err == nil || got != target {
		t.Fatalf("retry returned %q, %v, want survivor %q and an error", got, err, target)
	}
	if owner := db.ownerOf(t, "tvdb", tvdb); owner != target {
		t.Fatalf("TVDB owner = %q, want %q", owner, target)
	}
	saved, err := db.items.GetByID(t.Context(), target)
	if err != nil || saved == nil || saved.Title != "Original" {
		t.Fatalf("survivor = %v, %v, want original title", saved, err)
	}
}

// The merge commits before the provisional owner's library is checked.
// Even on failure the caller needs the surviving ID for the next refresh.
func TestPersistRecoveryReportsMergeOnReleaseFailurePostgres(t *testing.T) {
	db := newRecoveryTestDB(t)
	var folder int
	if err := db.pool.QueryRow(t.Context(), `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`, "recovery-"+uuid.NewString()).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folder)
	})
	denied := errors.New("cannot curate the provisional owner")
	ctx := access.WithMetadataCurationAuthorizer(t.Context(), func(_ context.Context, libraries []int) error {
		if len(libraries) != 0 {
			return denied
		}
		return nil
	})
	for _, path := range []string{"transactional", "legacy"} {
		t.Run(path, func(t *testing.T) {
			suffix := uuid.NewString()
			source, target, pending := "source-"+suffix, "target-"+suffix, "pending-"+suffix
			tmdb, tvdb := "tmdb-"+suffix, "tvdb-"+suffix
			t.Cleanup(func() {
				_, _ = db.pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{source, target, pending})
			})
			db.exec(t, `
				INSERT INTO media_items (content_id, type, title, status, tmdb_id)
				VALUES ($1, 'movie', 'Source', 'pending', ''),
				       ($2, 'movie', 'Same Title', 'matched', $4),
				       ($3, 'movie', 'Pending', 'pending', '')`,
				source, target, pending, tmdb)
			db.exec(t, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, pending, folder)
			db.exec(t, `
				INSERT INTO media_item_provider_ids (content_id, item_type, provider, provider_id)
				VALUES ($1, 'movie', 'tmdb', $3), ($2, 'movie', 'tvdb', $4)`,
				target, pending, tmdb, tvdb)

			item := &models.MediaItem{ContentID: source, Type: "movie", Title: "Same Title", Status: "pending", TmdbID: tmdb, TvdbID: tvdb}
			ids := map[string]string{"tmdb": tmdb, "tvdb": tvdb}
			var got string
			var err error
			if path == "legacy" {
				got, err = db.service().persistItemAndProviderIDsLegacy(ctx, item, ids, false, nil, false, "movie")
			} else {
				got, err = db.service().persistItemAndProviderIDs(ctx, item, ids, false, nil, false, "movie", itemWriteSteps{identityChosen: true})
			}
			if !errors.Is(err, denied) {
				t.Fatalf("expected release to be denied, got %v", err)
			}
			if _, err := db.items.GetByID(ctx, source); !errors.Is(err, catalog.ErrItemNotFound) {
				t.Fatalf("expected the merge to retire %q, got %v", source, err)
			}
			if path == "transactional" {
				if chosen, err := db.items.IdentityChosen(ctx, target); err != nil || !chosen {
					t.Fatalf("merge did not record the identity choice on %q: %v", target, err)
				}
			}
			if got != target {
				t.Fatalf("reported %q after the merge, want %q", got, target)
			}
			if owner := db.ownerOf(t, "tvdb", tvdb); owner != pending {
				t.Fatalf("TVDB owner = %q, want %q", owner, pending)
			}
		})
	}
}

// An owner read as pending but matched before its release keeps its ID, and
// the source is persisted without it.
func TestPersistRecoveryKeepsOwnerMatchedSinceLookupPostgres(t *testing.T) {
	db := newRecoveryTestDB(t)
	suffix := uuid.NewString()
	source, owner := "source-"+suffix, "owner-"+suffix
	tmdb, tvdb := "tmdb-"+suffix, "tvdb-"+suffix
	t.Cleanup(func() {
		_, _ = db.pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{source, owner})
	})
	db.exec(t, `
		INSERT INTO media_items (content_id, type, title, status, tvdb_id)
		VALUES ($1, 'movie', 'Source', 'pending', ''),
		       ($2, 'movie', 'Owner', 'matched', $3)`,
		source, owner, tvdb)
	db.exec(t, `INSERT INTO media_item_provider_ids (content_id, item_type, provider, provider_id) VALUES ($1, 'movie', 'tvdb', $2)`, owner, tvdb)

	stale := &MetadataService{dbPool: db.pool, itemRepo: staleStatusItemRepo{db.items, owner}, providerIDRepo: db.providers}
	// Only the source is in scope. The matched holder keeps its TVDB ID
	// without requiring permission to change that holder.
	var folder int
	if err := db.pool.QueryRow(t.Context(), `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`, suffix).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folder)
	})
	db.exec(t, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, owner, folder)
	ctx := access.WithMetadataCurationAuthorizer(t.Context(), func(_ context.Context, libraries []int) error {
		if len(libraries) != 0 {
			return errors.New("holder is outside curation scope")
		}
		return nil
	})
	item := &models.MediaItem{ContentID: source, Type: "movie", Title: "Source", Status: "matched", TmdbID: tmdb, TvdbID: tvdb}
	got, err := stale.persistItemAndProviderIDsTx(ctx, db.items, db.providers, item, map[string]string{"tmdb": tmdb, "tvdb": tvdb}, false, nil, false, "movie", itemWriteSteps{})
	if err != nil {
		t.Fatal(err)
	}
	if got != source {
		t.Fatalf("persisted under %q, want the source %q", got, source)
	}
	if got := db.ownerOf(t, "tvdb", tvdb); got != owner {
		t.Fatalf("tvdb owner = %q, want %q", got, owner)
	}
	if got := db.ownerOf(t, "tmdb", tmdb); got != source {
		t.Fatalf("tmdb owner = %q, want %q", got, source)
	}
	if item.TvdbID != "" {
		t.Fatalf("source kept the late owner's TVDB column %q", item.TvdbID)
	}
}

// While recovery waits to release the TVDB owner, an edit replaces that ID.
// The retry needs the now-free ID even if the edit also matched the owner.
func TestPersistRecoveryRechecksOwnerAfterEditPostgres(t *testing.T) {
	db := newRecoveryTestDB(t)
	for _, status := range []string{"pending", "matched"} {
		t.Run(status, func(t *testing.T) {
			ctx := t.Context()
			suffix := uuid.NewString()
			source, target, owner := "source-"+suffix, "target-"+suffix, "owner-"+suffix
			tmdb, tvdb, edited := "tmdb-"+suffix, "tvdb-"+suffix, "edited-"+suffix
			t.Cleanup(func() {
				_, _ = db.pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{source, target, owner})
			})
			db.exec(t, `
				INSERT INTO media_items (content_id, type, title, status, tmdb_id, tvdb_id)
				VALUES ($1, 'movie', 'Source', 'pending', '', ''),
				       ($2, 'movie', 'Same Title', 'matched', $4, ''),
				       ($3, 'movie', 'Owner', 'pending', '', $5)`, source, target, owner, tmdb, tvdb)
			db.exec(t, `
				INSERT INTO media_item_provider_ids (content_id, item_type, provider, provider_id)
				VALUES ($1, 'movie', 'tmdb', $3), ($2, 'movie', 'tvdb', $4)`, target, owner, tmdb, tvdb)
			ids := map[string]string{"tmdb": tmdb, "tvdb": tvdb}
			if status == "matched" {
				// The same owner still holds one of the requested IDs.
				ids["imdb"] = "imdb-" + suffix
				db.exec(t, `INSERT INTO media_item_provider_ids (content_id, item_type, provider, provider_id)
					VALUES ($1, 'movie', 'imdb', $2)`, owner, ids["imdb"])
			}
			item := &models.MediaItem{ContentID: source, Type: "movie", Title: "Same Title", Status: "matched", TmdbID: tmdb, TvdbID: tvdb, ImdbID: ids["imdb"]}
			edit, err := db.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer edit.Rollback(ctx) //nolint:errcheck // a no-op once the edit commits
			if _, err := edit.Exec(ctx, `SELECT 1 FROM media_items WHERE content_id = $1 FOR UPDATE`, owner); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				_, err := db.service().persistItemAndProviderIDs(ctx, item, ids, false, nil, false, "movie", itemWriteSteps{})
				done <- err
			}()
			waitForMediaItemLockWait(t, db.pool, done)
			if _, err := db.items.GetByID(ctx, source); !errors.Is(err, catalog.ErrItemNotFound) {
				t.Fatalf("expected the merge to retire %q before release, got %v", source, err)
			}
			if _, err := edit.Exec(ctx, `UPDATE media_items SET status = $2, tvdb_id = $3 WHERE content_id = $1`, owner, status, edited); err != nil {
				t.Fatal(err)
			}
			if _, err := edit.Exec(ctx, `UPDATE media_item_provider_ids SET provider_id = $2 WHERE content_id = $1 AND provider = 'tvdb'`, owner, edited); err != nil {
				t.Fatal(err)
			}
			if err := edit.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if got := db.ownerOf(t, "tvdb", edited); got != owner {
				t.Fatalf("edited TVDB owner = %q, want %q", got, owner)
			}
			if got := db.ownerOf(t, "tvdb", tvdb); got != target {
				t.Fatalf("released TVDB owner = %q, want %q", got, target)
			}
			if status == "matched" && db.ownerOf(t, "imdb", "imdb-"+suffix) != owner {
				t.Fatal("newly matched owner lost its IMDb ID")
			}
		})
	}
}

type recoveryTestDB struct {
	pool      *pgxpool.Pool
	items     *catalog.ItemRepository
	providers *catalog.ProviderIDRepository
}

func newRecoveryTestDB(t *testing.T) recoveryTestDB {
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
	return recoveryTestDB{pool: pool, items: catalog.NewItemRepository(pool), providers: catalog.NewProviderIDRepository(pool)}
}

func (db recoveryTestDB) service() *MetadataService {
	return &MetadataService{dbPool: db.pool, itemRepo: db.items, providerIDRepo: db.providers}
}

func (db recoveryTestDB) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := db.pool.Exec(t.Context(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

func (db recoveryTestDB) ownerOf(t *testing.T, key, value string) string {
	t.Helper()
	owner, err := db.providers.FindContentIDByProviderIDs(t.Context(), map[string]string{key: value}, "movie", "")
	if err != nil {
		t.Fatal(err)
	}
	return owner
}

// staleStatusItemRepo reads one item as pending whatever its stored status,
// as a lookup that ran just before another writer matched it would.
type staleStatusItemRepo struct {
	*catalog.ItemRepository
	pendingID string
}

func (r staleStatusItemRepo) GetByID(ctx context.Context, contentID string) (*models.MediaItem, error) {
	item, err := r.ItemRepository.GetByID(ctx, contentID)
	if err == nil && contentID == r.pendingID {
		item.Status = "pending"
	}
	return item, err
}

func (r staleStatusItemRepo) GetByExternalID(ctx context.Context, tmdb, imdb, tvdb, kind string) (*models.MediaItem, error) {
	item, err := r.ItemRepository.GetByExternalID(ctx, tmdb, imdb, tvdb, kind)
	if err == nil && item.ContentID == r.pendingID {
		item.Status = "pending"
	}
	return item, err
}

func TestSyncMergeStepsAfterPlexTableDropPostgres(t *testing.T) {
	tx := webhooksynctest.BeginAfterPlexDrop(t)
	suffix := uuid.NewString()
	source, canonical := "drop-test-source-"+suffix, "drop-test-canonical-"+suffix
	if _, err := tx.Exec(t.Context(), `INSERT INTO media_items(content_id,type,title,status) VALUES ($1,'movie','Source','pending'), ($2,'movie','Canonical','pending')`, source, canonical); err != nil {
		t.Fatal(err)
	}
	connectionID := webhooksynctest.SeedItemState(t, tx, source, 12)
	// Execute the sync steps from the production canonicalization sequence.
	// Including retired Plex steps here makes their removal a regression guard.
	for _, step := range mediaItemMergeSteps {
		if !strings.Contains(step.sql, "plex_sync_") && !strings.Contains(step.sql, "webhook_sync_") {
			continue
		}
		if _, err := tx.Exec(t.Context(), step.sql, mergeStepArgs(step.sql, source, canonical)...); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
	}
	var id string
	var position float64
	if err := tx.QueryRow(t.Context(), `SELECT media_item_id,last_position_seconds FROM webhook_sync_item_state WHERE connection_id=$1`, connectionID).Scan(&id, &position); err != nil {
		t.Fatal(err)
	}
	if id != canonical || position != 12 {
		t.Fatalf("webhook state = %s, %v", id, position)
	}
}

// beginMergeTestTx opens a transaction on SILO_TEST_DATABASE_URL that rolls
// back when the test ends, and seeds a movie source and canonical item.
func beginMergeTestTx(t *testing.T) (tx pgx.Tx, source, canonical string) {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	conn, err := pgx.Connect(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	tx, err = conn.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	suffix := uuid.NewString()
	source, canonical = "merge-test-source-"+suffix, "merge-test-canonical-"+suffix
	if _, err := tx.Exec(t.Context(), `INSERT INTO media_items(content_id,type,title,status) VALUES ($1,'movie','Source','pending'), ($2,'movie','Canonical','pending')`, source, canonical); err != nil {
		t.Fatal(err)
	}
	return tx, source, canonical
}

// A notification mute follows its series through a merge: a profile that
// muted both keeps one mute with the earlier time, and a profile that muted
// only the source is muted on the canonical item.
func TestCanonicalizeMediaItemReferencesMergesNotificationMutesPostgres(t *testing.T) {
	tx, source, canonical := beginMergeTestTx(t)
	var userID int
	if err := tx.QueryRow(t.Context(), `INSERT INTO users(username,role) VALUES($1,'user') RETURNING id`, "merge-test-"+uuid.NewString()).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	early := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	late := early.Add(24 * time.Hour)
	if _, err := tx.Exec(t.Context(), `
		INSERT INTO profile_series_notification_mutes (user_id, profile_id, series_id, muted_at)
		VALUES ($1, 'both', $2, $4), ($1, 'both', $3, $5), ($1, 'source-only', $2, $5)`,
		userID, source, canonical, early, late); err != nil {
		t.Fatal(err)
	}

	if err := canonicalizeMediaItemReferencesTx(t.Context(), tx, source, canonical); err != nil {
		t.Fatalf("merge: %v", err)
	}

	rows, err := tx.Query(t.Context(), `
		SELECT profile_id, series_id, muted_at FROM profile_series_notification_mutes
		WHERE user_id = $1 ORDER BY profile_id`, userID)
	if err != nil {
		t.Fatal(err)
	}
	type mute struct {
		profile, series string
		at              time.Time
	}
	got, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (mute, error) {
		var m mute
		err := row.Scan(&m.profile, &m.series, &m.at)
		m.at = m.at.UTC()
		return m, err
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []mute{{"both", canonical, early}, {"source-only", canonical, late}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("mutes after merge:\n got %+v\nwant %+v", got, want)
	}
}

// A drift repair of an item waits for an admin's ID edit holding that item,
// rather than deleting the item's provider rows first and deadlocking with
// the edit's own delete of one of them, and then leaves the edited ID alone
// instead of writing back the ID it read before the edit. Both repairs that
// write the item's rows do this: a clean insert, and moving the ID off a
// provisional owner.
func TestProviderIDDriftRepairWaitsForItemEditPostgres(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)
	repairer := NewProviderIDIntegrityRepairer(pool)
	for _, tc := range []struct {
		name   string
		repair func(ctx context.Context, owner string, row providerIDDriftRow) (bool, error)
	}{
		{"clean insert", func(ctx context.Context, _ string, row providerIDDriftRow) (bool, error) {
			return repairer.insertProviderIDsForDriftRow(ctx, row, providerEntriesFromDrift(row))
		}},
		{"provisional owner", func(ctx context.Context, owner string, row providerIDDriftRow) (bool, error) {
			return repairer.moveProvisionalProviderClaim(ctx, owner, row, providerEntriesFromDrift(row))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			suffix := uuid.NewString()
			contentID, owner := "drift-repair-edit-"+suffix, "drift-repair-owner-"+suffix
			tmdbID := "drift-" + suffix
			t.Cleanup(func() {
				_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{contentID, owner})
			})
			if _, err := pool.Exec(ctx, `
				INSERT INTO media_items (content_id, type, title, genres, status, tmdb_id)
				VALUES ($1, 'movie', 'Drift Repair', '{}'::text[], 'matched', $3),
					($2, 'movie', 'Provisional Owner', '{}'::text[], 'pending', '')`,
				contentID, owner, tmdbID); err != nil {
				t.Fatalf("seed items: %v", err)
			}
			if _, err := pool.Exec(ctx, `
				INSERT INTO media_item_provider_ids (content_id, item_type, provider, provider_id)
				VALUES ($1, 'movie', 'tmdb', $3), ($2, 'movie', 'tmdb', $4)`,
				contentID, owner, "stale-"+tmdbID, tmdbID); err != nil {
				t.Fatalf("seed durable ids: %v", err)
			}

			// The edit locks the item as lockCuratedProviderIDs does.
			edit, err := pool.Begin(ctx)
			if err != nil {
				t.Fatalf("begin edit: %v", err)
			}
			defer edit.Rollback(ctx) //nolint:errcheck // a no-op once the edit commits
			if _, err := edit.Exec(ctx, `SELECT 1 FROM media_items WHERE content_id = $1 FOR UPDATE`, contentID); err != nil {
				t.Fatalf("lock item: %v", err)
			}
			row := providerIDDriftRow{ContentID: contentID, ItemType: "movie", Status: "matched", TMDBID: tmdbID}
			repaired := make(chan error, 1)
			go func() {
				wrote, err := tc.repair(ctx, owner, row)
				if err == nil && wrote {
					err = errors.New("repair wrote provider ids read before the edit")
				}
				repaired <- err
			}()
			// Before the repair locked the item, it waited in its insert's
			// foreign-key check instead.
			waitForMediaItemLockWait(t, pool, repaired)
			// The edit changes the TMDB ID, then syncs its durable row the way
			// syncEditedProviderIDTx does.
			editedID := "edited-" + tmdbID
			if _, err := edit.Exec(ctx, `UPDATE media_items SET tmdb_id = $2 WHERE content_id = $1`, contentID, editedID); err != nil {
				t.Fatalf("edit column: %v", err)
			}
			if _, err := edit.Exec(ctx, `
				DELETE FROM media_item_provider_ids
				WHERE content_id = $1 AND lower(provider) = 'tmdb'`, contentID); err != nil {
				t.Fatalf("edit delete: %v", err)
			}
			if _, err := edit.Exec(ctx, `
				INSERT INTO media_item_provider_ids (content_id, item_type, provider, provider_id)
				VALUES ($1, 'movie', 'tmdb', $2)`, contentID, editedID); err != nil {
				t.Fatalf("edit insert: %v", err)
			}
			if err := edit.Commit(ctx); err != nil {
				t.Fatalf("commit edit: %v", err)
			}
			if err := <-repaired; err != nil {
				t.Fatalf("repair: %v", err)
			}
			var durable string
			if err := pool.QueryRow(ctx, `
				SELECT provider_id FROM media_item_provider_ids
				WHERE content_id = $1 AND provider = 'tmdb'`, contentID).Scan(&durable); err != nil {
				t.Fatalf("read durable id: %v", err)
			}
			if durable != editedID {
				t.Fatalf("durable tmdb = %q, want the edited %q", durable, editedID)
			}
		})
	}
}

// An automatic rebind of a skeleton onto its matched item waits for an
// admin's ID edit holding the skeleton, rather than moving the skeleton's
// provider rows first and deadlocking with the edit's delete of one of them.
func TestRebindWaitsForItemEditPostgres(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := t.Context()
	suffix := uuid.NewString()
	source, target := "rebind-edit-source-"+suffix, "rebind-edit-target-"+suffix
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{source, target})
	})
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_items (content_id, type, title, genres, status)
		VALUES ($1, 'movie', 'Skeleton', '{}'::text[], 'pending'), ($2, 'movie', 'Matched', '{}'::text[], 'matched')`,
		source, target); err != nil {
		t.Fatalf("seed items: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_item_provider_ids (content_id, item_type, provider, provider_id)
		VALUES ($1, 'movie', 'tmdb', $2)`, source, "rebind-"+suffix); err != nil {
		t.Fatalf("seed durable id: %v", err)
	}

	// The edit locks the skeleton as lockCuratedProviderIDs does.
	edit, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin edit: %v", err)
	}
	defer edit.Rollback(ctx) //nolint:errcheck // a no-op once the edit commits
	if _, err := edit.Exec(ctx, `SELECT 1 FROM media_items WHERE content_id = $1 FOR UPDATE`, source); err != nil {
		t.Fatalf("lock item: %v", err)
	}
	rebound := make(chan error, 1)
	go func() { rebound <- identifyMoveService(pool).rebindItemOnto(ctx, source, target, false, false) }()
	// Before the rebind locked the skeleton, it waited at its final delete.
	waitForMediaItemLockWait(t, pool, rebound)
	// syncEditedProviderIDTx's delete of the edited provider's row.
	if _, err := edit.Exec(ctx, `
		DELETE FROM media_item_provider_ids
		WHERE content_id = $1 AND lower(provider) = 'tmdb'`, source); err != nil {
		t.Fatalf("edit delete: %v", err)
	}
	if err := edit.Commit(ctx); err != nil {
		t.Fatalf("commit edit: %v", err)
	}
	if err := <-rebound; err != nil {
		t.Fatalf("rebind: %v", err)
	}
	var remaining int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM media_items WHERE content_id = $1`, source).Scan(&remaining); err != nil {
		t.Fatalf("read skeleton: %v", err)
	}
	if remaining != 0 {
		t.Fatal("rebind left the skeleton in place")
	}
}

// A repair that moves an ID off a provisional owner leaves the owner alone
// when an edit it waited for took the ID off the owner.
func TestProviderIDDriftRepairSkipsChangedOwnerPostgres(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)
	suffix := uuid.NewString()
	contentID, owner := "drift-repair-item-"+suffix, "drift-repair-owner-"+suffix
	tmdbID, editedID := "drift-"+suffix, "edited-"+suffix
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{contentID, owner})
	})
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_items (content_id, type, title, genres, status, tmdb_id)
		VALUES ($1, 'movie', 'Drift Repair', '{}'::text[], 'matched', $3),
			($2, 'movie', 'Provisional Owner', '{}'::text[], 'pending', $3)`,
		contentID, owner, tmdbID); err != nil {
		t.Fatalf("seed items: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_item_provider_ids (content_id, item_type, provider, provider_id)
		VALUES ($1, 'movie', 'tmdb', $2)`, owner, tmdbID); err != nil {
		t.Fatalf("seed durable id: %v", err)
	}

	// An admin's edit holds the owner while it moves the owner to another ID.
	edit, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin edit: %v", err)
	}
	defer edit.Rollback(ctx) //nolint:errcheck // a no-op once the edit commits
	if _, err := edit.Exec(ctx, `SELECT 1 FROM media_items WHERE content_id = $1 FOR UPDATE`, owner); err != nil {
		t.Fatalf("lock owner: %v", err)
	}
	row := providerIDDriftRow{ContentID: contentID, ItemType: "movie", Status: "matched", TMDBID: tmdbID}
	repaired := make(chan error, 1)
	go func() {
		moved, err := NewProviderIDIntegrityRepairer(pool).moveProvisionalProviderClaim(ctx, owner, row, providerEntriesFromDrift(row))
		if err == nil && moved {
			err = errors.New("repair moved an ID the owner no longer holds")
		}
		repaired <- err
	}()
	waitForMediaItemLockWait(t, pool, repaired)
	if _, err := edit.Exec(ctx, `UPDATE media_items SET tmdb_id = $2 WHERE content_id = $1`, owner, editedID); err != nil {
		t.Fatalf("edit column: %v", err)
	}
	if _, err := edit.Exec(ctx, `
		UPDATE media_item_provider_ids SET provider_id = $2
		WHERE content_id = $1 AND provider = 'tmdb'`, owner, editedID); err != nil {
		t.Fatalf("edit durable id: %v", err)
	}
	if err := edit.Commit(ctx); err != nil {
		t.Fatalf("commit edit: %v", err)
	}
	if err := <-repaired; err != nil {
		t.Fatalf("repair: %v", err)
	}
	var durable string
	if err := pool.QueryRow(ctx, `
		SELECT provider_id FROM media_item_provider_ids
		WHERE content_id = $1 AND provider = 'tmdb'`, owner).Scan(&durable); err != nil {
		t.Fatalf("read owner durable id: %v", err)
	}
	if durable != editedID {
		t.Fatalf("owner durable tmdb = %q, want the edited %q", durable, editedID)
	}
}

// waitForMediaItemLockWait returns once another session of this database
// waits on a lock in a statement on the media_item tables, and fails if done
// reports first.
func waitForMediaItemLockWait(t *testing.T, pool *pgxpool.Pool, done <-chan error) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		var waiting bool
		if err := pool.QueryRow(context.Background(), `
			SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE wait_event_type = 'Lock' AND datname = current_database()
			  AND pid <> pg_backend_pid() AND strpos(query, 'media_item') > 0)`).Scan(&waiting); err != nil {
			t.Fatalf("read lock waits: %v", err)
		}
		if waiting {
			return
		}
		select {
		case err := <-done:
			t.Fatalf("finished without waiting on a lock: %v", err)
		case <-deadline:
			t.Fatal("never waited on a lock")
		case <-time.After(10 * time.Millisecond):
		}
	}
}
