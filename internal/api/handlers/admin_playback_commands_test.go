package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"sync"
	"testing"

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

func TestSequencedValueCommandsCarryPayloadAndReportPlayerResult(t *testing.T) {
	position, volume, audio, subtitleOff := 754.5, 0.25, 2, -1
	cases := []struct {
		name    playback.CommandName
		set     func(*AdminPlaybackCommandInput)
		payload string
	}{
		{playback.CommandSeek, func(in *AdminPlaybackCommandInput) { in.PositionSeconds = &position }, `{"position_seconds":754.5}`},
		{playback.CommandSetVolume, func(in *AdminPlaybackCommandInput) { in.Volume = &volume }, `{"volume":0.25}`},
		{playback.CommandSetAudioTrack, func(in *AdminPlaybackCommandInput) { in.AudioTrackIndex = &audio }, `{"audio_track_index":2}`},
		{playback.CommandSetSubtitleTrack, func(in *AdminPlaybackCommandInput) { in.SubtitleTrackIndex = &subtitleOff }, `{"subtitle_track_index":-1}`},
	}
	for _, tc := range cases {
		t.Run(string(tc.name), func(t *testing.T) {
			for _, answer := range []struct {
				status   playback.RealtimeResultStatus
				delivery string
			}{
				{playback.RealtimeResultStatusCompleted, deliveryAcknowledged},
				{playback.RealtimeResultStatusRejected, AdminPlaybackDeliveryRejected},
			} {
				control, _, hub, session := newAdminPlaybackControlTestHandler(t)
				conn := sequencedLane(t, control, hub, session)
				conn.answer = answerAsPlayer(t, control, answer.status)
				in := sequencedInput(session.ID, sequencedCommandA, 1, tc.name)
				tc.set(&in)
				view, err := control.Command(context.Background(), in)
				if err != nil || view.Delivery != answer.delivery {
					t.Fatalf("%s answer: view = %+v, err = %v, want delivery %q", answer.status, view, err, answer.delivery)
				}
				env, ok := conn.messages[0].(playback.CommandEnvelope)
				if !ok || env.Name != tc.name || string(env.Payload) != tc.payload {
					t.Fatalf("envelope = %#v, want payload %s", conn.messages[0], tc.payload)
				}
				// A replay reports the player's recorded answer.
				replay, err := control.Command(context.Background(), in)
				if err != nil || replay.Outcome != AdminPlaybackCommandReplayed || replay.Delivery != answer.delivery {
					t.Fatalf("replay = %+v, %v", replay, err)
				}
			}
		})
	}
}

func TestSequencedValueCommandsRefuseMissingOrOutOfRangeValues(t *testing.T) {
	control, _, hub, session := newAdminPlaybackControlTestHandler(t)
	conn := sequencedLane(t, control, hub, session)
	negative, loud, nan, belowOff := -1.0, 1.5, math.NaN(), -2
	for _, in := range []AdminPlaybackCommandInput{
		sequencedInput(session.ID, sequencedCommandA, 1, playback.CommandSeek),
		func() AdminPlaybackCommandInput {
			in := sequencedInput(session.ID, sequencedCommandA, 1, playback.CommandSeek)
			in.PositionSeconds = &negative
			return in
		}(),
		func() AdminPlaybackCommandInput {
			in := sequencedInput(session.ID, sequencedCommandA, 1, playback.CommandSeek)
			in.PositionSeconds = &nan
			return in
		}(),
		func() AdminPlaybackCommandInput {
			in := sequencedInput(session.ID, sequencedCommandA, 1, playback.CommandSetVolume)
			in.Volume = &loud
			return in
		}(),
		sequencedInput(session.ID, sequencedCommandA, 1, playback.CommandSetAudioTrack),
		func() AdminPlaybackCommandInput {
			in := sequencedInput(session.ID, sequencedCommandA, 1, playback.CommandSetSubtitleTrack)
			in.SubtitleTrackIndex = &belowOff
			return in
		}(),
	} {
		if _, err := control.Command(context.Background(), in); !errors.Is(err, ErrAdminPlaybackCommandInvalid) {
			t.Fatalf("%s err = %v, want invalid", in.Name, err)
		}
	}
	if len(conn.messages) != 0 {
		t.Fatalf("dispatched %d invalid commands", len(conn.messages))
	}
}

// A message rejection keeps its documented "dispatched" delivery.
func TestSequencedMessageRejectionStaysDispatched(t *testing.T) {
	control, _, hub, session := newAdminPlaybackControlTestHandler(t)
	conn := sequencedLane(t, control, hub, session)
	conn.answer = answerAsPlayer(t, control, playback.RealtimeResultStatusRejected)
	in := sequencedInput(session.ID, sequencedCommandA, 1, playback.CommandDisplayMessage)
	in.Message = "hello"
	view, err := control.Command(context.Background(), in)
	if err != nil || view.Delivery != AdminPlaybackDeliveryDispatched {
		t.Fatalf("view = %+v, %v", view, err)
	}
}
