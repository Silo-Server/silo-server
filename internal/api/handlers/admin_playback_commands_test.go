package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/playback/planstore"
)

// Both plan stores keep the administrator stop mark.
var (
	_ adminStopMarker = (*playback.MemoryPlanStoreV3)(nil)
	_ adminStopMarker = (*planstore.Postgres)(nil)
)

// The wire contract for messages (docs/admin-api.md): a player's completed
// result within the documented wait makes the receipt acknowledged.
const (
	deliveryAcknowledged = "acknowledged"
)

const (
	sequencedCommandA = "11111111-1111-4111-8111-111111111111"
	sequencedCommandB = "22222222-2222-4222-8222-222222222222"
	sequencedCommandC = "33333333-3333-4333-8333-333333333333"
)

func sequencedInput(sessionID, commandID string, sequence int64, name playback.CommandName) AdminPlaybackCommandInput {
	return AdminPlaybackCommandInput{SessionID: sessionID, CommandID: commandID, Sequence: sequence, Name: name, ActorID: 2, DeadlineMS: 10}
}

// A live control lane so pause and resume are admitted.
func sequencedLane(t *testing.T, control *AdminPlaybackControlHandler, hub *playback.RealtimeHub, session *playback.Session) *adminPlaybackControlTestConn {
	t.Helper()
	conn := &adminPlaybackControlTestConn{}
	registration := hub.Register(session.ID, conn)
	if registration == nil {
		t.Fatal("expected realtime registration")
	}
	t.Cleanup(func() { hub.Unregister(registration) })
	hub.MarkReady(registration)
	if !control.playback.followControlConnection(session.ID) {
		t.Fatal("expected the session to accept a realtime connection state")
	}
	return conn
}

func TestSequencedCommandAppliesOnceAndReplays(t *testing.T) {
	control, _, hub, session := newAdminPlaybackControlTestHandler(t)
	conn := sequencedLane(t, control, hub, session)
	ctx := context.Background()

	first, err := control.Command(ctx, sequencedInput(session.ID, sequencedCommandA, 1, playback.CommandPause))
	if err != nil || first.Outcome != AdminPlaybackCommandApplied || first.Delivery != AdminPlaybackDeliveryDispatched || first.Sequence != 1 {
		t.Fatalf("first = %+v, %v", first, err)
	}
	if len(conn.messages) != 1 {
		t.Fatalf("dispatched %d commands, want 1", len(conn.messages))
	}
	env, ok := conn.messages[0].(playback.CommandEnvelope)
	if !ok || env.CommandID != sequencedCommandA || env.Name != playback.CommandPause || env.IssuedBy == nil || env.IssuedBy.Kind != "admin" {
		t.Fatalf("envelope = %#v", conn.messages[0])
	}

	// The identical identity and content is a replay: nothing is sent again.
	replay, err := control.Command(ctx, sequencedInput(session.ID, sequencedCommandA, 1, playback.CommandPause))
	if err != nil || replay.Outcome != AdminPlaybackCommandReplayed || replay.Delivery != AdminPlaybackDeliveryDispatched {
		t.Fatalf("replay = %+v, %v", replay, err)
	}
	if len(conn.messages) != 1 {
		t.Fatalf("replay dispatched: %d commands", len(conn.messages))
	}

	// The same command_id with different content is an idempotency conflict.
	for _, changed := range []AdminPlaybackCommandInput{
		sequencedInput(session.ID, sequencedCommandA, 2, playback.CommandPause),
		sequencedInput(session.ID, sequencedCommandA, 1, playback.CommandUnpause),
		func() AdminPlaybackCommandInput {
			in := sequencedInput(session.ID, sequencedCommandA, 1, playback.CommandPause)
			in.ActorID = 3
			return in
		}(),
		func() AdminPlaybackCommandInput {
			in := sequencedInput(session.ID, sequencedCommandA, 1, playback.CommandPause)
			in.Reason = "different"
			return in
		}(),
	} {
		if _, err := control.Command(ctx, changed); !errors.Is(err, ErrAdminPlaybackCommandConflict) {
			t.Fatalf("changed %+v err = %v, want conflict", changed, err)
		}
	}
	if len(conn.messages) != 1 {
		t.Fatalf("conflict dispatched: %d commands", len(conn.messages))
	}
}

