package tasks

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/chapterthumbs"
)

// fakeOriginalsPage is one scripted cleaner page.
type fakeOriginalsPage struct {
	stats chapterthumbs.OriginalsCleanupStats
	next  string
	err   error
}

// fakeOriginalsCleaner returns scripted pages and records the token each page
// started from. locked makes Exclusive report another holder.
type fakeOriginalsCleaner struct {
	pages  []fakeOriginalsPage
	tokens []string
	locked bool
	inLock bool
}

func (f *fakeOriginalsCleaner) Exclusive(_ context.Context, fn func() error) (bool, error) {
	if f.locked {
		return false, nil
	}
	f.inLock = true
	defer func() { f.inLock = false }()
	return true, fn()
}

func (f *fakeOriginalsCleaner) Page(_ context.Context, token string) (chapterthumbs.OriginalsCleanupStats, string, error) {
	if !f.inLock {
		panic("Page called without holding the cleanup lock")
	}
	i := len(f.tokens)
	f.tokens = append(f.tokens, token)
	p := f.pages[i]
	return p.stats, p.next, p.err
}

var chapterOriginalsArmed = time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC)

func chapterOriginalsTask(t *testing.T, cleaner *fakeOriginalsCleaner, start *chapterOriginalsCheckpoint) (*CleanupChapterThumbnailOriginalsTask, *fakeSettingsStore) {
	t.Helper()
	store := &fakeSettingsStore{values: map[string]string{}}
	if start != nil {
		encoded, err := json.Marshal(start)
		if err != nil {
			t.Fatal(err)
		}
		store.values[ChapterThumbnailOriginalsCleanupKey] = string(encoded)
	}
	task := NewCleanupChapterThumbnailOriginalsTask(cleaner, store, "store")
	task.now = func() time.Time { return chapterOriginalsArmed.Add(2 * chapterOriginalsGrace) }
	return task, store
}

// armed is a checkpoint whose grace period has passed.
func armed(cp chapterOriginalsCheckpoint) *chapterOriginalsCheckpoint {
	cp.Identity = "store"
	cp.ArmedAt = chapterOriginalsArmed
	return &cp
}

func savedChapterOriginalsCheckpoint(t *testing.T, store *fakeSettingsStore) chapterOriginalsCheckpoint {
	t.Helper()
	var saved chapterOriginalsCheckpoint
	if err := json.Unmarshal([]byte(store.values[ChapterThumbnailOriginalsCleanupKey]), &saved); err != nil {
		t.Fatalf("checkpoint unreadable: %v", err)
	}
	return saved
}

func TestCleanupChapterThumbnailOriginalsWaitsOutTheGraceBeforeDeleting(t *testing.T) {
	cleaner := &fakeOriginalsCleaner{pages: []fakeOriginalsPage{{stats: chapterthumbs.OriginalsCleanupStats{Deleted: 4}}}}
	task, store := chapterOriginalsTask(t, cleaner, nil)
	first := chapterOriginalsArmed
	task.now = func() time.Time { return first }

	// The first run only arms the cleanup.
	if err := task.Execute(t.Context(), &fakeProgress{}); err != nil {
		t.Fatal(err)
	}
	if len(cleaner.tokens) != 0 {
		t.Fatal("the first run deleted before the grace period")
	}
	if saved := savedChapterOriginalsCheckpoint(t, store); !saved.ArmedAt.Equal(first) || saved.Done {
		t.Fatalf("checkpoint = %+v, want armed at the first run", saved)
	}

	// A restart inside the grace period does not reset or skip the wait.
	task.now = func() time.Time { return first.Add(chapterOriginalsGrace - time.Minute) }
	if err := task.Execute(t.Context(), &fakeProgress{}); err != nil {
		t.Fatal(err)
	}
	if len(cleaner.tokens) != 0 {
		t.Fatal("a run inside the grace period deleted")
	}
	if saved := savedChapterOriginalsCheckpoint(t, store); !saved.ArmedAt.Equal(first) {
		t.Fatalf("armed_at = %v, want it kept at %v", saved.ArmedAt, first)
	}

	task.now = func() time.Time { return first.Add(chapterOriginalsGrace) }
	if err := task.Execute(t.Context(), &fakeProgress{}); err != nil {
		t.Fatal(err)
	}
	if len(cleaner.tokens) != 1 {
		t.Fatal("the run after the grace period did not clean")
	}
}

func TestCleanupChapterThumbnailOriginalsRearmsAfterAStorageMove(t *testing.T) {
	cleaner := &fakeOriginalsCleaner{}
	old := armed(chapterOriginalsCheckpoint{Token: "chapter-images/7/", Done: true})
	old.Identity = "old-store"
	task, store := chapterOriginalsTask(t, cleaner, old)
	if run, err := task.ShouldRun(t.Context()); err != nil || !run {
		t.Fatalf("ShouldRun on new storage = %v, %v; want true", run, err)
	}
	if err := task.Execute(t.Context(), &fakeProgress{}); err != nil {
		t.Fatal(err)
	}
	if len(cleaner.tokens) != 0 {
		t.Fatal("cleaned new storage without arming it first")
	}
	if saved := savedChapterOriginalsCheckpoint(t, store); saved.Identity != "store" || saved.Token != "" || saved.Done {
		t.Fatalf("checkpoint = %+v, want a fresh checkpoint for the new storage", saved)
	}
}
