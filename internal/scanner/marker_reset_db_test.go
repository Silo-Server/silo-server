package scanner

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/markers"
	"github.com/Silo-Server/silo-server/internal/models"
)

// A reset hands the kinds a person edited or deleted back to automatic
// sources: afterwards detection and providers may write them again, while a
// kind that was never manual keeps its marker.
func TestResetManualMarkersReturnsKindsToAutomaticDB(t *testing.T) {
	pool := newScannerTestPool(t)
	ctx := context.Background()
	repo := NewFileRepository(pool)
	folderID := seedDeadRootTestFolder(t, pool, "movies", "Marker reset")

	var fileID int
	if err := pool.QueryRow(ctx, `
		INSERT INTO media_files (media_folder_id, file_path, file_size, duration)
		VALUES ($1, $2, 1024, 3600)
		RETURNING id`, folderID, fmt.Sprintf("/media/marker-reset-%d.mkv", folderID)).Scan(&fileID); err != nil {
		t.Fatalf("seed file: %v", err)
	}

	detected := func(introStart, introEnd float64) MarkerUpdate {
		return MarkerUpdate{
			MarkersSource: models.MarkerSourceScanner, MarkersAlgorithm: "chromaprint:test",
			IntroStart: &introStart, IntroEnd: &introEnd,
		}
	}
	// Detection places an intro and a recap.
	recapStart, recapEnd := 0.0, 30.0
	first := detected(60, 120)
	first.RecapStart, first.RecapEnd = &recapStart, &recapEnd
	if _, err := repo.UpsertMarkers(ctx, fileID, first); err != nil {
		t.Fatalf("detected markers: %v", err)
	}
	// A person deletes the intro and sets the credits.
	one := 1.0
	creditsStart, creditsEnd := 3400.0, 3600.0
	manual := MarkerUpdate{MarkersSource: models.MarkerSourceManual, MarkersConfidence: &one, MarkersAlgorithm: markers.ManualAlgorithm,
		CreditsStart: &creditsStart, CreditsEnd: &creditsEnd}
	if _, err := repo.UpsertAndClearMarkers(ctx, fileID, manual, []string{models.MarkerSegmentIntro}); err != nil {
		t.Fatalf("manual edit: %v", err)
	}
	if wrote, err := repo.UpsertMarkers(ctx, fileID, detected(61, 121)); err != nil || wrote {
		t.Fatalf("detection over a manual deletion wrote=%v err=%v, want it refused", wrote, err)
	}

	// A provider fetched the file recently, so sync would skip it for a while,
	// and a second provider's fetch is in flight.
	if _, err := pool.Exec(ctx, `INSERT INTO marker_fetch_state (media_file_id, provider, identity_key, provider_revision, outcome, fetched_at, retry_at, lease_token, lease_until)
		VALUES ($1, 'introdb', 'movie:1', 'r1', 'hit', now(), now() + interval '30 days', NULL, NULL),
		       ($1, 'other', 'movie:1', 'r1', 'hit', now(), now(), gen_random_uuid(), now() + interval '2 minutes'),
		       ($1, '@population', 'movie:1', '', 'hit', now(), now(), gen_random_uuid(), now() + interval '2 minutes')`, fileID); err != nil {
		t.Fatalf("seed fetch state: %v", err)
	}

	invalidatedBefore, _ := readResetRevisitState(t, pool, fileID)

	auditCtx := WithMarkerAuditContext(ctx, MarkerAuditContext{RequestID: "reset-test"})
	reset, err := repo.ResetManualMarkers(auditCtx, fileID, nil)
	if err != nil {
		t.Fatalf("ResetManualMarkers: %v", err)
	}
	if want := []string{models.MarkerSegmentIntro, models.MarkerSegmentCredits}; !slices.Equal(reset, want) {
		t.Fatalf("reset kinds = %v, want %v", reset, want)
	}

	file, err := repo.GetByID(ctx, fileID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if file.IntroMarkersSource != nil || file.IntroStart != nil || file.CreditsMarkersSource != nil || file.CreditsStart != nil {
		t.Fatalf("after reset intro source=%v start=%v credits source=%v start=%v, want both empty",
			file.IntroMarkersSource, file.IntroStart, file.CreditsMarkersSource, file.CreditsStart)
	}
	if file.RecapStart == nil || *file.RecapStart != recapStart || file.RecapMarkersSource == nil || *file.RecapMarkersSource != models.MarkerSourceScanner {
		t.Fatalf("recap = %v from %v, want the detected recap kept", file.RecapStart, file.RecapMarkersSource)
	}

	// Neither detection nor provider sync may skip the file as settled.
	// The running pass keeps its whole-file lease.
	if invalidatedAfter, fetchDue := readResetRevisitState(t, pool, fileID); invalidatedAfter == nil ||
		(invalidatedBefore != nil && !invalidatedAfter.After(*invalidatedBefore)) || !fetchDue {
		t.Fatalf("after reset markers_invalidated_at = %v (was %v), provider fetch due = %v; want both revisited",
			invalidatedAfter, invalidatedBefore, fetchDue)
	}

	// Detection may place the intro again.
	if wrote, err := repo.UpsertMarkers(ctx, fileID, detected(61, 121)); err != nil || !wrote {
		t.Fatalf("detection after reset wrote=%v err=%v, want it written", wrote, err)
	}

	rows, err := repo.ListMarkerEditAudit(ctx, []int{fileID}, 10)
	if err != nil {
		t.Fatalf("ListMarkerEditAudit: %v", err)
	}
	var resets []string
	for _, row := range rows {
		if row.Action == "reset" {
			resets = append(resets, row.SegmentKind)
		}
	}
	slices.Sort(resets)
	if want := []string{"credits", "intro"}; !slices.Equal(resets, want) {
		t.Fatalf("reset audit rows = %v, want %v", resets, want)
	}

	// A second reset finds nothing manual left.
	if again, err := repo.ResetManualMarkers(auditCtx, fileID, nil); err != nil || len(again) != 0 {
		t.Fatalf("second reset = %v, %v; want no kinds", again, err)
	}

}

// Local detection never places or reads a recap, so resetting only a manual recap
// makes providers due without re-running the analysis of the file's season.
func TestResetManualRecapKeepsDetectionSettledDB(t *testing.T) {
	pool := newScannerTestPool(t)
	ctx := context.Background()
	repo := NewFileRepository(pool)
	folderID := seedDeadRootTestFolder(t, pool, "movies", "Marker recap reset")

	var fileID int
	if err := pool.QueryRow(ctx, `
		INSERT INTO media_files (media_folder_id, file_path, file_size, duration)
		VALUES ($1, $2, 1024, 3600)
		RETURNING id`, folderID, fmt.Sprintf("/media/marker-recap-reset-%d.mkv", folderID)).Scan(&fileID); err != nil {
		t.Fatalf("seed file: %v", err)
	}
	one, recapStart, recapEnd := 1.0, 0.0, 45.0
	manual := MarkerUpdate{MarkersSource: models.MarkerSourceManual, MarkersConfidence: &one, MarkersAlgorithm: markers.ManualAlgorithm,
		RecapStart: &recapStart, RecapEnd: &recapEnd}
	if _, err := repo.UpsertMarkers(ctx, fileID, manual); err != nil {
		t.Fatalf("manual recap: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO marker_fetch_state (media_file_id, provider, identity_key, provider_revision, outcome, fetched_at, retry_at)
		VALUES ($1, 'introdb', 'movie:1', 'r1', 'hit', now(), now() + interval '30 days')`, fileID); err != nil {
		t.Fatalf("seed fetch state: %v", err)
	}
	invalidatedBefore, _ := readResetRevisitState(t, pool, fileID)

	if reset, err := repo.ResetManualMarkers(ctx, fileID, []string{models.MarkerSegmentRecap}); err != nil || !slices.Equal(reset, []string{models.MarkerSegmentRecap}) {
		t.Fatalf("recap reset = %v, %v; want recap", reset, err)
	}
	invalidatedAfter, fetchDue := readResetRevisitState(t, pool, fileID)
	if !fetchDue {
		t.Fatal("provider fetch not due after a recap reset")
	}
	if (invalidatedAfter == nil) != (invalidatedBefore == nil) || (invalidatedAfter != nil && !invalidatedAfter.Equal(*invalidatedBefore)) {
		t.Fatalf("markers_invalidated_at = %v after a recap reset, was %v; want it unchanged", invalidatedAfter, invalidatedBefore)
	}
}

// readResetRevisitState reads what makes detection and provider sync revisit
// a file: its markers_invalidated_at, and whether every provider fetch is due
// with no lease that a completing fetch could use to push its deadline back
// while a whole-file pass in flight keeps its lease.
func readResetRevisitState(t *testing.T, pool *pgxpool.Pool, fileID int) (*time.Time, bool) {
	t.Helper()
	var invalidatedAt *time.Time
	var fetchDue bool
	if err := pool.QueryRow(context.Background(), `
		SELECT f.markers_invalidated_at, COALESCE(bool_and(CASE WHEN s.provider = '@population'
			THEN s.lease_token IS NOT NULL ELSE s.retry_at <= now() AND s.lease_token IS NULL END), false)
		FROM media_files f LEFT JOIN marker_fetch_state s ON s.media_file_id = f.id
		WHERE f.id = $1 GROUP BY f.id`, fileID).Scan(&invalidatedAt, &fetchDue); err != nil {
		t.Fatalf("read revisit state: %v", err)
	}
	return invalidatedAt, fetchDue
}
