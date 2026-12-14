package trickplay

import (
	"slices"
	"testing"
	"time"
)

// TestSidecarQueueLifecycleDB walks a library through sidecar import: a scan
// seeing a sidecar requeues FFmpeg sheets, an import publishes and stays put,
// a library that only imports keeps FFmpeg sheets but retires those of a
// removed sidecar and parks the file, and generating again wakes it.
func TestSidecarQueueLifecycleDB(t *testing.T) {
	f := newFixture(t)
	library := f.library(t, "movies", true)
	imported, kept := f.file(t, library, "imported"), f.file(t, library, "kept")
	f.reconcile(t)
	f.generate(t, imported, "worker")
	keptRevision := f.generate(t, kept, "worker")

	// A scan sees a sidecar beside the file: its FFmpeg sheets are requeued.
	f.observe(t, imported, "fp-1")
	if !f.due(t, imported) || f.due(t, kept) {
		t.Fatal("a sidecar change did not requeue only its file")
	}

	// A scan checks the files in the folders it read: all of them where it
	// saw sidecars, elsewhere only those that had some.
	for _, c := range []struct {
		dir          string
		withSidecars bool
		want         []int
	}{{"/trickplay-test", true, []int{imported, kept}}, {"/trickplay-test", false, []int{imported}}, {"/elsewhere", true, []int{}}} {
		if got := f.sidecarCheckIDs(t, library, c.dir, c.withSidecars); !slices.Equal(got, c.want) {
			t.Fatalf("scan of %s (sidecars %v) checks %v, want %v", c.dir, c.withSidecars, got, c.want)
		}
	}
	job := f.claimFile(t, imported)
	if job.ObservedSidecarFP == nil || *job.ObservedSidecarFP != "fp-1" || job.ImportOnly {
		t.Fatalf("job %+v", job)
	}
	revision, ok, err := f.repo.BeginUpload(t.Context(), imported, job.LeaseToken)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if ok, err := f.repo.Publish(t.Context(), imported, job.LeaseToken, revision, Published{
		Recipe: testRecipe, StoreIdentity: testStore, Height: 180, Count: 360, SheetBytes: []int{1000, 1000, 1000, 1000},
		Sidecar: &ImportedSidecar{Source: SourceBIF, Width: 320, Columns: 10, Rows: 10, IntervalMS: 10000, Fingerprint: "fp-1",
			Observed: job.ObservedSidecarFP},
	}); err != nil || !ok {
		t.Fatal(ok, err)
	}
	f.reconcile(t)
	if row, _ := f.row(t, imported); row.state != stateReady {
		t.Fatalf("imported sheets requeued: %+v", row)
	}

	// The library stops generating, then a setting changes: imported sheets
	// are read again, since the width picks among a sidecar's resolutions,
	// and FFmpeg sheets the library keeps are left alone.
	f.exec(t, `UPDATE public.media_folders SET trickplay_generate = false WHERE id = $1`, library)
	if _, err := f.repo.Reconcile(t.Context(), Recipe{Width: 320, IntervalMS: 10000}, testStore, 100_000); err != nil {
		t.Fatal(err)
	}
	if !f.due(t, imported) || f.due(t, kept) {
		t.Fatal("a settings change did not requeue only the imported sheets")
	}

	// The sidecar is gone when the file is claimed: parking retires its
	// sheets, and keeps servable FFmpeg sheets.
	job = f.claimFile(t, imported)
	if !job.ImportOnly {
		t.Fatal("job is not import-only")
	}
	f.park(t, imported, job)
	row, _ := f.row(t, imported)
	if row.state != statePending || row.due || row.revision != nil {
		t.Fatalf("parked row %+v", row)
	}
	if !slices.Contains(f.queued(t, imported), revisionPrefix(imported, revision)) {
		t.Fatal("the removed sidecar's sheets were not queued for deletion")
	}
	if _, err := f.repo.Regenerate(t.Context(), []int{kept}); err != nil {
		t.Fatal(err)
	}
	job = f.claimFile(t, kept)
	// A scan sees a sidecar appear while the attempt runs.
	if err := f.repo.RecordObservedSidecars(t.Context(), []SidecarObservation{{FileID: kept, Fingerprint: "fp-2"}}); err != nil {
		t.Fatal(err)
	}
	f.park(t, kept, job)
	if row, _ := f.row(t, kept); row.state != stateReady || row.revision == nil || *row.revision != keptRevision {
		t.Fatalf("FFmpeg sheets not kept: %+v", row)
	}
	f.reconcile(t)
	if f.due(t, imported) {
		t.Fatal("a parked row was requeued though its attempt saw the sidecar gone after the scan")
	}
	if !f.due(t, kept) {
		t.Fatal("a sidecar a scan saw during the attempt did not requeue the file")
	}

	// Before reconciliation finishes, the badge should already count the
	// parked file as pending work once generation is on.
	f.exec(t, `UPDATE public.media_folders SET trickplay_generate = true WHERE id = $1`, library)
	f.checkGeneratingStatus(t, library)
	f.reconcile(t)
	if !f.due(t, imported) {
		t.Fatal("a parked row did not wake when its library generates again")
	}
}

