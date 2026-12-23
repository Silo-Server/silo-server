package handlers

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/database/workpoll"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/watchtogether"
)

type partyFixtureRoom struct{ state watchtogether.Snapshot }

func (r *partyFixtureRoom) Snapshot(context.Context, string, int, string) (watchtogether.Snapshot, error) {
	return r.state, nil
}

func partyFixture(t *testing.T) (*PlaybackHandler, *partyFixtureRoom, playback.StartRequestV3) {
	t.Helper()
	h := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0), testPlaybackFileResolver{file: v3HandlerFixtureFile(t)})
	h.SettingsRepo = &mutablePlaybackSettingsV3{values: map[string]string{}}
	h.ItemAccess = allowAllPlaybackItemAccess{}
	h.AdminStore = &lifecycleTestStore{}
	h.EventsHub, h.LifecycleViews, h.LifecycleEncoder = evt.NewHub("party", nil), lifecycleTestViews{}, lifecycleTestEncoder{}
	h.WatchScrobbler = &recordingPlaybackWatchScrobbler{}
	room := &partyFixtureRoom{state: watchtogether.Snapshot{
		RoomID: "room", Phase: watchtogether.RoomPhasePlaying, PlaybackState: watchtogether.RoomPlaybackStateWaiting, SelectionRevision: 3, SelectedFileID: new(42),
		UpNext: &watchtogether.UpNext{TransitionID: "advance"}, Members: []watchtogether.MemberSummary{{UserID: 1, ProfileID: "profile-1", Connected: true}},
	}}
	h.WatchPartyRooms = room
	req := v3HandlerStartRequest()
	req.WatchPartyPreparation = &playback.WatchPartyPreparationV3{RoomID: "room", TransitionID: "advance"}
	return h, room, req
}

// An unavailable countdown must never silently turn a preparation into
// ordinary playback and record an unwatched episode.
func TestPreparationRequiresLiveRoom(t *testing.T) {
	h, room, req := partyFixture(t)
	for _, bad := range []func(){
		func() { room.state.UpNext.TransitionID = "stale" },
		func() { room.state.UpNext.TransitionID = "advance"; room.state.Members[0].Connected = false },
		func() { room.state.Members[0].Connected = true; room.state.SelectedFileID = new(99) },
		func() { h.WatchPartyRooms = nil },
	} {
		bad()
		_, err := h.startPlaybackV2ForTest(t, req)
		assertPlaybackOperationError(t, err, http.StatusConflict, "conflict")
	}
}

