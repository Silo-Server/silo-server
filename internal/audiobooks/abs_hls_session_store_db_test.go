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
		got.CurrentPositionSeconds != 95 || got.ClosedAt != nil || !got.Executor.SameNode(node) || got.Executor.MoveGen != 1 {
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
	current, moved, err := store.MoveTranscodePlaybackSession(ctx, id, dead, next)
	if err != nil || !moved || !current.SameNode(next) || current.MoveGen != 2 {
		t.Fatalf("first move = %+v %v %v", current, moved, err)
	}
	// A second server that also found node 4 dead and picked the API
	// servers follows the first move instead.
	if loser, moved, err := store.MoveTranscodePlaybackSession(ctx, id, dead, abs.HLSExecutor{}); err != nil || moved || loser != current {
		t.Fatalf("losing move = %+v %v %v, want node 5 unmoved at gen 2", loser, moved, err)
	}
	// The API servers' executor is stored as NULLs and compares as one.
	localExec, moved, err := store.MoveTranscodePlaybackSession(ctx, id, current, abs.HLSExecutor{})
	if err != nil || !moved || !localExec.SameNode(abs.HLSExecutor{}) || localExec.MoveGen != 3 {
		t.Fatalf("move to the API servers = %+v %v %v", localExec, moved, err)
	}
	if back, moved, err := store.MoveTranscodePlaybackSession(ctx, id, localExec, dead); err != nil || !moved || !back.SameNode(dead) || back.MoveGen != 4 {
		t.Fatalf("move from the API servers = %+v %v %v", back, moved, err)
	}
	if _, err := store.ClosePlaybackSession(ctx, id, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.MoveTranscodePlaybackSession(ctx, id, dead, next); !errors.Is(err, abs.ErrNotFound) {
		t.Fatalf("moving a closed session = %v, want ErrNotFound", err)
	}
}
