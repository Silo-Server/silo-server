package scanner

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/markers"
	"github.com/Silo-Server/silo-server/internal/models"
)

// Online marker reads skip the file lease when MarkerUpdateChanges says a
// write would store nothing new, so it must answer as UpsertMarkers does for
// the same row. A field the writer reads but the check does not would let
// reads skip writes the file needs.
func TestMarkerUpdateChangesAgreesWithUpsertMarkersDB(t *testing.T) {
	pool := newScannerTestPool(t)
	ctx := context.Background()
	folderID := seedDeadRootTestFolder(t, pool, "tv", "Marker update changes")
	var fileID int
	if err := pool.QueryRow(ctx, `
		INSERT INTO media_files (media_folder_id, file_path, file_size, duration, season_number, episode_number)
		VALUES ($1, $2, 1024, 2400, 1, 2)
		RETURNING id`, folderID, fmt.Sprintf("/media/marker-update-changes-%d.mkv", folderID)).Scan(&fileID); err != nil {
		t.Fatalf("seed file: %v", err)
	}
	repo := NewFileRepository(pool)
	const provider, other = "plugin:1:markers", "plugin:2:markers"
	online := func(confidence float64, found ...markers.Marker) MarkerUpdate {
		for i := range found {
			found[i].SourceClass, found[i].ProviderID, found[i].Algorithm = models.MarkerSourcePlugin, provider, "consensus:v1"
			if found[i].Confidence == 0 {
				found[i].Confidence = confidence
			}
		}
		return MarkerUpdateFromPayload(markers.BuildUpdatePayload(markers.Result{
			SourceClass: models.MarkerSourceOnline, RefreshedProviders: []string{provider}, Markers: found,
		}))
	}
	intro := markers.Marker{Kind: markers.MarkerKindIntro, Start: 30 * time.Second, End: 90 * time.Second}
	credits := markers.Marker{Kind: markers.MarkerKindCredits, Start: 2300 * time.Second, End: 2390 * time.Second}
	steps := []struct {
		name   string
		update MarkerUpdate
	}{
		{"first answer", online(0.8, intro, credits)},
		{"same answer", online(0.8, intro, credits)},
		{"new confidence", online(0.9, intro, credits)},
		{"credits withdrawn", online(0.9, intro)},
		{"absent credits", online(0.9, intro, markers.Marker{Kind: markers.MarkerKindCredits, Absent: true})},
		{"same absent credits", online(0.9, intro, markers.Marker{Kind: markers.MarkerKindCredits, Absent: true})},
		{"manual intro", MarkerUpdate{IntroStart: floatPtr(20), IntroEnd: floatPtr(80), MarkersSource: models.MarkerSourceManual}},
		{"answer under the manual intro", online(0.9, intro, markers.Marker{Kind: markers.MarkerKindCredits, Absent: true})},
		{"another provider's recap", MarkerUpdateFromPayload(markers.BuildUpdatePayload(markers.Result{
			SourceClass: models.MarkerSourceOnline, RefreshedProviders: []string{other},
			Markers: []markers.Marker{{Kind: markers.MarkerKindRecap, Start: 0, End: 20 * time.Second, Confidence: 0.7,
				SourceClass: models.MarkerSourcePlugin, ProviderID: other}},
		}))},
		{"lower local credits", MarkerUpdate{CreditsStart: floatPtr(2310), CreditsEnd: floatPtr(2395), MarkersSource: models.MarkerSourceScanner,
			MarkersAlgorithm: "chromaprint:v4", MarkersConfidence: floatPtr(0.95)}},
	}
	for _, step := range steps {
		file, err := repo.GetByID(ctx, fileID)
		if err != nil {
			t.Fatalf("%s: load: %v", step.name, err)
		}
		changes, err := MarkerUpdateChanges(file, step.update)
		if err != nil {
			t.Fatalf("%s: MarkerUpdateChanges: %v", step.name, err)
		}
		wrote, err := repo.UpsertMarkers(ctx, fileID, step.update)
		if err != nil {
			t.Fatalf("%s: UpsertMarkers: %v", step.name, err)
		}
		if changes != wrote {
			t.Fatalf("%s: MarkerUpdateChanges=%v, UpsertMarkers wrote=%v", step.name, changes, wrote)
		}
	}
}
