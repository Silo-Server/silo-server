package handlers

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/playback/planstore"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// endCauseFixture is servers sharing one Postgres, with a play per case.
type endCauseFixture struct {
	pool     *pgxpool.Pool
	plans    *planstore.Postgres
	account  int
	file     int
	provider *pgstore.PostgresProvider
}

func newEndCauseFixture(t *testing.T) *endCauseFixture {
	t.Helper()
	ctx, pool, account := lifecycleTestDB(t)
	f := &endCauseFixture{pool: pool, plans: planstore.NewPostgres(pool), account: account,
		file: lifecycleTestFile(t, ctx, pool), provider: pgstore.NewPostgresProvider(pool)}
	store, err := f.provider.ForUser(ctx, account)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateProfile(ctx, userstore.Profile{ID: "p-1", Name: "Viewer"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, table := range []string{"admin_playback_history", "playback_session_lifecycle", "playback_v3_attempts",
			"playback_stop_commits", "user_watch_history", "user_watch_progress", "user_profiles"} {
			_, _ = pool.Exec(context.Background(), `DELETE FROM `+table+` WHERE user_id = $1`, account)
		}
	})
	return f
}

// server is one API server's playback handler, holding no session.
func (f *endCauseFixture) server() *PlaybackHandler {
	h := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0), mapPlaybackFileResolver{files: map[int]*models.MediaFile{
		f.file: {ID: f.file, ContentID: "movie:end-cause", Duration: 3600}}})
	h.PlanStoreV3 = f.plans
	h.AdminStore = NewPGPlaybackAdminStore(f.pool, nil)
	h.StoreProvider = f.provider
	return h
}

// nativePlay starts a play no server holds. A stalled one's client still
// reports.
func (f *endCauseFixture) nativePlay(t *testing.T, stalled bool) string {
	t.Helper()
	session := uuid.NewString()
	seedAbandonedNativePlay(t, t.Context(), f.pool, f.plans, f.account, f.file, session, 1095, stalled)
	return session
}

// jellyfinPlay starts a Jellyfin play, last in contact contactAgo ago and
// without playback progress for an hour.
func (f *endCauseFixture) jellyfinPlay(t *testing.T, contactAgo time.Duration) playback.Session {
	t.Helper()
	session := playback.Session{ID: uuid.NewString(), UserID: f.account, ProfileID: "p-1", MediaFileID: f.file,
		RequestedMediaFileID: f.file, IsJellyfinCompat: true, PlayMethod: playback.PlayTranscode, StartedAt: time.Now().Add(-time.Hour)}
	if _, err := f.pool.Exec(t.Context(), `INSERT INTO playback_session_lifecycle
		(session_id, frontend, state, seq, user_id, profile_id, media_file_id, requested_media_file_id, started_at, updated_at, activity_at, start_facts)
		VALUES ($1, 'jellyfin', 'playing', nextval('playback_session_lifecycle_seq'), $2, 'p-1', $3, $3, NOW() - interval '1 hour',
			NOW() - make_interval(secs => $4), NOW() - interval '1 hour', '{"compat_origin": true, "position_seconds": 1000, "play_method": "transcode"}')`,
		session.ID, f.account, f.file, contactAgo.Seconds()); err != nil {
		t.Fatal(err)
	}
	return session
}

type recordedEnd struct{ reason, cause, note string }

// wantEnd checks the end the play's history and lifecycle rows both hold. An
// unknown cause or note must be NULL, not empty.
func (f *endCauseFixture) wantEnd(t *testing.T, session string, want recordedEnd) {
	t.Helper()
	for _, table := range []string{"admin_playback_history", "playback_session_lifecycle"} {
		var got recordedEnd
		if err := f.pool.QueryRow(t.Context(), `SELECT end_reason, COALESCE(NULLIF(end_cause, ''), CASE WHEN end_cause IS NULL THEN '' ELSE 'empty' END),
			COALESCE(NULLIF(end_note, ''), CASE WHEN end_note IS NULL THEN '' ELSE 'empty' END) FROM `+table+` WHERE session_id = $1`, session).
			Scan(&got.reason, &got.cause, &got.note); err != nil {
			t.Fatalf("%s: %v", table, err)
		}
		if got != want {
			t.Errorf("%s = %+v, want %+v", table, got, want)
		}
	}
}