func (f *fixture) checkGeneratingStatus(t *testing.T, library int) {
	t.Helper()
	statuses, err := NewAdmin(f.pool, &fakeStore{}, nil).LibraryStatuses(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, status := range statuses {
		if status.LibraryID == library {
			if status.AwaitingSidecar != 0 {
				t.Errorf("generating library reports %d files waiting for sidecars", status.AwaitingSidecar)
			}
			return
		}
	}
	t.Fatal("generating library is missing")
}

// sidecarCheckIDs returns, sorted, the files of library a scan that read dir
// checks for sidecar changes.
func (f *fixture) sidecarCheckIDs(t *testing.T, library int, dir string, withSidecars bool) []int {
	t.Helper()
	files, err := f.repo.sidecarCheckFiles(t.Context(), library, []string{dir}, []bool{withSidecars})
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]int, len(files))
	for i, file := range files {
		ids[i] = file.id
	}
	slices.Sort(ids)
	return ids
}

// observe records the sidecar fingerprint a scan saw beside file and runs a
// reconcile pass.
func (f *fixture) observe(t *testing.T, file int, fingerprint string) {
	t.Helper()
	if err := f.repo.RecordObservedSidecars(t.Context(), []SidecarObservation{{FileID: file, Fingerprint: fingerprint}}); err != nil {
		t.Fatal(err)
	}
	f.reconcile(t)
}

func (f *fixture) claimFile(t *testing.T, file int) *Job {
	t.Helper()
	job, err := f.repo.ClaimFile(t.Context(), file, "worker", time.Minute)
	if err != nil || job == nil {
		t.Fatalf("claim %d: %v %v", file, job, err)
	}
	return job
}

// due reports whether file's row is pending and due for a claim.
func (f *fixture) due(t *testing.T, file int) bool {
	t.Helper()
	row, ok := f.row(t, file)
	return ok && row.state == statePending && row.due
}

// park parks file, claimed as job, as finding no sidecar beside it.
func (f *fixture) park(t *testing.T, file int, job *Job) {
	t.Helper()
	ok, err := f.repo.Park(t.Context(), file, job.LeaseToken, testStore, SidecarCheck{Status: SidecarAwaiting, Observed: job.ObservedSidecarFP})
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
}