// Exercise both ways a prepared player starts and every end that could
// otherwise leave a provider stop, history or a live slot for a canceled play.
func TestWatchPartyPreparedSession(t *testing.T) {
	for _, action := range []string{"first frame", "progress", "host cancel", "client stop", "expiry", "abort", "abandoned"} {
		t.Run(action, func(t *testing.T) {
			ctx := newAuthorizedPlaybackContext()
			h, room, req := partyFixture(t)
			caller := PlaybackCaller{UserID: 1, ProfileID: "profile-1", InstallationID: serviceInstallation}
			admin := h.AdminStore.(*lifecycleTestStore)
			notices := h.WatchScrobbler.(*recordingPlaybackWatchScrobbler)
			id, session := startPreparingParty(t, ctx, h, room, req, caller)
			var err error
			stopped := func() PlaybackMutationView {
				t.Helper()
				view, err := h.StopPlaybackV2(ctx, caller, id, PlaybackStopCommand{Sequence: 2, Position: new(10.0), StopID: uuid.NewString()})
				if err != nil {
					t.Fatal(err)
				}
				return view
			}
			switch action {
			case "first frame", "progress":
				room.state.UpNext = nil
				room.state.PlaybackState = watchtogether.RoomPlaybackStatePlaying
				room.state.AnchorUpdatedAt = time.Now().Add(-time.Second).Format(time.RFC3339Nano)
				if action == "first frame" {
					if err = h.ActivateWatchParty(ctx, "room", 1, "profile-1", id); err != nil {
						t.Fatal(err)
					}
				}
				if _, err = h.ApplyProgressV2(ctx, caller, id, PlaybackProgressCommand{Sequence: 1, Position: 5}); err != nil {
					t.Fatal(err)
				}
				if err = h.ActivateWatchParty(ctx, "room", 1, "profile-1", id); err != nil {
					t.Fatal(err)
				}
				h.waitForPlaybackStartSideEffectsV3(ctx, id)
				h.CancelWatchPartyPreparations(ctx, "room", "advance")
				if live, err := h.sessionMgr.GetSession(id); err != nil || live.PreparingParty || live.IsPaused {
					t.Fatalf("session was not released: %v", err)
				}
				if admin.seq != 1 || len(notices.starts) != 1 {
					t.Fatalf("starts = %d, notices = %d", admin.seq, len(notices.starts))
				}
				assertPartyPlayEnded(t, stopped(), admin, notices)
				return
			case "host cancel":
				h.CancelWatchPartyPreparations(ctx, "room", "advance")
			case "client stop":
				if v := stopped(); v.Accepted != nil {
					t.Fatalf("accepted unplayed final position: %+v", v)
				}
			case "abandoned":
				h.cancelPreparations(ctx, "", "", time.Now().Add(time.Minute))
			case "expiry":
				if err = h.sessionMgr.StopSession(id); err != nil {
					t.Fatal(err)
				}
				h.expireSessionCopy(ctx, session)
			case "abort":
				if err = h.abortPlaybackSession(ctx, session); err != nil {
					t.Fatal(err)
				}
			}
			if _, err = h.sessionMgr.GetSession(id); !errors.Is(err, playback.ErrSessionNotFound) {
				t.Fatal("canceled session still has a slot")
			}
			if v := stopped(); v.HistoryID != "" || v.Accepted != nil || v.Outcome != PlaybackOutcomeReplayed {
				t.Fatalf("canceled stop replay: %+v", v)
			}
			if admin.seq != 0 || len(admin.history)+len(notices.starts)+len(notices.pauses)+len(notices.stops) != 0 {
				t.Fatal("recorded history or notified providers for unplayed episode")
			}
		})
	}
}

func assertPartyPlayEnded(t *testing.T, v PlaybackMutationView, admin *lifecycleTestStore, notices *recordingPlaybackWatchScrobbler) {
	t.Helper()
	if v.Outcome != PlaybackOutcomeStopped || v.Accepted == nil || len(notices.stops) != 1 || len(admin.history) != 1 {
		t.Fatalf("normal stop: %+v, notices %d, history %d", v, len(notices.stops), len(admin.history))
	}
}

func startPreparingParty(t *testing.T, ctx context.Context, h *PlaybackHandler, room *partyFixtureRoom, req playback.StartRequestV3, caller PlaybackCaller) (string, *playback.Session) {
	t.Helper()
	admin := h.AdminStore.(*lifecycleTestStore)
	notices := h.WatchScrobbler.(*recordingPlaybackWatchScrobbler)
	start, err := h.startPlaybackV2ForTest(t, req)
	if err != nil || start.PlaybackPlan == nil {
		t.Fatalf("preparation: %v", err)
	}
	id := start.SessionID
	room.state.AttachedSessionID = id
	session, err := h.sessionMgr.GetSession(id)
	if err != nil || !session.IsPaused || !session.PreparingParty {
		t.Fatalf("prepared player did not hold: %v", err)
	}
	duplicate, err := h.startPlaybackV2ForTest(t, req)
	if err != nil || duplicate.SessionID != id {
		t.Fatalf("retry %s: %v", duplicate.SessionID, err)
	}
	if err = h.ActivateWatchParty(ctx, "room", 1, "profile-1", id); !errors.Is(err, errPartyNotPlaying) {
		t.Fatalf("early start: %v", err)
	}
	sample := PlaybackProgressCommand{Sequence: 1, Position: 5}
	if _, err = h.ApplyProgressV2(ctx, caller, id, sample); err != nil {
		t.Fatal(err)
	}
	r, err := h.PlanStoreV3.GetAttempt(ctx, id)
	if err != nil || r.LastSample != nil || r.PartyPreparationRevision != 3 {
		t.Fatalf("progress during countdown persisted: %v", err)
	}
	h.waitForPlaybackStartSideEffectsV3(ctx, id)
	if admin.seq != 0 || len(notices.starts) > 0 {
		t.Fatal("announced before release")
	}

	return id, session
}