// TestPlaybackEndCauseDB pins what each kind of end keeps in Playback
// History: the reason, cause and note are those of the end that won, whoever
// records them, and an end the server cannot attribute records no cause.
func TestPlaybackEndCauseDB(t *testing.T) {
	f := newEndCauseFixture(t)
	stop := func(t *testing.T, session, stopID string, meta playback.StopMetadata) playback.StopReceiptV3 {
		t.Helper()
		receipt, first, err := f.plans.StopAttempt(t.Context(), session, stopID, nil, meta)
		if err != nil || !first {
			t.Fatalf("stop = first %v, %v", first, err)
		}
		return receipt
	}
	admin := func(t *testing.T, h *PlaybackHandler, session, reason string) {
		t.Helper()
		if err := h.endSessionAsAdmin(t.Context(), session, playback.AdminStopMetadata(playback.EndCauseAdminStop, reason)); err != nil {
			t.Fatal(err)
		}
	}
	sweep := func() { f.server().sweepLifecycle(t.Context(), f.pool, time.Now()) }
	house := playback.AdminStopMetadata(playback.EndCauseAdminStop, "House rules")

	// A reason the database refuses, or one with nothing in it, must not make
	// the stop fail.
	longest := strings.Repeat("é", 1024)
	for _, tc := range []struct{ name, reason, note string }{
		{"plain", "Server maintenance", "Server maintenance"},
		{"NUL and invalid UTF-8", " quiet\x00 \xffhours ", "quiet hours"},
		{"blank", " \x00\n", ""},
		{"longest", longest, longest},
	} {
		t.Run("terminate/"+tc.name, func(t *testing.T) {
			session := f.nativePlay(t, false)
			admin(t, f.server(), session, tc.reason)
			f.wantEnd(t, session, recordedEnd{"terminated", playback.EndCauseAdminStop, tc.note})
		})
	}
	t.Run("another server finishes the winner's end", func(t *testing.T) {
		session := f.nativePlay(t, false)
		stop(t, session, adminStopID(session), house)
		admin(t, f.server(), session, "A later reason")
		f.wantEnd(t, session, recordedEnd{"terminated", playback.EndCauseAdminStop, "House rules"})
	})
	t.Run("client stop beats an administrator", func(t *testing.T) {
		session := f.nativePlay(t, false)
		stop(t, session, uuid.NewString(), playback.StopMetadata{})
		admin(t, f.server(), session, "Too late")
		f.wantEnd(t, session, recordedEnd{reason: "stopped"})
	})
	t.Run("older server's receipt", func(t *testing.T) {
		session := f.nativePlay(t, false)
		stop(t, session, adminStopID(session), playback.StopMetadata{})
		sweep()
		f.wantEnd(t, session, recordedEnd{reason: "terminated"})
	})
	t.Run("sweep recovers a finalized end", func(t *testing.T) {
		session := f.nativePlay(t, false)
		receipt := stop(t, session, adminStopID(session), house)
		receipt.Finalized = true
		if err := f.plans.RecordStopReceipt(t.Context(), session, receipt); err != nil {
			t.Fatal(err)
		}
		sweep()
		f.wantEnd(t, session, recordedEnd{"terminated", playback.EndCauseAdminStop, "House rules"})
	})
	t.Run("expiry", func(t *testing.T) {
		stalled, idle := f.nativePlay(t, true), f.nativePlay(t, false)
		stalledJellyfin, idleJellyfin := f.jellyfinPlay(t, time.Minute), f.jellyfinPlay(t, 30*time.Minute)
		sweep()
		noProgress := recordedEnd{reason: "expired", cause: playback.EndCauseNoProgress}
		f.wantEnd(t, stalled, noProgress)
		f.wantEnd(t, idle, recordedEnd{reason: "expired"})
		f.wantEnd(t, stalledJellyfin.ID, noProgress)
		f.wantEnd(t, idleJellyfin.ID, recordedEnd{reason: "expired"})
	})
	t.Run("a later end without a lifecycle clears the cause", func(t *testing.T) {
		store := NewPGPlaybackAdminStore(f.pool, nil)
		session, at := uuid.NewString(), time.Now().UTC()
		record := func(reason PlaybackEndReason, after time.Duration, meta playback.StopMetadata) (got recordedEnd) {
			t.Helper()
			if err := store.RecordHistory(t.Context(), AdminPlaybackHistoryEntry{SessionID: session, UserID: f.account, ProfileID: "p-1",
				MediaFileID: f.file, PlayMethod: "direct_play", StartedAt: at.Add(-time.Hour).Format(time.RFC3339Nano),
				EndedAt: at.Add(after).Format(time.RFC3339Nano), EndPositionSeconds: 60, EndReason: reason, EndMetadata: meta}); err != nil {
				t.Fatal(err)
			}
			if err := f.pool.QueryRow(t.Context(), `SELECT end_reason, COALESCE(end_cause, ''), COALESCE(end_note, '') FROM admin_playback_history
				WHERE session_id = $1`, session).Scan(&got.reason, &got.cause, &got.note); err != nil {
				t.Fatal(err)
			}
			return got
		}
		terminated := recordedEnd{"terminated", playback.EndCauseAdminStop, "House rules"}
		if got := record(PlaybackEndTerminated, 0, house); got != terminated {
			t.Fatalf("first end = %+v", got)
		}
		if got := record("", time.Minute, playback.StopMetadata{}); got != terminated {
			t.Fatalf("after a teardown without a reason = %+v, want the end kept", got)
		}
		if got := record(PlaybackEndStopped, 2*time.Minute, playback.StopMetadata{}); got != (recordedEnd{reason: "stopped"}) {
			t.Fatalf("after a later end = %+v, want its reason alone", got)
		}
	})
}

