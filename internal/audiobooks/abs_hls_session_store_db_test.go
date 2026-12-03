package audiobooks

import (
	"errors"
	"strconv"
	"testing"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
)

// TestABSTranscodeSessionOpensItsStreamDB pins that only a /play session
// recorded as transcoded opens an HLS stream: a direct-play session and a
// play a client only reports do not, whichever server is asked.
func TestABSTranscodeSessionOpensItsStreamDB(t *testing.T) {
	ctx, pool, account, unique := reportedPlayTestDB(t)
	store := &ABSPlaybackSessionStore{Pool: pool}
	id := uuid.NewString()
	if err := store.InsertPlaybackSession(ctx, abs.ABSPlaybackSession{
		ID: id, UserID: strconv.Itoa(account), ProfileID: "p-1", ContentID: unique, CurrentPositionSeconds: 95,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetTranscodePlaybackSession(ctx, id); !errors.Is(err, abs.ErrNotFound) {
		t.Fatalf("direct-play session opened a stream: %v", err)
	}
	node := abs.HLSExecutor{NodeID: 4, NodeURL: "http://node-4:8080"}
	if err := store.SetTranscodePlaybackSession(ctx, id, node); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetTranscodePlaybackSession(ctx, id)
	if err != nil || got.UserID != strconv.Itoa(account) || got.ProfileID != "p-1" || got.ContentID != unique ||
		got.CurrentPositionSeconds != 95 || got.ClosedAt != nil || got.Executor != node {
		t.Fatalf("transcode session = %+v, %v", got, err)
	}
	if err := store.SetTranscodePlaybackSession(ctx, uuid.NewString(), abs.HLSExecutor{}); !errors.Is(err, abs.ErrNotFound) {
		t.Fatalf("marking a missing session = %v, want ErrNotFound", err)
	}

	reported, err := store.StartReportedPlay(ctx, abs.ReportedPlay{
		UserID: strconv.Itoa(account), ProfileID: "p-1", ClientSessionID: "local-1", ContentID: unique,
	}, uuid.NewString(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE abs_playback_sessions SET play_method = $2 WHERE id = $1`, reported.ID, abs.PlayMethodTranscode); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetTranscodePlaybackSession(ctx, reported.ID); !errors.Is(err, abs.ErrNotFound) {
		t.Fatalf("reported play opened a stream: %v", err)
	}
}

// TestABSTranscodeSessionMovesItsStreamOnceDB pins the compare-and-set that
// settles API servers moving one stream off a dead node at once: only the
// move from where the stream runs applies, the loser learns where it went,
// and a closed session moves nowhere.
func TestABSTranscodeSessionMovesItsStreamOnceDB(t *testing.T) {
	ctx, pool, account, unique := reportedPlayTestDB(t)
	store := &ABSPlaybackSessionStore{Pool: pool}
	id := uuid.NewString()
	if err := store.InsertPlaybackSession(ctx, abs.ABSPlaybackSession{
		ID: id, UserID: strconv.Itoa(account), ProfileID: "p-1", ContentID: unique,
	}); err != nil {
		t.Fatal(err)
	}
	dead := abs.HLSExecutor{NodeID: 4, NodeURL: "http://node-4:8080"}
	next := abs.HLSExecutor{NodeID: 5, NodeURL: "http://node-5:8080"}
	if err := store.SetTranscodePlaybackSession(ctx, id, dead); err != nil {
		t.Fatal(err)
	}
	if current, moved, err := store.MoveTranscodePlaybackSession(ctx, id, dead, next); err != nil || !moved || current != next {
		t.Fatalf("first move = %+v %v %v", current, moved, err)
	}
	// A second server that also found node 4 dead and picked the API
	// servers follows the first move instead.
	if current, moved, err := store.MoveTranscodePlaybackSession(ctx, id, dead, abs.HLSExecutor{}); err != nil || moved || current != next {
		t.Fatalf("losing move = %+v %v %v, want node 5 unmoved", current, moved, err)
	}
	// The API servers' executor is stored as NULLs and compares as one.
	if _, moved, err := store.MoveTranscodePlaybackSession(ctx, id, next, abs.HLSExecutor{}); err != nil || !moved {
		t.Fatalf("move to the API servers = %v %v", moved, err)
	}
	if current, moved, err := store.MoveTranscodePlaybackSession(ctx, id, abs.HLSExecutor{}, dead); err != nil || !moved || current != dead {
		t.Fatalf("move from the API servers = %+v %v %v", current, moved, err)
	}
	if _, err := store.ClosePlaybackSession(ctx, id, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.MoveTranscodePlaybackSession(ctx, id, dead, next); !errors.Is(err, abs.ErrNotFound) {
		t.Fatalf("moving a closed session = %v, want ErrNotFound", err)
	}
}
