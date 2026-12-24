package scanner

import (
	"context"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/markers"
	"github.com/Silo-Server/silo-server/internal/models"
)

// A manual marker or deletion keeps detection and providers out for good, so a
// reset is the only way back from a mistaken edit. It must free the kinds a
// person edited, keep the ones they did not, and get the file looked at again
// by sources that had settled it.
func TestResetHandsManualMarkersBackToAutomaticSourcesDB(t *testing.T) {
	pool := newScannerTestPool(t)
	ctx := context.Background()
	repo := NewFileRepository(pool)
	folderID := seedDeadRootTestFolder(t, pool, "movies", "Marker reset")
	var fileID int
	// The preview has bounds and no source, as a catalog import leaves them.
	if err := pool.QueryRow(ctx, `
		INSERT INTO media_files (media_folder_id, file_path, file_size, duration, preview_start, preview_end)
		VALUES ($1, '/media/marker-reset.mkv', 1024, 3600, 3300, 3360)
		RETURNING id`, folderID).Scan(&fileID); err != nil {
		t.Fatalf("seed file: %v", err)
	}
	upsert := func(update MarkerUpdate, clears ...string) bool {
		t.Helper()
		wrote, err := repo.UpsertAndClearMarkers(WithMarkerAuditContext(ctx, MarkerAuditContext{}), fileID, update, clears)
		if err != nil {
			t.Fatalf("write markers: %v", err)
		}
		return wrote
	}
	manual := MarkerUpdate{MarkersSource: models.MarkerSourceManual, MarkersConfidence: new(1.0), MarkersAlgorithm: markers.ManualAlgorithm}
	detected := MarkerUpdate{MarkersSource: models.MarkerSourceScanner, MarkersAlgorithm: "chromaprint:test", IntroStart: new(60.0), IntroEnd: new(120.0)}

	recap := detected
	recap.IntroStart, recap.IntroEnd, recap.RecapStart, recap.RecapEnd = nil, nil, new(0.0), new(30.0)
	upsert(recap)
	edit := manual
	edit.CreditsStart, edit.CreditsEnd = new(3400.0), new(3600.0)
	upsert(edit, "intro")
	if upsert(detected) {
		t.Fatal("detection wrote over a manual deletion")
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO marker_fetch_state (media_file_id, provider, identity_key, provider_revision, outcome, retry_at)
		VALUES ($1, 'settled', 'movie:1', 'r1', 'hit', now() + interval '30 days'),
		       ($1, 'failing', 'movie:1', 'r1', 'error', now() + interval '1 hour')`, fileID); err != nil {
		t.Fatalf("seed provider lookups: %v", err)
	}

	reset := manual
	reset.ResetSegments = []string{"intro", "credits", "recap", "preview"}
	if !upsert(reset) {
		t.Fatal("reset wrote nothing")
	}

	file, err := repo.GetByID(ctx, fileID)
	if err != nil {
		t.Fatal(err)
	}
	if file.IntroMarkersSource != nil || file.CreditsMarkersSource != nil || file.CreditsStart != nil {
		t.Fatalf("intro source %v, credits %v from %v; want both handed back", file.IntroMarkersSource, file.CreditsStart, file.CreditsMarkersSource)
	}
	if file.RecapStart == nil || file.PreviewStart == nil {
		t.Fatalf("recap %v, preview %v; want the markers nobody edited kept", file.RecapStart, file.PreviewStart)
	}
	if file.MarkersSource == nil || *file.MarkersSource != models.MarkerSourceScanner {
		t.Fatalf("shared source %v still protects the imported preview", file.MarkersSource)
	}
	var detectionDue, settledDue, failingDue bool
	if err := pool.QueryRow(ctx, `
		SELECT f.markers_invalidated_at IS NOT NULL,
		       bool_or(s.provider = 'settled' AND s.retry_at <= now()),
		       bool_or(s.provider = 'failing' AND s.retry_at <= now())
		FROM media_files f JOIN marker_fetch_state s ON s.media_file_id = f.id
		WHERE f.id = $1 GROUP BY f.id`, fileID).Scan(&detectionDue, &settledDue, &failingDue); err != nil {
		t.Fatal(err)
	}
	if !detectionDue || !settledDue || failingDue {
		t.Fatalf("due: detection %v, settled provider %v, failing provider %v; want true, true, false", detectionDue, settledDue, failingDue)
	}

	rows, err := repo.ListMarkerEditAudit(ctx, []int{fileID}, 100)
	if err != nil {
		t.Fatal(err)
	}
	var recorded []string
	for _, row := range rows {
		if row.Action == "reset" {
			recorded = append(recorded, row.SegmentKind)
		}
	}
	slices.Sort(recorded)
	if want := []string{"credits", "intro"}; !slices.Equal(recorded, want) {
		t.Fatalf("history records resets of %v, want %v", recorded, want)
	}

	if upsert(reset) {
		t.Fatal("a second reset found something to do")
	}
	if !upsert(detected) {
		t.Fatal("detection still could not write after the reset")
	}
}
