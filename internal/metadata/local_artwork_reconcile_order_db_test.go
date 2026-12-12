package metadata

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

// A target that keeps failing does not hold the first place of every batch: the
// predicate query orders its targets by the hash of the content ID and the
// call's seed and cuts the list, so two seeds give two leaders, and the leader
// the database returns is the one reconcileOrder computes.
func selectionBatchRotates(t *testing.T) {
	f := newSelectionFixture(t)
	ctx := context.Background()
	// Two titles the scan check of library A would reconcile: B holds them too,
	// and A has no observation of either.
	ids := []string{fmt.Sprintf("movie-tmdb-%d", 810_000_000+f.nonce), fmt.Sprintf("movie-tmdb-%d", 820_000_000+f.nonce)}
	for _, id := range ids {
		f.seed(id, models.MediaItem{}, f.a, f.b)
		if _, err := f.pool.Exec(ctx, `
			INSERT INTO media_files (content_id, media_folder_id, file_path, observed_root_path, file_size)
			VALUES ($1, $2, $3, '', 1)`, id, f.a.id, filepath.Join(f.a.root, id, "Film.mkv")); err != nil {
			t.Fatalf("seed the media file of %s: %v", id, err)
		}
	}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM media_files WHERE content_id = ANY($1)`, ids)
	})
	leader := func(seed string) string {
		if reconcileOrder(ids[1], seed) < reconcileOrder(ids[0], seed) {
			return ids[1]
		}
		return ids[0]
	}
	// Two seeds of one length (a length-only order cannot tell them apart) with
	// different leaders.
	var seeds []string
	for n := 1; n < 90 && len(seeds) == 0; n++ {
		if a, b := fmt.Sprintf("seed-%02d", n), fmt.Sprintf("seed-%02d", n+1); leader(a) != leader(b) {
			seeds = []string{a, b}
		}
	}
	if len(seeds) == 0 {
		t.Fatal("the same title led the order for ninety seeds in a row")
	}
	query := func(seed string, limit int) []string {
		targets, err := f.repo.ReconcileTargets(ctx, reconcileQuery{
			FolderID: f.a.id, ScopePath: f.a.root, TargetType: RefreshTargetItem, ItemTypes: []string{matchContentTypeMovie},
			Seed: seed, Limit: limit,
		})
		if err != nil {
			t.Fatalf("list the targets to reconcile with seed %q: %v", seed, err)
		}
		var got []string
		for _, target := range targets {
			got = append(got, target.ContentID)
		}
		return got
	}
	for _, seed := range seeds {
		if got, want := query(seed, 1), []string{leader(seed)}; !slices.Equal(got, want) {
			t.Errorf("seed %q, limit 1: targets = %v, want only the leader %v", seed, got, want)
		}
	}
	if got := query(seeds[0], 2); len(got) != 2 {
		t.Errorf("limit 2: targets = %v, want both stale titles", got)
	}
}

// A library that no longer holds a target loses its observation of it, and the
// libraries that still hold it keep theirs. With two or more survivors the
// commit takes the branch that removes only the departed rows.
func selectionDepartedWithSurvivors(t *testing.T) {
	f := newSelectionFixture(t)
	ctx := context.Background()
	id := f.id
	f.seed(id, models.MediaItem{}, f.a, f.b)
	// The observation table holds no foreign key to the library, so a third
	// library needs only an ID.
	departed := f.b.id + 1_000_000
	view := LocalArtworkView{ArtworkSlotPoster: knownSlot(artworkCandidate(0, filepath.Join(f.a.root, "Film", "Film-poster.jpg")))}
	for _, folder := range []int{f.a.id, f.b.id, departed} {
		if err := f.repo.CommitArtworkObservations(ctx, artworkCommit{
			ContentID: id, TargetType: RefreshTargetItem, ItemID: id, Folder: folder, Slots: view,
			Members: []int{f.a.id, f.b.id, departed},
		}); err != nil {
			t.Fatalf("store library %d's observation: %v", folder, err)
		}
	}
	if err := f.repo.CommitArtworkObservations(ctx, artworkCommit{
		ContentID: id, TargetType: RefreshTargetItem, ItemID: id, Folder: f.a.id, Slots: view,
		Members: []int{f.a.id, f.b.id},
	}); err != nil {
		t.Fatalf("commit with a departed library: %v", err)
	}
	rows, err := f.repo.ArtworkObservations(ctx, RefreshTargetItem, id)
	if err != nil {
		t.Fatalf("read the observations: %v", err)
	}
	var folders []int
	for _, row := range rows {
		folders = append(folders, row.FolderID)
	}
	if want := []int{f.a.id, f.b.id}; !slices.Equal(folders, want) {
		t.Errorf("libraries with an observation = %v, want the two survivors %v", folders, want)
	}
}

// A library whose files name another title offers it nothing, so the reconcile
// records an observation with no slot for it, and later checks stop picking the
// title for a missing row. A row the library already has is kept. A departed
// library's row stays while another library holds the title, since that
// library's scan reconciles the art the departed one may still show; once the
// conflicting library holds the title alone, every row goes.
func selectionConflictMarkerStopsReconcile(t *testing.T) {
	f := newSelectionFixture(t)
	ctx := context.Background()
	f.seed(f.id, models.MediaItem{}, f.a, f.b)
	if _, err := f.pool.Exec(ctx, `
		INSERT INTO media_files (content_id, media_folder_id, file_path, observed_root_path, file_size)
		VALUES ($1, $2, $3, '', 1)`, f.id, f.a.id, filepath.Join(f.a.root, "Film (2020)", "Film.mkv")); err != nil {
		t.Fatalf("seed the media file: %v", err)
	}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM media_files WHERE content_id = $1`, f.id)
	})
	targets := func() []reconcileTarget {
		got, err := f.repo.ReconcileTargets(ctx, reconcileQuery{
			FolderID: f.a.id, ScopePath: f.a.root, TargetType: RefreshTargetItem, ItemTypes: []string{matchContentTypeMovie},
			Seed: "seed", Limit: 10,
		})
		if err != nil {
			t.Fatalf("list the targets to reconcile: %v", err)
		}
		return got
	}
	mark := func(library *selectionLibrary) {
		t.Helper()
		if err := f.repo.MarkArtworkObserved(ctx, library.id, f.id, RefreshTargetItem, []string{f.id}); err != nil {
			t.Fatalf("mark library %d's read: %v", library.id, err)
		}
	}
	folders := func() []int {
		t.Helper()
		rows, err := f.repo.ArtworkObservations(ctx, RefreshTargetItem, f.id)
		if err != nil {
			t.Fatalf("read the observations: %v", err)
		}
		var ids []int
		for _, row := range rows {
			ids = append(ids, row.FolderID)
		}
		return ids
	}

	if got := targets(); len(got) != 1 || got[0].ContentID != f.id {
		t.Fatalf("targets before the mark = %+v, want the shared title", got)
	}
	mark(f.a)
	if got := targets(); len(got) != 0 {
		t.Fatalf("targets after the mark = %+v, want none", got)
	}
	if got := f.observed(f.id, f.a); got == nil || len(got) != 0 {
		t.Fatalf("A's row = %+v, want a row with no slot", got)
	}

	poster := LocalArtworkView{ArtworkSlotPoster: knownSlot(artworkCandidate(0, f.b.file("poster.jpg")))}
	f.storeObservation(f.id, f.b, poster)
	mark(f.b)
	if got := f.observed(f.id, f.b); firstOrigin(got, ArtworkSlotPoster) != f.b.file("poster.jpg") {
		t.Fatalf("B's row = %+v, want the row it had kept", got)
	}

	// A library that has left the title still has a row. The observation
	// table holds no foreign key to the library, so it needs only an ID.
	departed := f.b.id + 1_000_000
	if err := f.repo.CommitArtworkObservations(ctx, artworkCommit{
		ContentID: f.id, TargetType: RefreshTargetItem, ItemID: f.id, Folder: departed,
		Slots: LocalArtworkView{ArtworkSlotPoster: knownSlot()}, Members: []int{f.a.id, f.b.id, departed},
	}); err != nil {
		t.Fatalf("store the departed library's row: %v", err)
	}
	mark(f.a)
	if got := folders(); !slices.Contains(got, departed) {
		t.Fatalf("libraries with a row = %v after the mark, want the departed library's kept for B's scan", got)
	}

	// B leaves too: A, whose files name another title, holds it alone.
	if _, err := f.pool.Exec(ctx, `DELETE FROM media_item_libraries WHERE content_id = $1 AND media_folder_id = $2`, f.id, f.b.id); err != nil {
		t.Fatalf("take the title out of library B: %v", err)
	}
	if got := targets(); len(got) != 1 {
		t.Fatalf("targets with departed rows = %+v, want the title", got)
	}
	mark(f.a)
	if got := folders(); len(got) != 0 {
		t.Fatalf("libraries with a row = %v, want none once one library holds the title", got)
	}
	if got := targets(); len(got) != 0 {
		t.Fatalf("targets after the mark = %+v, want none", got)
	}
}
