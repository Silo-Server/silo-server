package metadata

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/contentid"
	"github.com/Silo-Server/silo-server/internal/models"
)

// Merging an item an admin identified onto its canonical row keeps the
// Identify choice on the survivor (the canonicalization step that merges the
// item row's own columns), and the survivor carries both rows' custom tags,
// so a tag that hides the title from a profile cannot vanish in a merge.
func TestCanonicalizeKeepsIdentityChoicePostgres(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	suffix := uuid.NewString()
	source, canonical := "identity-choice-source-"+suffix, "identity-choice-canonical-"+suffix
	if _, err := tx.Exec(ctx, `INSERT INTO media_items (content_id, type, title, status, identity_chosen_at, custom_tags)
		VALUES ($1, 'movie', 'Source', 'matched', NOW(), ARRAY['gore', 'Late night']), ($2, 'movie', 'Canonical', 'matched', NULL, ARRAY['Gore'])`, source, canonical); err != nil {
		t.Fatalf("seed items: %v", err)
	}
	ran := false
	for _, step := range mediaItemMergeSteps {
		if step.name != "merge legacy provider columns" {
			continue
		}
		if _, err := tx.Exec(ctx, step.sql, mergeStepArgs(step.sql, source, canonical)...); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		ran = true
	}
	if !ran {
		t.Fatal(`merge step "merge legacy provider columns" not found`)
	}
	var chosen bool
	if err := tx.QueryRow(ctx, `SELECT identity_chosen_at IS NOT NULL FROM media_items WHERE content_id = $1`, canonical).Scan(&chosen); err != nil {
		t.Fatalf("read canonical: %v", err)
	}
	if !chosen {
		t.Error("canonical item lost the Identify choice of the item merged onto it")
	}
	var tags []string
	if err := tx.QueryRow(ctx, `SELECT custom_tags FROM media_items WHERE content_id = $1`, canonical).Scan(&tags); err != nil {
		t.Fatalf("read canonical tags: %v", err)
	}
	if want := []string{"Gore", "Late night"}; !slices.Equal(tags, want) {
		t.Errorf("canonical custom tags = %v, want %v", tags, want)
	}
}

// An Identify's mark commits in the transaction that writes the identity:
// when that write fails, as on a provider-ID conflict, no mark is left.
func TestPersistMarksIdentityWithTheIdentityWritePostgres(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := context.Background()
	itemRepo := catalog.NewItemRepository(pool)
	providerRepo := catalog.NewProviderIDRepository(pool)
	svc := &MetadataService{dbPool: pool}

	suffix := uuid.NewString()
	owner, chosen := "identity-tx-owner-"+suffix, "identity-tx-chosen-"+suffix
	tmdbID := "9" + strings.ReplaceAll(suffix[:8], "-", "")
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{owner, chosen})
	})
	for _, id := range []string{owner, chosen} {
		if err := itemRepo.Upsert(ctx, &models.MediaItem{ContentID: id, Type: "movie", Title: id, SortTitle: id, Status: "matched"}); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}
	if err := providerRepo.ReplaceByContentID(ctx, owner, map[string]string{"tmdb": tmdbID}); err != nil {
		t.Fatalf("seed provider id: %v", err)
	}
	isChosen := func(id string) bool {
		t.Helper()
		var marked bool
		if err := pool.QueryRow(ctx, `SELECT identity_chosen_at IS NOT NULL FROM media_items WHERE content_id = $1`, id).Scan(&marked); err != nil {
			t.Fatalf("read %s: %v", id, err)
		}
		return marked
	}

	item := &models.MediaItem{ContentID: chosen, Type: "movie", Title: "Chosen", SortTitle: "chosen", Status: "matched"}
	if err := svc.persistItemAndProviderIDsOnceTx(ctx, itemRepo, providerRepo, item, map[string]string{"tmdb": tmdbID}, itemWriteSteps{identityChosen: true}); err == nil {
		t.Fatal("persist succeeded although another item owns the provider ID")
	}
	if isChosen(chosen) {
		t.Error("a failed identity write left the Identify mark")
	}
	if err := svc.persistItemAndProviderIDsOnceTx(ctx, itemRepo, providerRepo, item, map[string]string{"imdb": "tt" + tmdbID}, itemWriteSteps{identityChosen: true}); err != nil {
		t.Fatalf("persist: %v", err)
	}
	if !isChosen(chosen) {
		t.Error("a committed identity write did not record the Identify mark")
	}
}