// A viewer can open its stream and send the first frame to different API
// nodes. The node serving the bytes must release its local copy without
// repeating the winning node's lifecycle or provider notice.
func TestWatchPartyPreparationAcrossReplicas(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		ctx := newAuthorizedPlaybackContext()
		owner, room, req := partyFixture(t)
		remote, _, _ := partyFixture(t)
		remote.PlanStoreV3, remote.WatchPartyRooms = owner.PlanStoreV3, room
		store, ok := owner.PlanStoreV3.(partyPreparationStore)
		if !ok {
			t.Fatal("missing preparation store")
		}
		caller := PlaybackCaller{UserID: 1, ProfileID: "profile-1", InstallationID: serviceInstallation}
		id, _ := startPreparingParty(t, ctx, owner, room, req, caller)
		if cancel {
			remote.CancelWatchPartyPreparations(ctx, "room", "advance")
		} else {
			room.state.UpNext = nil
			room.state.PlaybackState = watchtogether.RoomPlaybackStatePlaying
			room.state.AnchorUpdatedAt = time.Now().Add(-time.Second).Format(time.RFC3339Nano)
			if err := remote.ActivateWatchParty(ctx, "room", 1, "profile-1", id); err != nil {
				t.Fatal(err)
			}
			remote.waitForPlaybackStartSideEffectsV3(ctx, id)
		}
		owner.reconcilePartyPreparations(ctx, store)
		live, err := owner.sessionMgr.GetSession(id)
		if cancel {
			if !errors.Is(err, playback.ErrSessionNotFound) {
				t.Fatalf("remote cancel retained a local slot: %v", err)
			}
		} else if err != nil || live.PreparingParty || live.IsPaused {
			t.Fatalf("remote release left the slot paused: %v", err)
		}
		ownerNotices := owner.WatchScrobbler.(*recordingPlaybackWatchScrobbler)
		remoteNotices := remote.WatchScrobbler.(*recordingPlaybackWatchScrobbler)
		wantStarts := 1
		if cancel {
			wantStarts = 0
		}
		if len(ownerNotices.starts) != 0 || len(remoteNotices.starts) != wantStarts {
			t.Fatalf("remote cancellation %v, owner starts %d, remote starts %d", cancel, len(ownerNotices.starts), len(remoteNotices.starts))
		}
	}
}

func TestReconstructedWatchPartyPreparation(t *testing.T) {
	ctx := newAuthorizedPlaybackContext()
	owner, room, req := partyFixture(t)
	rebuilt, _, _ := partyFixture(t)
	rebuilt.PlanStoreV3 = owner.PlanStoreV3
	caller := PlaybackCaller{UserID: 1, ProfileID: "profile-1", InstallationID: serviceInstallation}
	id, _ := startPreparingParty(t, ctx, owner, room, req, caller)
	card := playback.RecipeCard{SessionID: id, UserID: 1, ProfileID: "profile-1", MediaFileID: 42, PlayMethod: playback.PlayRemux}
	session := rebuilt.tm.ReconstructSession(ctx, id, 1, card)
	if session == nil || !session.PreparingParty || !session.IsPaused {
		t.Fatal("reconstructed preparation appeared as an active play")
	}
	owner.CancelWatchPartyPreparations(ctx, "room", "advance")
	store, ok := rebuilt.PlanStoreV3.(partyPreparationStore)
	if !ok {
		t.Fatal("missing preparation store")
	}
	rebuilt.reconcilePartyPreparations(ctx, store)
	if _, err := rebuilt.sessionMgr.GetSession(id); !errors.Is(err, playback.ErrSessionNotFound) {
		t.Fatalf("reconstructed slot survived cancellation: %v", err)
	}
}