func TestSequencedCommandRefusesStaleOrder(t *testing.T) {
	control, _, hub, session := newAdminPlaybackControlTestHandler(t)
	conn := sequencedLane(t, control, hub, session)
	ctx := context.Background()

	// pause(5) then resume(9): the delayed pause retry with a new identity at
	// sequence 5 (or anything at or below 9) must not revert the resume.
	if _, err := control.Command(ctx, sequencedInput(session.ID, sequencedCommandA, 5, playback.CommandPause)); err != nil {
		t.Fatal(err)
	}
	if _, err := control.Command(ctx, sequencedInput(session.ID, sequencedCommandB, 9, playback.CommandUnpause)); err != nil {
		t.Fatal(err)
	}
	for _, stale := range []int64{5, 9, 1} {
		_, err := control.Command(ctx, sequencedInput(session.ID, sequencedCommandC, stale, playback.CommandPause))
		if !errors.Is(err, ErrAdminPlaybackCommandStale) {
			t.Fatalf("sequence %d err = %v, want stale", stale, err)
		}
		// The refusal names the sequence that won, so an administrator whose
		// allocation runs behind another's can reissue above it.
		var refusal *AdminPlaybackCommandStaleError
		if !errors.As(err, &refusal) || refusal.Latest != 9 {
			t.Fatalf("sequence %d refusal = %#v, want latest 9", stale, err)
		}
	}
	// Reissued above the reported latest, the same intent is applied.
	if _, err := control.Command(ctx, sequencedInput(session.ID, sequencedCommandC, 10, playback.CommandPause)); err != nil {
		t.Fatalf("reissue above latest: %v", err)
	}
	// The original pause identity still replays its own receipt without dispatch.
	replay, err := control.Command(ctx, sequencedInput(session.ID, sequencedCommandA, 5, playback.CommandPause))
	if err != nil || replay.Outcome != AdminPlaybackCommandReplayed {
		t.Fatalf("replay = %+v, %v", replay, err)
	}
	if len(conn.messages) != 3 {
		t.Fatalf("dispatched %d commands, want exactly pause, resume and the reissued pause", len(conn.messages))
	}
	latest, receipts, ok := control.commandLedgerState(session.ID)
	if !ok || latest != 10 || receipts != 3 {
		t.Fatalf("ledger = latest %d receipts %d ok %v", latest, receipts, ok)
	}
}

func TestSequencedCommandConcurrentDuplicatesDispatchOnce(t *testing.T) {
	control, _, hub, session := newAdminPlaybackControlTestHandler(t)
	conn := sequencedLane(t, control, hub, session)
	ctx := context.Background()

	const callers = 16
	start := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	outcomes := map[string]int{}
	for range callers {
		wg.Go(func() {
			<-start
			view, err := control.Command(ctx, sequencedInput(session.ID, sequencedCommandA, 3, playback.CommandPause))
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				outcomes["error:"+err.Error()]++
				return
			}
			// Every receipt, replayed or applied, carries the completed delivery.
			if view.Delivery != AdminPlaybackDeliveryDispatched || view.CommandID != sequencedCommandA || view.Sequence != 3 {
				outcomes["incomplete:"+view.Outcome+"/"+view.Delivery]++
				return
			}
			outcomes[view.Outcome]++
		})
	}
	close(start)
	wg.Wait()
	if outcomes[AdminPlaybackCommandApplied] != 1 || outcomes[AdminPlaybackCommandReplayed] != callers-1 || len(outcomes) != 2 {
		t.Fatalf("outcomes = %v", outcomes)
	}
	if len(conn.messages) != 1 {
		t.Fatalf("dispatched %d commands, want 1", len(conn.messages))
	}
}

// answerAsPlayer answers each command the way a player does: a result frame
// read from the session's control socket.
func answerAsPlayer(t *testing.T, control *AdminPlaybackControlHandler, status playback.RealtimeResultStatus) func(playback.CommandEnvelope) {
	t.Helper()
	return func(env playback.CommandEnvelope) {
		result := playback.ResultEnvelope{Type: playback.RealtimeMessageTypeResult, CommandID: env.CommandID, SessionID: env.SessionID, Status: status}
		if status != playback.RealtimeResultStatusCompleted {
			result.Error = "unsupported"
		}
		data, err := json.Marshal(result)
		if err != nil {
			t.Error(err)
			return
		}
		if err := control.playback.handleRealtimeClientMessage(nil, env.SessionID, data); err != nil {
			t.Errorf("player result: %v", err)
		}
	}
}

