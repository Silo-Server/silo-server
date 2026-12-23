package handlers

import (
	"cmp"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/jellycompat"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/playback/planstore"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
	"github.com/Silo-Server/silo-server/internal/worker"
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
	want.cause, want.note = cmp.Or(want.cause, "NULL"), cmp.Or(want.note, "NULL")
	for _, table := range []string{"admin_playback_history", "playback_session_lifecycle"} {
		var got recordedEnd
		if err := f.pool.QueryRow(t.Context(), `SELECT end_reason, COALESCE(end_cause, 'NULL'), COALESCE(end_note, 'NULL') FROM `+table+` WHERE session_id = $1`,
			session).Scan(&got.reason, &got.cause, &got.note); err != nil {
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
		receipt, first, err := f.plans.StopAttemptWithMetadata(t.Context(), session, stopID, nil, meta)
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
	for _, tc := range []struct{ name, reason, note string }{
		{"plain", "Server maintenance", "Server maintenance"},
		{"NUL and invalid UTF-8", " quiet\x00 \xffhours ", "quiet hours"},
		{"blank", " \x00\n", ""},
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
	t.Run("Jellyfin expiry judged by the play's own contact", func(t *testing.T) {
		// The client's pings reach only the play's own row, which the claim reads.
		pinging, abandoned := f.jellyfinPlay(t, time.Hour), f.jellyfinPlay(t, time.Hour)
		clock := time.Now()
		plays := jellycompat.NewDurableCompatPlaybackStore(f.pool, 6*time.Hour, func() time.Time { return clock })
		put := func(play playback.Session, contact time.Time) {
			clock = contact
			plays.Put(jellycompat.PlaybackSession{ID: play.ID, CompatToken: play.ID, UpstreamSessionID: play.ID, UpstreamPlayMethod: "transcode",
				UserID: jellycompat.PseudoUserID(play.UserID, play.ProfileID).String()})
			t.Cleanup(func() { plays.Delete(play.ID) })
		}
		put(abandoned, clock.Add(-time.Hour))
		put(pinging, time.Now())
		h := f.server()
		h.sessionMgr.(*playback.SessionManager).SetCompatExpiryClaimer(plays.ClaimNativeSessionExpiry)
		h.sweepLifecycle(t.Context(), f.pool, time.Now())
		f.wantEnd(t, pinging.ID, recordedEnd{reason: "expired", cause: playback.EndCauseNoProgress})
		f.wantEnd(t, abandoned.ID, recordedEnd{reason: "expired"})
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

// failingEndStore loses the write that records an end.
type failingEndStore struct{ *PGPlaybackAdminStore }

func (failingEndStore) RecordEnd(context.Context, AdminPlaybackHistoryEntry, string) (LifecycleTransition, bool, error) {
	return LifecycleTransition{}, false, errors.New("write failed")
}

// TestJellyfinAdminEndCauseDB covers an administrator's end of a Jellyfin
// play, which has no attempt row. The server that ends it records the whole
// end, so nothing is owed by a holder, which may run an older release, or be
// gone. Only a failed write leaves the end to the holder's expiry.
func TestJellyfinAdminEndCauseDB(t *testing.T) {
	terminated := recordedEnd{"terminated", playback.EndCauseAdminStop, "House rules"}
	for _, tc := range []struct {
		name            string
		remote          bool                // the ending server holds no copy
		holders         int                 // other servers that do
		position        float64             // the reporting copy's, synced to the shared row
		mediaOnly       bool                // the ending server's copy saw no reports
		lastSync        *worker.SessionSync // another copy's, after the reporting copy's a second ago
		rewound         bool                // that copy's is the newer report, at the start
		lateReport      bool
		writeFails      bool
		policy          string // changes the stored progress policy, so the play stays out of watch history and providers
		want            recordedEnd
		watched, pauses int
	}{
		{name: "held here", position: 1200, lateReport: true, want: terminated, watched: 1},
		{name: "held here, no progress yet", want: terminated},
		{name: "held here, reports taken elsewhere", mediaOnly: true, lastSync: &worker.SessionSync{}, holders: 1, position: 1200, want: terminated, watched: 1},
		{name: "held elsewhere", remote: true, holders: 1, position: 1200, lateReport: true, want: terminated, watched: 1},
		{name: "held elsewhere, client silent", remote: true, holders: 1, position: 1200, want: terminated, watched: 1},
		{name: "a copy no report reached syncs last", remote: true, lastSync: &worker.SessionSync{}, position: 1200, want: terminated, watched: 1},
		{name: "a copy with an older report syncs last", remote: true, lastSync: &worker.SessionSync{PositionSeconds: 100, PositionUpdatedAt: time.Now().Add(-time.Hour)},
			position: 1200, want: terminated, watched: 1},
		{name: "back at the start", remote: true, lastSync: &worker.SessionSync{PositionUpdatedAt: time.Now().Add(time.Hour)}, position: 1200, rewound: true, want: terminated},
		{name: "copies on two servers, below the minimum resume", remote: true, holders: 2, position: 5, want: terminated},
		{name: "held by no server", remote: true, position: 1200, want: terminated, watched: 1},
		{name: "no progress yet", remote: true, holders: 1, want: terminated},
		{name: "failed write", remote: true, holders: 1, position: 1200, writeFails: true, want: recordedEnd{reason: "expired"}, watched: 1, pauses: 1},
		{name: "progress persistence disabled", remote: true, holders: 1, position: 1200, want: terminated,
			policy: `UPDATE playback_session_lifecycle SET progress_persistence_disabled = TRUE WHERE session_id = $1`},
		{name: "progress persistence unknown", remote: true, holders: 1, position: 1200, want: terminated,
			policy: `DELETE FROM playback_session_lifecycle WHERE session_id = $1`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEndCauseFixture(t)
			play := f.jellyfinPlay(t, time.Second)
			stops := 1
			if tc.policy != "" {
				stops = 0
				if _, err := f.pool.Exec(t.Context(), tc.policy, play.ID); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := f.pool.Exec(t.Context(), `INSERT INTO playback_sessions_sync
				(session_id, user_id, profile_id, media_file_id, play_method, started_at, position_seconds, position_updated_at, compat_origin, last_sync_at)
				VALUES ($1, $2, 'p-1', $3, 'transcode', NOW() - interval '1 hour', $4, NOW() - interval '1 second', TRUE, NOW())`, play.ID, f.account, f.file, tc.position); err != nil {
				t.Fatal(err)
			}
			if tc.lastSync != nil {
				sync := *tc.lastSync
				sync.SessionID, sync.UserID, sync.ProfileID, sync.MediaFileID, sync.PlayMethod = play.ID, f.account, "p-1", f.file, "transcode"
				sync.StartedAt, sync.UpdatedAt, sync.IsJellyfinCompat = play.StartedAt, time.Now(), true
				if err := worker.NewReconciler(f.pool, "other", nil).ReconcileNodeSessions(t.Context(), "other", []worker.SessionSync{sync}); err != nil {
					t.Fatal(err)
				}
			}
			scrobbler := &recordingPlaybackWatchScrobbler{}
			server := func() *PlaybackHandler {
				h := f.server()
				h.WatchScrobbler = scrobbler
				return h
			}
			ending := server()
			if tc.writeFails {
				ending.AdminStore = failingEndStore{NewPGPlaybackAdminStore(f.pool, nil)}
			}
			sessions := ending.sessionMgr.(*playback.SessionManager)
			sessions.SetCompatAdminEnd(func(context.Context, string) bool { return true })
			held := play
			held.Position = tc.position
			if !tc.remote {
				local := held
				if tc.mediaOnly {
					local.Position = 0
				}
				sessions.RegisterReconstructed(&local)
			}
			if err := ending.endSessionAsAdmin(t.Context(), play.ID, playback.AdminStopMetadata(playback.EndCauseAdminStop, "House rules")); err != nil {
				t.Fatal(err)
			}
			for range tc.holders {
				held := held
				server().expireSessionCopy(t.Context(), &held)
			}
			if tc.lateReport {
				late := held
				late.Position += 100
				server().sessionMgr.(*playback.SessionManager).FinishDetached(t.Context(), late)
			}
			f.wantEnd(t, play.ID, tc.want)
			wantPosition := tc.position
			if tc.rewound {
				wantPosition = 0
			}
			var position float64
			if err := f.pool.QueryRow(t.Context(), `SELECT watched_seconds FROM admin_playback_history WHERE session_id = $1`, play.ID).Scan(&position); err != nil ||
				(!tc.lateReport && position != wantPosition) {
				t.Errorf("recorded position = %v, %v; want %v", position, err, wantPosition)
			}
			var watched int
			if err := f.pool.QueryRow(t.Context(), `SELECT count(*) FROM user_watch_history WHERE user_id = $1`, f.account).Scan(&watched); err != nil || watched != tc.watched {
				t.Errorf("watch history rows = %d, %v; want %d", watched, err, tc.watched)
			}
			if len(scrobbler.stops) != stops || len(scrobbler.pauses) != tc.pauses {
				t.Errorf("provider events = %d stops, %d pauses; want %d and %d", len(scrobbler.stops), len(scrobbler.pauses), stops, tc.pauses)
			}
		})
	}
}
