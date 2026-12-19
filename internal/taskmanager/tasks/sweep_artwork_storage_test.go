package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/metadata"
)

type fakeSweepRunner struct {
	stats        metadata.ArtworkStorageSweepStats
	err          error
	seen         artworkSweepCheckpoint
	tracked      []string
	aliased      []string
	prefixesErr  error
	beforeReturn func()
}

func (f *fakeSweepRunner) Prefixes(context.Context) ([]string, []string, error) {
	return f.tracked, f.aliased, f.prefixesErr
}

func (f *fakeSweepRunner) SweepPrefix(_ context.Context, prefix, token string, _ int) (metadata.ArtworkStorageSweepStats, error) {
	f.seen = artworkSweepCheckpoint{Prefix: prefix, Token: token}
	if f.beforeReturn != nil {
		f.beforeReturn()
	}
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

func TestSweepArtworkStoragePersistsProgressBeforeUnsafePage(t *testing.T) {
	runner := &fakeSweepRunner{stats: metadata.ArtworkStorageSweepStats{
		Skipped:   true,
		Pages:     1,
		NextToken: "tvdb/page-10",
	}}
	saved := sweepCheckpointAfter(t, artworkSweepCheckpoint{Prefix: "tvdb/", Token: "tvdb/page-9"}, runner)
	if saved.Prefix != "tvdb/" || saved.Token != "tvdb/page-10" {
		t.Fatalf("checkpoint after a later unsafe page = %+v, want completed-page progress", saved)
	}
}

func TestSweepArtworkStorageDoesNotOverwriteAnotherNodesProgress(t *testing.T) {
	const newer = `{"identity":"store","prefix":"tmdb/","token":"tmdb/page-2"}`
	store := &fakeSettingsStore{values: map[string]string{
		ArtworkStorageSweepCheckpointKey: `{"identity":"store","prefix":"local/","token":"local/page-1"}`,
	}}
	runner := &fakeSweepRunner{
		stats: metadata.ArtworkStorageSweepStats{Skipped: true, Pages: 1, NextToken: "local/page-2"},
		// Another node advances the cursor after the sweep lock is released.
		beforeReturn: func() { store.values[ArtworkStorageSweepCheckpointKey] = newer },
	}
	task := NewSweepArtworkStorageTask(runner, store, "store")
	if err := task.Execute(t.Context(), &fakeProgress{}); err != nil {
		t.Fatal(err)
	}
	if got := store.values[ArtworkStorageSweepCheckpointKey]; got != newer {
		t.Fatalf("delayed save replaced the next prefix with %s", got)
	}
}

// A sweep cycle walks the core prefixes first, then every other prefix the GC
// tracks artwork under, so a plugin's or a core fallback's prefix is walked
// without being named in code, and an older node's restart at local/ never
// skips tmdb/ or tvdb/. A prefix that stopped being tracked while the cursor
// was on it hands over to the next tracked one.
func TestSweepArtworkStorageCyclesThroughTrackedPrefixes(t *testing.T) {
	tracked := []string{"mediux/", "nfo/", "tmdb/"}
	for _, tc := range []struct {
		finished, next string
		aliased        []string
	}{
		{finished: "local/", next: "tmdb/"},
		{finished: "tvdb/", next: "mediux/"},
		{finished: "mediux/", next: "nfo/"},
		{finished: "nfo/", next: "local/"},
		{finished: "jellyfin/", next: "mediux/"},
		{finished: "zzz/", next: "local/"},
		// TMDB/ is tracked too, so on a case-insensitive filesystem tmdb/
		// would list it under the wrong spelling.
		{finished: "local/", next: "tvdb/", aliased: []string{"tmdb/"}},
		{finished: "tmdb/", next: "tvdb/", aliased: []string{"tmdb/"}},
		{finished: "tvdb/", next: "mediux/", aliased: []string{"tvdb/"}},
	} {
		runner := &fakeSweepRunner{tracked: tracked, aliased: tc.aliased, stats: metadata.ArtworkStorageSweepStats{PrefixDone: true}}
		saved := sweepCheckpointAfter(t, artworkSweepCheckpoint{Prefix: tc.finished, Token: tc.finished + "page-2"}, runner)
		if saved.Prefix != tc.next || saved.Token != "" {
			t.Errorf("after finishing %s (aliased %v) the checkpoint is %+v, want %s from its start", tc.finished, tc.aliased, saved, tc.next)
		}
	}
}

// Picking the next prefix needs the tracked ones. When that lookup fails the
// run fails and the cursor stays where the run found it, rather than jumping to
// a prefix the cycle may not hold.
func TestSweepArtworkStorageKeepsTheCheckpointWhenPrefixesFail(t *testing.T) {
	store := &fakeSettingsStore{values: map[string]string{}}
	const saved = `{"identity":"store","prefix":"mediux/","token":"mediux/page-4"}`
	store.values[ArtworkStorageSweepCheckpointKey] = saved
	runner := &fakeSweepRunner{
		stats:       metadata.ArtworkStorageSweepStats{PrefixDone: true},
		prefixesErr: errors.New("database unavailable"),
	}

	err := NewSweepArtworkStorageTask(runner, store, "store").Execute(context.Background(), &fakeProgress{})
	if err == nil {
		t.Fatal("run succeeded without the tracked prefixes")
	}
	if want := (artworkSweepCheckpoint{Prefix: "mediux/", Token: "mediux/page-4"}); runner.seen != want {
		t.Fatalf("swept from %+v, want the saved cursor %+v", runner.seen, want)
	}
	if got := store.values[ArtworkStorageSweepCheckpointKey]; got != saved {
		t.Fatalf("checkpoint = %s, want it left at %s", got, saved)
	}
}