type partyCleanupStore struct {
	noopPlaybackAdminStore
	recordingRecipeCardStoreV3
	deletedSession string
	deletedRecipe  string
}

func (s *partyCleanupStore) Delete(ctx context.Context, id string) error {
	if _, bounded := ctx.Deadline(); bounded && ctx.Err() == nil {
		s.deletedRecipe = id
	}
	return ctx.Err()
}

func (s *partyCleanupStore) DeleteSession(ctx context.Context, sessionID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, ok := ctx.Deadline(); !ok {
		return errors.New("unbounded preparation cleanup")
	}
	s.deletedSession = sessionID
	return nil
}

// The room and attempt have already committed their stops. A caller losing
// its connection or a sweep running out of time cannot leave a live slot.
func TestStoppedPreparationCleansUpAfterCallerCancellation(t *testing.T) {
	h, _, req := partyFixture(t)
	start, err := h.startPlaybackV2ForTest(t, req)
	if err != nil {
		t.Fatal(err)
	}
	store := h.PlanStoreV3.(partyPreparationStore)
	ids, err := store.CancelWatchPartyPreparations(t.Context(), "room", "advance", time.Time{})
	if err != nil || len(ids) != 1 || ids[0] != start.SessionID {
		t.Fatalf("seal attempt: %v %v", ids, err)
	}
	cleanup := new(partyCleanupStore)
	h.AdminStore, h.SessionRecipeStore = cleanup, cleanup
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err = h.discardPartyPreparation(ctx, start.SessionID); err != nil {
		t.Error(err)
	}
	if cleanup.deletedRecipe != start.SessionID {
		t.Error("the playback recipe was not retired with a live bounded context")
	}
	if _, err = h.sessionMgr.GetSession(start.SessionID); !errors.Is(err, playback.ErrSessionNotFound) || cleanup.deletedSession != start.SessionID {
		t.Fatalf("stopped preparation survived cleanup: %v, deleted %q", err, cleanup.deletedSession)
	}
}

// changesStore counts the sweeps that ask about held preparations.
type changesStore struct {
	*playback.MemoryPlanStoreV3
	asked atomic.Int32
}

func (s *changesStore) PartyPreparationChanges(context.Context, []string) ([]playback.PartyPreparationChange, error) {
	s.asked.Add(1)
	return nil, nil
}

// The shared queue poller can miss a preparation another server activates
// between two checks. The server that holds the stream keeps asking about it
// at the sweep's own pace, from the moment it holds it.
func TestPreparationSweepRunsForAHeldStreamWithoutASignal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &changesStore{MemoryPlanStoreV3: playback.NewMemoryPlanStoreV3()}
		h := NewPlaybackHandler(playback.NewSessionManager(0, 0))
		h.PlanStoreV3 = store
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		h.StartPartyPreparationSweep(ctx, &workpoll.Poller{}) // never signals
		time.Sleep(time.Minute)                               //nolint:forbidigo // synctest's fake clock lets the sweep settle.
		h.trackPartyPreparation(uuid.NewString())
		time.Sleep(5 * partyPreparationSweepInterval) //nolint:forbidigo // synctest's fake clock drives the sweep.
		synctest.Wait()
		if asked := store.asked.Load(); asked < 5 {
			t.Fatalf("asked about the held stream %d times in five intervals", asked)
		}
	})
}
