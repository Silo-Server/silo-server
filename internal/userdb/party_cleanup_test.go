package userdb

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

type cleanupDelivery struct {
	user    int
	profile string
	items   []string
	at      time.Time
}

type partyCleanupProbe chan cleanupDelivery

func (probe partyCleanupProbe) PurgeProfile(ctx context.Context, user int, profile string) error {
	return probe.deliver(ctx, cleanupDelivery{user: user, profile: profile})
}
func (probe partyCleanupProbe) RemoveHistoryItems(ctx context.Context, user int, profile string, items []string, at time.Time) error {
	return probe.deliver(ctx, cleanupDelivery{user, profile, items, at})
}
func (probe partyCleanupProbe) deliver(ctx context.Context, delivery cleanupDelivery) error {
	if probe == nil {
		return errors.New("simulated PostgreSQL outage")
	}
	select {
	case probe <- delivery:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// A cold restart must drain both mutations without the deleted profile ever
// opening the app again. The removal cutoff must survive replay exactly.
func TestSQLitePartyCleanupSurvivesRestart(t *testing.T) {
	cfg := PoolConfig{DataDir: t.TempDir()}
	ctx := t.Context()
	provider := NewSQLiteProvider(NewUserDBPool(cfg)).WithPartyCleanup(ctx, partyCleanupProbe(nil))
	store, err := provider.ForUser(ctx, 27)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"host", "guest"} {
		if err := store.CreateProfile(ctx, userstore.Profile{ID: id, Name: id}); err != nil {
			t.Fatal(err)
		}
	}
	at := time.Now().UTC().Truncate(time.Microsecond)
	if err := store.RemoveHistoryWithBookmarks(ctx, "guest", []string{"visible"}, []string{"visible", "fileless"}, at); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DeleteProfile(ctx, "host"); err != nil {
		t.Fatal(err)
	}
	if err := provider.Close(); err != nil {
		t.Fatal(err)
	}

	probe := make(partyCleanupProbe, 4)
	restarted := NewSQLiteProvider(NewUserDBPool(cfg)).WithPartyCleanup(ctx, probe)
	t.Cleanup(func() { _ = restarted.Close() })
	wait, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var removed, purged bool
	for !removed || !purged {
		select {
		case got := <-probe:
			switch {
			case got.user == 27 && got.profile == "host" && got.items == nil:
				purged = true
			case got.user == 27 && got.profile == "guest" && got.at.Equal(at) && slices.Equal(got.items, []string{"visible", "fileless"}):
				removed = true
			default:
				t.Fatalf("unexpected cleanup %+v", got)
			}
		case <-wait.Done():
			t.Fatalf("restart missed cleanup: removed=%t, purged=%t", removed, purged)
		}
	}
}