// An Identify that merges the item, before writing its identity, onto the
// item that already holds the chosen identity (the row at the chosen anchor,
// or the owner of the chosen provider IDs) records the choice in the merge's
// own transaction, so a failed identity write after it cannot leave that item
// unmarked. Other merges leave no mark.
func TestIdentifyMoveMarksTheMovedItemPostgres(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	svc := identifyMoveService(pool)
	ctx := context.Background()

	t.Run("merge", func(t *testing.T) {
		checkIdentifyMoveMarks(t, pool, true, func(from, to, _ string, markIdentity bool) error {
			return svc.rebindItemOnto(ctx, from, to, true, markIdentity)
		})
	})
	t.Run("rebind by provider IDs", func(t *testing.T) {
		checkIdentifyMoveMarks(t, pool, true, func(from, to, tmdbID string, markIdentity bool) error {
			got, err := svc.rebindItemByProviderIDsLocked(ctx, from, map[string]string{"tmdb": tmdbID}, "movie", true, markIdentity)
			if err == nil && got != to {
				return fmt.Errorf("rebound to %q, want %q", got, to)
			}
			return err
		})
	})
}

// A re-anchor rename moves only the content id: the item keeps its old
// provider IDs until the identity write, so an Identify's mark waits for that
// write rather than protecting the identity being replaced.
func TestIdentifyRenameLeavesTheMarkToTheIdentityWritePostgres(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	svc := identifyMoveService(pool)
	ctx := context.Background()
	itemRepo := catalog.NewItemRepository(pool)

	ids := contentid.ProviderIDs{Tmdb: fmt.Sprintf("7%09d", time.Now().UnixNano()%1_000_000_000)}
	target, err := deriveLogicalContentID("movie", ids, "")
	if err != nil {
		t.Fatalf("derive target: %v", err)
	}
	from := "identity-rename-from-" + uuid.NewString()
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{from, target})
	})
	if err := itemRepo.Upsert(ctx, &models.MediaItem{ContentID: from, Type: "movie", Title: from, SortTitle: from, Status: "matched"}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	got, _, err := svc.reanchorContentID(ctx, from, ids, "movie", true)
	if err != nil {
		t.Fatalf("reanchor: %v", err)
	}
	if got != target {
		t.Fatalf("reanchored to %q, want %q", got, target)
	}
	if chosen, err := itemRepo.IdentityChosen(ctx, target); err != nil || chosen {
		t.Errorf("renamed item marked = %v, %v; want unmarked until the identity write", chosen, err)
	}
}

func identifyMoveService(pool *pgxpool.Pool) *MetadataService {
	return &MetadataService{dbPool: pool, itemRepo: catalog.NewItemRepository(pool), providerIDRepo: catalog.NewProviderIDRepository(pool)}
}

// checkIdentifyMoveMarks runs move from a seeded item to `to`, once as an
// Identify and once not, and checks that only the Identify marks `to`. With
// merge, `to` already exists and owns the tmdb ID passed to move.
func checkIdentifyMoveMarks(t *testing.T, pool *pgxpool.Pool, merge bool, move func(from, to, tmdbID string, markIdentity bool) error) {
	t.Helper()
	ctx := context.Background()
	itemRepo := catalog.NewItemRepository(pool)
	providerRepo := catalog.NewProviderIDRepository(pool)
	for _, markIdentity := range []bool{true, false} {
		suffix := uuid.NewString()
		from, to := "identity-move-from-"+suffix, "identity-move-to-"+suffix
		tmdbID := "8" + strings.ReplaceAll(suffix[:8], "-", "")
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{from, to})
		})
		seed := []string{from}
		if merge {
			seed = append(seed, to)
		}
		for _, id := range seed {
			if err := itemRepo.Upsert(ctx, &models.MediaItem{ContentID: id, Type: "movie", Title: id, SortTitle: id, Status: "matched"}); err != nil {
				t.Fatalf("seed %s: %v", id, err)
			}
		}
		if merge {
			if err := providerRepo.ReplaceByContentID(ctx, to, map[string]string{"tmdb": tmdbID}); err != nil {
				t.Fatalf("seed provider id: %v", err)
			}
		}
		if err := move(from, to, tmdbID, markIdentity); err != nil {
			t.Fatalf("move (identify=%v): %v", markIdentity, err)
		}
		chosen, err := itemRepo.IdentityChosen(ctx, to)
		if err != nil {
			t.Fatalf("IdentityChosen: %v", err)
		}
		if chosen != markIdentity {
			t.Errorf("identify=%v: moved item marked = %v", markIdentity, chosen)
		}
	}
}

