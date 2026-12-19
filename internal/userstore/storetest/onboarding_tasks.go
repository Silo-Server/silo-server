package storetest

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// RunOnboardingTasks verifies that a stored onboarding task never moves to a
// weaker state, that tips are kept per surface, that one profile's tasks
// never show on another, and that deleting a profile removes its tasks.
func RunOnboardingTasks(t *testing.T, newStore func(*testing.T) userstore.UserStore) {
	ctx := t.Context()
	base := newStore(t)
	store, ok := base.(interface {
		ListOnboardingTasks(context.Context, string) ([]userstore.OnboardingTask, error)
		SaveOnboardingTask(context.Context, userstore.OnboardingTask, int) (*userstore.OnboardingTask, error)
	})
	if !ok {
		t.Fatalf("%T does not store onboarding tasks", base)
	}
	for _, id := range []string{"a", "b"} {
		if err := base.CreateProfile(ctx, userstore.Profile{ID: id, Name: id}); err != nil {
			t.Fatal(err)
		}
	}
	save := func(profileID, taskID, scope, state, surface, at string) userstore.OnboardingTask {
		t.Helper()
		got, err := store.SaveOnboardingTask(ctx, userstore.OnboardingTask{ProfileID: profileID, TaskID: taskID, Scope: scope, State: state, Surface: surface, UpdatedAt: at}, 0)
		if err != nil {
			t.Fatalf("save %s %s: %v", taskID, state, err)
		}
		return *got
	}
	want := func(got userstore.OnboardingTask, state, surface, at string) {
		t.Helper()
		if got.State != state || got.Surface != surface || got.UpdatedAt != at {
			t.Fatalf("task %s = %+v, want state %s surface %q updated %s", got.TaskID, got, state, surface, at)
		}
	}

	// The TV defers preferences; the web answers them; a later deferral
	// or dismissal from either keeps the answer and its time.
	want(save("a", "playback_preferences", "", "deferred", "tv", "t1"), "deferred", "tv", "t1")
	want(save("a", "playback_preferences", "", "answered", "web", "t2"), "answered", "web", "t2")
	want(save("a", "playback_preferences", "", "deferred", "tv", "t3"), "answered", "web", "t2")
	want(save("a", "playback_preferences", "", "dismissed", "phone", "t4"), "answered", "web", "t2")
	want(save("a", "playback_preferences", "", "answered", "phone", "t5"), "answered", "web", "t2")
	// Dismissed beats deferred, and answering later still counts.
	want(save("a", "favorites", "", "dismissed", "", "t1"), "dismissed", "", "t1")
	want(save("a", "favorites", "", "deferred", "", "t2"), "dismissed", "", "t1")
	want(save("a", "favorites", "", "answered", "web", "t3"), "answered", "web", "t3")
	// A tip is remembered per surface.
	want(save("a", "tip.x", "web", "dismissed", "web", "t1"), "dismissed", "web", "t1")
	want(save("a", "tip.x", "phone", "deferred", "phone", "t2"), "deferred", "phone", "t2")

	tasks, err := store.ListOnboardingTasks(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 4 {
		t.Fatalf("profile a tasks = %+v, want 4", tasks)
	}
	other, err := store.ListOnboardingTasks(ctx, "b")
	if err != nil || len(other) != 0 {
		t.Fatalf("profile b tasks = %+v, err %v; another profile's tasks leaked", other, err)
	}
	want(save("b", "playback_preferences", "", "deferred", "tv", "t9"), "deferred", "tv", "t9")

	// A profile that is gone takes no task.
	if _, err := store.SaveOnboardingTask(ctx, userstore.OnboardingTask{ProfileID: "gone", TaskID: "favorites", State: "answered", UpdatedAt: "t"}, 0); !errors.Is(err, userstore.ErrOnboardingProfileGone) {
		t.Fatalf("task for a missing profile: err = %v, want ErrOnboardingProfileGone", err)
	}

	// Concurrent new tips are admitted against the limit one at a time: with
	// one free slot, exactly one of them is stored. Rewriting a stored tip is
	// never refused.
	const limit, web = 3, "web"
	for _, name := range []string{"tip.p", "tip.q"} {
		save("b", name, web, "dismissed", web, "t1")
	}
	var wg sync.WaitGroup
	results := make(chan error, 8)
	for i := range 8 {
		wg.Go(func() {
			_, err := store.SaveOnboardingTask(ctx, userstore.OnboardingTask{ProfileID: "b", TaskID: fmt.Sprintf("tip.n%d", i), Scope: web, State: "dismissed", Surface: web, UpdatedAt: "t2"}, limit)
			results <- err
		})
	}
	wg.Wait()
	close(results)
	stored := 0
	for err := range results {
		switch {
		case err == nil:
			stored++
		case !errors.Is(err, userstore.ErrOnboardingTipLimit):
			t.Fatalf("concurrent tip write: %v", err)
		}
	}
	if stored != 1 {
		t.Fatalf("%d concurrent new tips stored with one free slot, want 1", stored)
	}
	if _, err := store.SaveOnboardingTask(ctx, userstore.OnboardingTask{ProfileID: "b", TaskID: "tip.p", Scope: web, State: "answered", Surface: web, UpdatedAt: "t3"}, limit); err != nil {
		t.Fatalf("rewriting a stored tip at the limit: %v", err)
	}
	if tasks, err := store.ListOnboardingTasks(ctx, "b"); err != nil || len(tasks) != 1+limit {
		t.Fatalf("profile b tasks = %d, err %v; want the preference and %d tips", len(tasks), err, limit)
	}

	if _, err := base.DeleteProfile(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if tasks, err := store.ListOnboardingTasks(ctx, "a"); err != nil || len(tasks) != 0 {
		t.Fatalf("deleted profile's tasks = %+v, err %v", tasks, err)
	}
	if tasks, err := store.ListOnboardingTasks(ctx, "b"); err != nil || len(tasks) != 1+limit {
		t.Fatalf("profile b tasks after deleting a = %+v, err %v", tasks, err)
	}
}
