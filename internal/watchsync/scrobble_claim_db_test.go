package watchsync

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
)

func (*serviceFakeRepo) partyStore() partyScrobbleStore { return nil }

// Return the connections a pause or resume selected before a different
// worker claimed the Stop. The writes still go to PostgreSQL.
type staleScrobbleTargets struct {
	*PostgresRepository
	selected []Connection
}

func (r staleScrobbleTargets) ListScrobbleConnections(context.Context, ScrobbleEvent, bool) ([]Connection, error) {
	return r.selected, nil
}

type staleEventProvider struct {
	*orderedScrobblerStub
	setup func()
}

func (staleEventProvider) Key() string { return "trakt" }
func (p staleEventProvider) AuthMethod() string {
	if p.setup != nil {
		p.setup()
	}
	return AuthMethodAPIKey
}

func TestScrobbleStopClaimDB(t *testing.T) {
	ctx := t.Context()
	repo, conn, now := newSyncStateTestConnection(t)
	t.Run("wrapper forwards party delivery", func(t *testing.T) {
		event := ScrobbleEvent{PlaybackSessionID: uuid.NewString(), UserID: conn.UserID, ProfileID: conn.ProfileID,
			MediaItemID: testMovieMediaID, OccurredAt: now}
		if _, err := repo.pool.Exec(ctx, `INSERT INTO watch_provider_scrobble_sessions
			(playback_session_id,connection_id,media_item_id,party_provider_account_id,last_action)
			VALUES ($1,$2,$3,$4,'start')`, event.PlaybackSessionID, conn.ID, event.MediaItemID, conn.ProviderAccountID); err != nil {
			t.Fatal(err)
		}
		provider := staleEventProvider{orderedScrobblerStub: newOrderedScrobblerStub()}
		close(provider.release)
		service := NewService(struct{ Repository }{repo}, registryWith(t, provider))
		if err := service.ScrobbleStopConfirmed(ctx, event); err != nil || len(provider.started) != 1 {
			t.Fatalf("wrapped provider stop: calls=%d err=%v", len(provider.started), err)
		}
	})
	t.Run("stop during resume setup", func(t *testing.T) {
		event := ScrobbleEvent{PlaybackSessionID: uuid.NewString(), UserID: conn.UserID, ProfileID: conn.ProfileID,
			MediaItemID: testMovieMediaID, OccurredAt: now}
		provider := staleEventProvider{orderedScrobblerStub: newOrderedScrobblerStub(), setup: func() {
			_, claim, err := repo.PrepareConfirmedScrobbleStop(ctx, event, conn.ID, now.Add(-time.Minute))
			if err != nil {
				t.Error(err)
				return
			}
			if err := repo.CompleteConfirmedScrobbleStop(ctx, event.PlaybackSessionID, conn.ID, 42, "", claim, now); err != nil {
				t.Error(err)
			}
		}}
		close(provider.release)
		service := NewService(repo, registryWith(t, provider))
		if err := service.ScrobbleStart(ctx, event); err != nil {
			t.Fatal(err)
		}
		waitForScrobbleQueues(t, service)
		if len(provider.started) != 0 {
			t.Fatal("resume reached provider after confirmed stop")
		}
	})
	for _, kind := range []string{"ordinary", "party"} {
		t.Run(kind, func(t *testing.T) {
			event := ScrobbleEvent{PlaybackSessionID: uuid.NewString(), UserID: conn.UserID, ProfileID: conn.ProfileID,
				MediaItemID: testMovieMediaID, OccurredAt: now, PositionSeconds: 32}
			if err := repo.UpsertScrobbleSession(ctx, event, conn.ID, scrobbleActionStart); err != nil {
				t.Fatal(err)
			}
			if kind == "party" {
				if _, err := repo.pool.Exec(ctx, `UPDATE watch_provider_scrobble_sessions SET party_provider_account_id=$2
					WHERE playback_session_id=$1`, event.PlaybackSessionID, conn.ProviderAccountID); err != nil {
					t.Fatal(err)
				}
			}
			selected, err := repo.ListScrobbleConnections(ctx, event, false)
			if err != nil || len(selected) != 1 {
				t.Fatalf("initial selection: count=%d err=%v", len(selected), err)
			}
			_, claim, err := repo.PrepareConfirmedScrobbleStop(ctx, event, conn.ID, now.Add(-time.Minute))
			if err != nil || claim.IsZero() {
				t.Fatalf("claim stop: %v", err)
			}
			provider := staleEventProvider{orderedScrobblerStub: newOrderedScrobblerStub()}
			close(provider.release)
			service := NewService(staleScrobbleTargets{repo, selected}, registryWith(t, provider))
			late := func() {
				t.Helper()
				if err := service.ScrobblePause(ctx, event); err != nil {
					t.Fatal(err)
				}
				if err := service.ScrobbleStart(ctx, event); err != nil {
					t.Fatal(err)
				}
				waitForScrobbleQueues(t, service)
				if len(provider.started) != 0 {
					t.Error("a stale playback event reached the provider")
				}
			}
			late()
			if err := repo.CompleteConfirmedScrobbleStop(ctx, event.PlaybackSessionID, conn.ID, 42, "", claim, now); err != nil {
				t.Fatalf("recording stop after stale pause and resume: %v", err)
			}
			late()
			if state, _, err := repo.PrepareConfirmedScrobbleStop(ctx, event, conn.ID, now.Add(-time.Minute)); err != nil || state != confirmedStopAlreadySent {
				t.Fatalf("receipt lost after stale pause and resume: state=%v err=%v", state, err)
			}
		})
	}
}