// A delegated curator's refresh job runs its re-anchor under the scope the job
// carries: moving the item onto a title in another library is refused and
// leaves both items as they were, while a merge or rename inside the
// curator's libraries still goes through.
func TestCuratorRefreshReanchorStaysInScopePostgres(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	svc := identifyMoveService(pool)
	ctx := context.Background()
	itemRepo := catalog.NewItemRepository(pool)

	suffix := uuid.NewString()
	var libA, libB int
	for _, lib := range []*int{&libA, &libB} {
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`,
			fmt.Sprintf("curator-reanchor-%s-%p", suffix, lib)).Scan(lib); err != nil {
			t.Fatalf("seed library: %v", err)
		}
	}
	var created []string
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, created)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = ANY($1)`, []int{libA, libB})
	})
	seed := func(contentID string, library int) {
		t.Helper()
		if err := itemRepo.Upsert(ctx, &models.MediaItem{ContentID: contentID, Type: "movie", Title: contentID, SortTitle: contentID, Status: "matched"}); err != nil {
			t.Fatalf("seed %s: %v", contentID, err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, contentID, library); err != nil {
			t.Fatalf("seed library membership: %v", err)
		}
		created = append(created, contentID)
	}
	curator := access.WithMetadataCurationAuthorizer(ctx, access.MetadataCurationScope{LibraryIDs: []int{libA}}.Authorizer())

	for i, tc := range []struct {
		name          string
		targetLibrary int // 0: no item at the target yet
		refused       bool
	}{
		{"onto a title in another library", libB, true},
		{"onto a title in the curator's library", libA, false},
		{"to a free anchor", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			from := fmt.Sprintf("local:curator-reanchor-%s-%d", suffix, i)
			seed(from, libA)
			ids := contentid.ProviderIDs{Tmdb: fmt.Sprintf("6%09d", (time.Now().UnixNano()+int64(i))%1_000_000_000)}
			target, err := deriveLogicalContentID("movie", ids, "")
			if err != nil {
				t.Fatal(err)
			}
			created = append(created, target)
			if tc.targetLibrary != 0 {
				seed(target, tc.targetLibrary)
			}
			got, _, err := svc.reanchorContentID(curator, from, ids, "movie", false)
			if refused := errors.Is(err, access.ErrMetadataCurationScope); refused != tc.refused || (!tc.refused && err != nil) {
				t.Fatalf("reanchor error = %v, want refused=%v", err, tc.refused)
			}
			if tc.refused {
				var libraries []int
				if err := pool.QueryRow(ctx, `SELECT array_agg(media_folder_id ORDER BY media_folder_id) FROM media_item_libraries WHERE content_id = $1`, target).Scan(&libraries); err != nil {
					t.Fatal(err)
				}
				if _, err := itemRepo.GetByID(ctx, from); err != nil || len(libraries) != 1 || libraries[0] != libB {
					t.Fatalf("refused re-anchor moved state: source err=%v, target libraries=%v", err, libraries)
				}
				return
			}
			if got != target {
				t.Fatalf("re-anchored to %q, want %q", got, target)
			}
		})
	}
}

