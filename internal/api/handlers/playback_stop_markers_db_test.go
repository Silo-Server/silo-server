package handlers

import (
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/playback"
)

// TestStopMarkerSweepRestoresLostStopsDB covers stops whose server died before
// their markers reached Redis. The sweep of another server denies them, also
// when the server died right after it stopped the attempt and the lifecycle
// still says playing. It leaves alone the live plays and the ends that never
// revoke a stream.
func TestStopMarkerSweepRestoresLostStopsDB(t *testing.T) {
	ctx, pool, account := lifecycleTestDB(t)
	file := lifecycleTestFile(t, ctx, pool)
	attempt := func(stoppedAgo time.Duration) string {
		t.Helper()
		id := uuid.NewString()
		if _, err := pool.Exec(ctx, `
			INSERT INTO playback_v3_attempts (playback_attempt_id, session_id, user_id, profile_id, requested_media_file_id,
				effective_media_file_id, current_plan_id, current_plan, normalized_request, expires_at)
			VALUES ($1::uuid::text, $1::uuid, $2, 'p-1', $3, $3, 'plan', '{}', '{}', NOW() + interval '1 hour')`, id, account, file); err != nil {
			t.Fatal(err)
		}
		if stoppedAgo >= 0 {
			if _, err := pool.Exec(ctx, `UPDATE playback_v3_attempts SET stop_id = gen_random_uuid(), stop_receipt = '{}',
				stopped_at = NOW() - make_interval(secs => $2) WHERE session_id = $1`, id, stoppedAgo.Seconds()); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	store := NewPGPlaybackAdminStore(pool, nil)
	ended := func(frontend string, reason PlaybackEndReason) string {
		t.Helper()
		id := uuid.NewString()
		at := time.Now().UTC().Format(time.RFC3339Nano)
		if _, _, err := store.RecordEnd(ctx, AdminPlaybackHistoryEntry{
			SessionID: id, UserID: account, ProfileID: "p-1", MediaFileID: file, PlayMethod: "direct_play",
			StartedAt: at, EndedAt: at, EndReason: reason,
		}, frontend); err != nil {
			t.Fatal(err)
		}
		return id
	}
	lost := map[string]string{
		"native stop":                         attempt(0),
		"admin end without a stopped attempt": ended(LifecycleFrontendNative, PlaybackEndTerminated),
		"Jellyfin admin end":                  ended(LifecycleFrontendJellyfin, PlaybackEndTerminated),
	}
	untouched := map[string]string{
		"live play":            attempt(-1),
		"stop past its token":  attempt(playback.MaxTokenTTL + time.Minute),
		"Jellyfin client stop": ended(LifecycleFrontendJellyfin, PlaybackEndStopped),
		"Jellyfin expiry":      ended(LifecycleFrontendJellyfin, PlaybackEndExpired),
		"Jellyfin switch":      ended(LifecycleFrontendJellyfin, PlaybackEndReplaced),
	}

	redisServer := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: redisServer.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	deny := playback.NewStreamDeny(client)
	sweep := &stopMarkerSweep{pool: pool, deny: deny}
	sweep.pass(ctx)
	deny.WaitWrites()

	other := playback.NewStreamDeny(client)
	for name, id := range lost {
		if !deny.Denied(ctx, id) || !other.Denied(ctx, id) {
			t.Errorf("%s: still served", name)
		}
	}
	for name, id := range untouched {
		if deny.Denied(ctx, id) || other.Denied(ctx, id) {
			t.Errorf("%s: denied", name)
		}
	}
	if !sweep.complete.IsZero() {
		t.Error("a pass that found markers missing counted as complete")
	}
	sweep.pass(ctx)
	if sweep.complete.IsZero() {
		t.Error("the pass after the markers were written is not complete")
	}
	// A later pass reads only the recent ends, and still finds a new one.
	late := attempt(0)
	sweep.pass(ctx)
	if !deny.Denied(ctx, late) {
		t.Error("a stop after the first complete pass is still served")
	}
}
