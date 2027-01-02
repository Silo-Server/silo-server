package autoscan

import (
	"slices"
	"testing"
	"time"
)

// A source that uses up the task's max runtime ends the cycle before the
// sources after it are polled, so the next cycle must reach those first.
func TestListEnabledSourcesLongestWaitingFirstDB(t *testing.T) {
	ctx, repo, slow, _ := newSourceMarkerDBTest(t)
	create := func(label string) Source {
		src, err := repo.CreateSource(ctx, Source{
			PluginID: slow.PluginID, CapabilityID: slow.CapabilityID, ConnectionID: slow.ConnectionID,
			Enabled: true, DeliveryMode: DeliveryModePoll, Label: label,
		})
		if err != nil {
			t.Fatalf("create %s source: %v", label, err)
		}
		t.Cleanup(func() { _ = repo.DeleteSource(ctx, src.ID) })
		return src
	}
	waiting, neverRun := create("waiting"), create("never run")
	now := time.Now()
	for id, ranAt := range map[string]time.Time{slow.ID: now, waiting.ID: now.Add(-time.Hour)} {
		if _, err := repo.pool.Exec(ctx, `UPDATE autoscan_sources SET last_run_at = $2 WHERE id = $1`, id, ranAt); err != nil {
			t.Fatalf("set last_run_at: %v", err)
		}
	}

	sources, err := repo.ListEnabledSources(ctx)
	if err != nil {
		t.Fatalf("ListEnabledSources: %v", err)
	}
	want := []string{neverRun.ID, waiting.ID, slow.ID}
	var got []string
	for _, src := range sources {
		if slices.Contains(want, src.ID) {
			got = append(got, src.ID)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("source order = %v, want never run, waiting, slow = %v", got, want)
	}
}