// An administrator's stop is recorded as terminated whichever stop reaches
// the attempt first: the player carrying it out may send its own stop before
// it confirms. A stop the player refused leaves the viewer's later stop its
// own, a refusal of either of two stops leaves the other pending, and a
// viewer stop with no administrator command, or during the fallback of a stop
// the player has no socket to receive, stays a viewer stop.
func TestAdministratorStopIsTerminatedWhicheverStopWins(t *testing.T) {
	for _, tc := range []struct {
		name string
		// stops are the administrator's stop commands sent, in order; refused
		// are the ones the player refuses before it stops, and the last one
		// it confirms after its own stop unless refused.
		stops   []string
		refused []string
		// noLane: the player has no control socket, so each stop waits for
		// its fallback instead of reaching the player.
		noLane bool
		want   PlaybackEndReason
	}{
		{"player stops before confirming", []string{sequencedCommandA}, nil, false, PlaybackEndTerminated},
		{"player refuses, viewer stops later", []string{sequencedCommandA}, []string{sequencedCommandA}, false, PlaybackEndStopped},
		{"an earlier stop's refusal leaves the later one", []string{sequencedCommandA, sequencedCommandB}, []string{sequencedCommandA}, false, PlaybackEndTerminated},
		{"a later stop's refusal leaves the earlier one", []string{sequencedCommandA, sequencedCommandB}, []string{sequencedCommandB}, false, PlaybackEndTerminated},
		{"viewer stop without a command", nil, nil, false, PlaybackEndStopped},
		{"viewer stop before a stop's fallback", []string{sequencedCommandA}, nil, true, PlaybackEndStopped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			control, _, hub, session := newAdminPlaybackControlTestHandler(t)
			h := control.playback
			h.InstallationID = serviceInstallation
			admin := &recordingPlaybackAdminStore{}
			h.AdminStore = admin
			h.fileResolver = testPlaybackFileResolver{file: &models.MediaFile{ID: 100, ContentID: "movie-1", Duration: 3600}}
			if err := h.PlanStoreV3.SaveAttempt(t.Context(), playback.AttemptRecordV3{
				PlaybackAttemptID: "attempt-" + session.ID, SessionID: session.ID, UserID: session.UserID, ProfileID: session.ProfileID,
				RequestedMediaFileID: 100, EffectiveMediaFileID: 100, ExpiresAt: time.Now().Add(time.Hour),
			}); err != nil {
				t.Fatal(err)
			}
			delivery := AdminPlaybackDeliveryFallbackScheduled
			if !tc.noLane {
				sequencedLane(t, control, hub, session)
				delivery = AdminPlaybackDeliveryDispatched
			}
			caller := PlaybackCaller{UserID: 1, ProfileID: "profile-1", InstallationID: serviceInstallation}
			if _, err := h.ApplyProgressV2(newAuthorizedPlaybackContext(), caller, session.ID, PlaybackProgressCommand{Sequence: 1, Position: 600}); err != nil {
				t.Fatal(err)
			}
			answer := func(commandID string, status playback.RealtimeResultStatus) {
				t.Helper()
				if err := h.handleRealtimeClientMessage(nil, session.ID, realtimeResultMessage(t, session.ID, commandID, status)); err != nil {
					t.Fatal(err)
				}
			}
			for i, commandID := range tc.stops {
				in := sequencedInput(session.ID, commandID, int64(i+1), playback.CommandStop)
				in.DeadlineMS = 10_000
				if view, err := control.Command(t.Context(), in); err != nil || view.Delivery != delivery {
					t.Fatalf("stop = %+v, %v", view, err)
				}
			}
			for _, commandID := range tc.refused {
				answer(commandID, playback.RealtimeResultStatusRejected)
			}
			position := 610.0
			if _, err := h.StopPlaybackV2(newAuthorizedPlaybackContext(), caller, session.ID, PlaybackStopCommand{StopID: uuid.NewString(), Sequence: 2, Position: &position}); err != nil {
				t.Fatal(err)
			}
			// A stop with no lane was never sent, so nothing answers it; its
			// fallback timer outlives the subtest and finds the session gone.
			if n := len(tc.stops); n > 0 && !tc.noLane && !slices.Contains(tc.refused, tc.stops[n-1]) {
				answer(tc.stops[n-1], playback.RealtimeResultStatusCompleted)
			}
			if len(admin.history) != 1 || admin.history[0].EndReason != tc.want || admin.history[0].EndPositionSeconds != 610 {
				t.Fatalf("admin history = %+v, want one %s row at 610", admin.history, tc.want)
			}
		})
	}
}