// TestJellyfinAdminEndCauseDB covers an administrator's end of a Jellyfin
// play, which has no attempt row. Ended on a server that does not hold it, the
// play is recorded at once, and the holder that later reaps its copy neither
// records an expiry over that end nor loses the play's watch history.
func TestJellyfinAdminEndCauseDB(t *testing.T) {
	for _, where := range []string{"held here", "held elsewhere"} {
		t.Run(where, func(t *testing.T) {
			f := newEndCauseFixture(t)
			play := f.jellyfinPlay(t, time.Second)
			holder := f.server()
			scrobbler := &recordingPlaybackWatchScrobbler{}
			holder.WatchScrobbler = scrobbler
			sessions := holder.sessionMgr.(*playback.SessionManager)
			sessions.RegisterReconstructed(&play)
			if err := sessions.UpdateProgress(play.ID, 1200, false); err != nil {
				t.Fatal(err)
			}
			held, err := sessions.GetSession(play.ID)
			if err != nil {
				t.Fatal(err)
			}
			ending := holder
			if where == "held elsewhere" {
				ending = f.server()
			}
			ending.sessionMgr.(*playback.SessionManager).SetCompatAdminEnd(func(context.Context, string) bool { return true })
			if err := ending.endSessionAsAdmin(t.Context(), play.ID, playback.AdminStopMetadata(playback.EndCauseAdminStop, "House rules")); err != nil {
				t.Fatal(err)
			}
			want := recordedEnd{"terminated", playback.EndCauseAdminStop, "House rules"}
			f.wantEnd(t, play.ID, want)
			if ending != holder {
				holder.expireSessionCopy(t.Context(), held)
				f.wantEnd(t, play.ID, want)
			}
			// The client's own stop report arrives after the end.
			held.Position = 1300
			sessions.FinishDetached(t.Context(), *held)
			f.wantEnd(t, play.ID, want)
			var watched int
			if err := f.pool.QueryRow(t.Context(), `SELECT count(*) FROM user_watch_history WHERE user_id = $1`, f.account).Scan(&watched); err != nil || watched != 1 {
				t.Errorf("watch history rows = %d, %v; want 1", watched, err)
			}
			if len(scrobbler.stops) != 1 || len(scrobbler.pauses) != 0 {
				t.Errorf("provider events = %d stops, %d pauses; want one stop", len(scrobbler.stops), len(scrobbler.pauses))
			}
		})
	}
}
