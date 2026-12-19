package notifications

import (
	"context"
	"testing"

	"github.com/Silo-Server/silo-server/internal/userdb"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// The onboarding handler reaches the backing store through this decorator,
// so every onboarding method it probes for must survive the wrap.
func TestWrappedStoreKeepsOnboardingTasks(t *testing.T) {
	store := userdb.NewSQLiteUserStore(openUserDB(t))
	if err := store.CreateProfile(t.Context(), userstore.Profile{ID: "p1", Name: "One"}); err != nil {
		t.Fatal(err)
	}
	provider := WrapUserStoreProvider(preferenceTransactionTestProvider{store: store}, &System{})
	wrapped, err := provider.ForUser(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	tasks, ok := wrapped.(interface {
		ListOnboardingTasks(context.Context, string) ([]userstore.OnboardingTask, error)
		SaveOnboardingTask(context.Context, userstore.OnboardingTask, int) (*userstore.OnboardingTask, error)
	})
	if !ok {
		t.Fatalf("%T drops the onboarding task methods", wrapped)
	}
	if _, err := tasks.SaveOnboardingTask(t.Context(), userstore.OnboardingTask{ProfileID: "p1", TaskID: "favorites", State: "answered", UpdatedAt: "t"}, 0); err != nil {
		t.Fatal(err)
	}
	if got, err := tasks.ListOnboardingTasks(t.Context(), "p1"); err != nil || len(got) != 1 {
		t.Fatalf("tasks through the wrapper = %+v, %v", got, err)
	}
}
