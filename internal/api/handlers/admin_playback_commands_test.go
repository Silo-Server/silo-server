package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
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

// TestUnansweredCommandRecordsItsCause pins what history says of a play the
// server ended because the player never answered: an unanswered stop is the
// administrator's stop, an unanswered pause or resume is not, unless a stop
// the player did not reject was accepted before its deadline ended the play.
func TestUnansweredCommandRecordsItsCause(t *testing.T) {
	for _, tc := range []struct {
		name     playback.CommandName
		stop     string // the reason of a stop that follows
		rejected bool   // the player rejects that stop
		cause    string
	}{
		{name: playback.CommandStop, cause: playback.EndCauseAdminStop},
		{name: playback.CommandPause, cause: playback.EndCauseAdminCommandUnconfirmed},
		{name: playback.CommandPause, stop: "Too loud", cause: playback.EndCauseAdminStop},
		{name: playback.CommandPause, stop: "Refused", rejected: true, cause: playback.EndCauseAdminCommandUnconfirmed},
	} {
		t.Run(string(tc.name)+tc.stop, func(t *testing.T) {
			control, _, hub, session := newAdminPlaybackControlTestHandler(t)
			sequencedLane(t, control, hub, session) // the player never answers
			ended := make(chan AdminPlaybackHistoryEntry, 1)
			control.playback.AdminStore = historyChanStore{ended: ended}
			control.playback.fileResolver = testPlaybackFileResolver{file: &models.MediaFile{ID: 100, ContentID: "movie-1", Duration: 3600}}
			in := sequencedInput(session.ID, sequencedCommandA, 1, tc.name)
			in.Reason, in.DeadlineMS = "House rules", 1
			note := in.Reason
			if tc.stop != "" {
				in.DeadlineMS = 1000
				if !tc.rejected {
					note = tc.stop
				}
			}
			if _, err := control.Command(t.Context(), in); err != nil {
				t.Fatal(err)
			}
			if tc.stop != "" {
				stop := sequencedInput(session.ID, sequencedCommandB, 2, playback.CommandStop)
				stop.Reason, stop.DeadlineMS = tc.stop, 10000
				if _, err := control.Command(t.Context(), stop); err != nil {
					t.Fatal(err)
				}
				if tc.rejected {
					answerAsPlayer(t, control, playback.RealtimeResultStatusRejected)(playback.CommandEnvelope{CommandID: stop.CommandID, SessionID: session.ID})
				}
			}
			select {
			case entry := <-ended:
				if want := (playback.StopMetadata{Cause: tc.cause, Note: note}); entry.EndReason != PlaybackEndTerminated || entry.EndMetadata != want {
					t.Fatalf("end = %s %+v, want terminated %+v", entry.EndReason, entry.EndMetadata, want)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the unanswered command did not end the play")
			}
		})
	}
}

// historyChanStore is an admin store that hands each history entry to ended.
type historyChanStore struct {
	ended chan<- AdminPlaybackHistoryEntry
}

func (s historyChanStore) RecordHistory(_ context.Context, entry AdminPlaybackHistoryEntry) error {
	s.ended <- entry
	return nil
}

func (historyChanStore) DeleteSession(context.Context, string) error { return nil }
