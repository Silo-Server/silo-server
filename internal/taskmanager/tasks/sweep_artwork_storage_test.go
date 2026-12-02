package tasks

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Silo-Server/silo-server/internal/metadata"
)

type fakeSweepRunner struct {
	stats metadata.ArtworkStorageSweepStats
	err   error
	seen  artworkSweepCheckpoint
}

func (f *fakeSweepRunner) SweepPrefix(_ context.Context, prefix, token string, _ int) (metadata.ArtworkStorageSweepStats, error) {
	f.seen = artworkSweepCheckpoint{Prefix: prefix, Token: token}
	return f.stats, f.err
}

func sweepCheckpointAfter(t *testing.T, start artworkSweepCheckpoint, runner *fakeSweepRunner) artworkSweepCheckpoint {
	t.Helper()
	store := &fakeSettingsStore{values: map[string]string{}}
	start.Identity = "store"
	encoded, err := json.Marshal(start)
	if err != nil {
		t.Fatal(err)
	}
	store.values[ArtworkStorageSweepCheckpointKey] = string(encoded)

	task := NewSweepArtworkStorageTask(runner, store, "store")
	_ = task.Execute(context.Background(), &fakeProgress{})
	if runner.seen.Prefix != start.Prefix || runner.seen.Token != start.Token {
		t.Fatalf("sweep ran from %+v, want the saved checkpoint %+v", runner.seen, start)
	}

	var saved artworkSweepCheckpoint
	if err := json.Unmarshal([]byte(store.values[ArtworkStorageSweepCheckpointKey]), &saved); err != nil {
		t.Fatalf("checkpoint unreadable: %v", err)
	}
	return saved
}

func TestSweepArtworkStorageResumesABoundedRun(t *testing.T) {
	runner := &fakeSweepRunner{stats: metadata.ArtworkStorageSweepStats{NextToken: "local/page-3"}}
	saved := sweepCheckpointAfter(t, artworkSweepCheckpoint{Prefix: "local/", Token: "local/page-1"}, runner)
	if saved.Prefix != "local/" || saved.Token != "local/page-3" {
		t.Fatalf("checkpoint after a bounded run = %+v, want local/ at local/page-3", saved)
	}
}

func TestSweepArtworkStorageLeavesTheCheckpointAloneWhenSkipped(t *testing.T) {
	runner := &fakeSweepRunner{stats: metadata.ArtworkStorageSweepStats{Skipped: true}}
	saved := sweepCheckpointAfter(t, artworkSweepCheckpoint{Prefix: "tvdb/", Token: "tvdb/page-9"}, runner)
	if saved.Prefix != "tvdb/" || saved.Token != "tvdb/page-9" {
		t.Fatalf("checkpoint after a skipped run = %+v; another node's cursor must not be overwritten", saved)
	}
}

// Mediux originals that lose their last reference outside a supersession are
// never enqueued for the revision GC, so the sweep has to walk mediux/ too.
func TestSweepArtworkStorageWalksMediux(t *testing.T) {
	runner := &fakeSweepRunner{stats: metadata.ArtworkStorageSweepStats{NextToken: "mediux/page-2"}}
	saved := sweepCheckpointAfter(t, artworkSweepCheckpoint{Prefix: "mediux/", Token: "mediux/page-1"}, runner)
	if saved.Prefix != "mediux/" || saved.Token != "mediux/page-2" {
		t.Fatalf("checkpoint after a mediux/ run = %+v, want mediux/ at mediux/page-2", saved)
	}

	seen := map[string]bool{}
	prefix := artworkSweepPrefixes[0]
	for range artworkSweepPrefixes {
		seen[prefix] = true
		prefix = nextPrefix(prefix)
	}
	if !seen["mediux/"] {
		t.Fatalf("one sweep cycle visits %v, want it to include mediux/", seen)
	}
}