// TestSidecarChangeWakesBackoffDB checks that a sidecar a scan sees wakes a
// file backing off after a failure, while a plain backoff stays put.
func TestSidecarChangeWakesBackoffDB(t *testing.T) {
	f := newFixture(t)
	library := f.library(t, "movies", true)
	waiting, untouched := f.file(t, library, "waiting"), f.file(t, library, "untouched")
	f.reconcile(t)
	for _, file := range []int{waiting, untouched} {
		job := f.claimFile(t, file)
		if ok, err := f.repo.Finish(t.Context(), file, job.LeaseToken, Failed, "boom", 0); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
	f.reconcile(t)
	if f.due(t, waiting) || f.due(t, untouched) {
		t.Fatal("a reconcile pass cut a backoff short without a change")
	}
	f.observe(t, waiting, "fp-new")
	if !f.due(t, waiting) || f.due(t, untouched) {
		t.Fatal("a sidecar change did not wake only its backed-off file")
	}

	// A scan that sees a change while an attempt holds the lease leaves it
	// for the attempt to report once it ends.
	job := f.claimFile(t, waiting)
	if err := f.repo.RecordObservedSidecars(t.Context(), []SidecarObservation{{FileID: waiting, Fingerprint: "fp-newer"}}); err != nil {
		t.Fatal(err)
	}
	if ok, err := f.repo.Finish(t.Context(), waiting, job.LeaseToken, Failed, "boom", 0); err != nil || !ok {
		t.Fatal(ok, err)
	}
	for file, want := range map[int]bool{waiting: true, untouched: false} {
		if changed, err := f.repo.sidecarsChanged(t.Context(), file); err != nil || changed != want {
			t.Fatalf("file %d: changed %v, %v; want %v", file, changed, err, want)
		}
	}
}

// TestRefusedSidecarRecipeChangeDB checks that a sidecar refused under one
// recipe, parked in a library that only imports, is read again once the
// recipe changes, such as a .trickplay folder made at an interval Silo is
// then set to.
func TestRefusedSidecarRecipeChangeDB(t *testing.T) {
	f := newFixture(t)
	library := f.library(t, "movies", true)
	f.exec(t, `UPDATE public.media_folders SET trickplay_generate = false WHERE id = $1`, library)
	refused := f.file(t, library, "refused")
	f.reconcile(t)
	job := f.claimFile(t, refused)
	check := SidecarCheck{Fingerprint: "fp-1", Status: SidecarInvalid, Recipe: testRecipe.String(), Observed: job.ObservedSidecarFP}
	if ok, err := f.repo.Park(t.Context(), refused, job.LeaseToken, testStore, check); err != nil || !ok {
		t.Fatal(ok, err)
	}
	f.reconcile(t)
	if f.due(t, refused) {
		t.Fatal("a refused sidecar was read again under the same recipe")
	}
	// A different width can also select a resolution with a current journal.
	stale := f.file(t, library, "stale")
	f.reconcile(t)
	job = f.claimFile(t, stale)
	check.Status = SidecarStale
	check.Observed = job.ObservedSidecarFP
	if ok, err := f.repo.Park(t.Context(), stale, job.LeaseToken, testStore, check); err != nil || !ok {
		t.Fatal(ok, err)
	}
	other := testRecipe
	other.Width = 320
	other.IntervalMS = 5000
	if _, err := f.repo.Reconcile(t.Context(), other, testStore, 100_000); err != nil {
		t.Fatal(err)
	}
	if !f.due(t, refused) || !f.due(t, stale) {
		t.Fatal("a refused sidecar was not read again under another recipe")
	}
}

// An import can have its file open when a scan sees the last BIF disappear.
// Even if the previous scan saw no sidecars either, the removal must win.
func TestSidecarRemovedDuringImportDB(t *testing.T) {
	f := newFixture(t)
	library := f.library(t, "movies", true)
	id := f.file(t, library, "removed")
	f.reconcile(t)
	f.exec(t, `UPDATE media_file_trickplay SET observed_sidecar_fp = '' WHERE media_file_id = $1`, id)
	job := f.claimFile(t, id)
	rev, ok, err := f.repo.BeginUpload(t.Context(), id, job.LeaseToken)
	if !ok || err != nil {
		t.Fatal(ok, err)
	}
	s := &Service{repo: f.repo}
	if err := s.CheckSidecars(t.Context(), library, map[string][]string{"/trickplay-test": nil}); err != nil {
		t.Fatal(err)
	}
	if ok, err := f.repo.Publish(t.Context(), id, job.LeaseToken, rev, Published{
		Recipe: testRecipe, StoreIdentity: testStore, Height: 180, Count: 360, SheetBytes: []int{1, 1, 1, 1},
		Sidecar: &ImportedSidecar{Source: SourceBIF, Width: 320, Columns: 10, Rows: 10, IntervalMS: 10000,
			Fingerprint: "removed", Observed: job.ObservedSidecarFP},
	}); !ok || err != nil {
		t.Fatal(ok, err)
	}
	f.reconcile(t)
	if !f.due(t, id) {
		t.Fatal("removed BIF stayed published")
	}
}