// A correction's localization clear commits with its identity write: a write
// that fails leaves the rows, a conflict whose recovery refuses the merge
// leaves them too, and a recovery that merges the item onto the row holding
// the new identity doesn't carry the previous title's localized rows over.
func TestCorrectionLocalizationClearFollowsTheIdentityWritePostgres(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := context.Background()
	itemRepo := catalog.NewItemRepository(pool)
	providerRepo := catalog.NewProviderIDRepository(pool)
	locRepo := catalog.NewMediaItemLocalizationRepository(pool)
	svc := &MetadataService{dbPool: pool, itemRepo: itemRepo, providerIDRepo: providerRepo, itemLocalizationRepo: locRepo}

	suffix := uuid.NewString()
	owner, corrected := "loc-clear-owner-"+suffix, "loc-clear-corrected-"+suffix
	tmdbID := "8" + strings.ReplaceAll(suffix[:8], "-", "")
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_item_localizations WHERE content_id = ANY($1)`, []string{owner, corrected})
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{owner, corrected})
	})
	for _, id := range []string{owner, corrected} {
		if err := itemRepo.Upsert(ctx, &models.MediaItem{ContentID: id, Type: "movie", Title: "Film", SortTitle: "film", Status: "matched"}); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}
	if err := providerRepo.ReplaceByContentID(ctx, owner, map[string]string{"tmdb": tmdbID}); err != nil {
		t.Fatalf("seed provider id: %v", err)
	}
	// The corrected item's French row still shows the previous title.
	if err := locRepo.Upsert(ctx, &models.MediaItemLocalization{ContentID: corrected, Language: "fr", Title: "Mauvais", LogoPath: "tmdb/movie/100/logo/original.webp"}); err != nil {
		t.Fatalf("seed localization: %v", err)
	}
	frLogo := func(id string) string {
		t.Helper()
		loc, err := locRepo.Get(ctx, id, "fr")
		if err != nil {
			t.Fatalf("read %s: %v", id, err)
		}
		if loc == nil {
			return ""
		}
		return loc.LogoPath
	}

	item := &models.MediaItem{ContentID: corrected, Type: "movie", Title: "Film", SortTitle: "film", Status: "matched"}
	steps := itemWriteSteps{clearLocalizations: &localizationClear{}}
	if err := svc.persistItemAndProviderIDsOnceTx(ctx, itemRepo, providerRepo, item, map[string]string{"tmdb": tmdbID}, steps); err == nil {
		t.Fatal("persist succeeded although another item owns the provider ID")
	}
	if got := frLogo(corrected); got == "" {
		t.Error("a failed identity write cleared the localized logo")
	}

	// Both items in a library: recovery refuses to merge two editions.
	var folderID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`, "loc-clear-"+suffix).Scan(&folderID); err != nil {
		t.Fatalf("seed library: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folderID) })
	if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $3), ($2, $3)`, owner, corrected, folderID); err != nil {
		t.Fatalf("seed library memberships: %v", err)
	}
	if _, err := svc.persistItemAndProviderIDsTx(ctx, itemRepo, providerRepo, item, map[string]string{"tmdb": tmdbID}, false, nil, false, "movie", steps); err == nil {
		t.Fatal("recovery merged two items that are both in a library")
	}
	if got := frLogo(corrected); got == "" {
		t.Error("a failed conflict recovery cleared the localized logo")
	}
	if _, err := pool.Exec(ctx, `DELETE FROM media_item_libraries WHERE media_folder_id = $1`, folderID); err != nil {
		t.Fatal(err)
	}

	reboundTo, err := svc.persistItemAndProviderIDsTx(ctx, itemRepo, providerRepo, item, map[string]string{"tmdb": tmdbID}, false, nil, false, "movie", steps)
	if err != nil {
		t.Fatalf("persist with recovery: %v", err)
	}
	if got := frLogo(reboundTo); got != "" {
		t.Errorf("%s fr logo = %q after the correction, want the previous title's gone", reboundTo, got)
	}
}

// Change the source after the matcher reads its fields but before it promotes
// the local ID. The catalog write commits through a separate repository.
type editedBeforePromotion struct {
	*catalog.ItemRepository
	source string
	change func() error
}

func (r *editedBeforePromotion) GetByID(ctx context.Context, id string) (*models.MediaItem, error) {
	item, err := r.ItemRepository.GetByID(ctx, id)
	if err == nil && id == r.source && r.change != nil {
		change := r.change
		r.change = nil
		if err := change(); err != nil {
			return nil, err
		}
	}
	return item, err
}

func TestLocalPromotionObservesConcurrentChangesDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := t.Context()
	catalogItems := catalog.NewItemRepository(pool)
	for _, action := range []string{"lock", "delete"} {
		t.Run(action, func(t *testing.T) {
			source := "local-" + uuid.NewString()
			tmdb := fmt.Sprintf("7%09d", time.Now().UnixNano()%1_000_000_000)
			target := "movie-tmdb-" + tmdb
			t.Cleanup(func() {
				_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{source, target})
			})
			if err := catalogItems.Upsert(ctx, &models.MediaItem{
				ContentID: source, Type: "movie", Title: "Example", Year: 2001,
				Status: "unmatched", DefaultMetadataLanguage: "en",
			}); err != nil {
				t.Fatal(err)
			}
			svc := NewMetadataService(nil, nil, nil, catalogItems, catalog.NewProviderIDRepository(pool),
				catalog.NewEpisodeRepository(pool), catalog.NewSeasonRepository(pool), catalog.NewLibraryItemRepository(pool),
				catalog.NewFolderRepository(pool), nil, nil, nil, nil, nil)
			title := "Chosen title"
			svc.itemRepo = &editedBeforePromotion{ItemRepository: catalogItems, source: source, change: func() error {
				if action == "delete" {
					_, err := pool.Exec(ctx, `DELETE FROM media_items WHERE content_id=$1`, source)
					return err
				}
				return catalogItems.UpdateMetadata(ctx, source, &catalog.MetadataUpdate{Title: &title, LockedFields: &[]int{int(FieldName)}})
			}}
			req := ProcessRequest{
				Mode: ModeInitialMatch, ContentID: source, Language: "en",
				Hints: &MatchHints{Type: "movie", Title: "Example", Year: 2001},
			}
			result := &MetadataResult{
				HasMetadata: true, Title: "Provider title", Year: 2001,
				ProviderIDs: map[string]string{"tmdb": tmdb},
			}
			_, err := svc.mergeAndPersist(ctx, req, result, nil, nil, nil, "movie")
			item, readErr := catalogItems.GetByID(ctx, target)
			if action == "delete" {
				if !errors.Is(err, catalog.ErrItemNotFound) || !errors.Is(readErr, catalog.ErrItemNotFound) {
					t.Fatalf("promotion of deleted item: err=%v target err=%v", err, readErr)
				}
			} else if err != nil || readErr != nil || item.Title != title || !slices.Contains(item.LockedFields, int(FieldName)) {
				t.Fatalf("promotion lost locked edit: err=%v target err=%v item=%+v", err, readErr, item)
			}
		})
	}
}
