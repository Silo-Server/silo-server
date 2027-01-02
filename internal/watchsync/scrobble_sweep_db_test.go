package watchsync

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/userdb"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// sweepDBFixture is a connection to a provider no other test uses: the sweep
// covers the whole shared database.
type sweepDBFixture struct {
	repo *PostgresRepository
	conn Connection
}

func newSweepDBFixture(t *testing.T) sweepDBFixture {
	t.Helper()
	repo, base, _ := newSyncStateTestConnection(t)
	conn, err := repo.UpsertConnection(t.Context(), Connection{
		Provider: "sweep-" + uuid.NewString(), UserID: base.UserID, ProfileID: base.ProfileID,
		ProviderAccountID: "account", AccessToken: testAccessToken, ScrobbleEnabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return sweepDBFixture{repo: repo, conn: conn}
}

func (f sweepDBFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := f.repo.pool.Exec(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

// addPlay stores a two-hour play whose scrobble session was last written as it
// ended. An empty state leaves it without a lifecycle row. The row of a live
// play is current, so no other test's lifecycle sweep ends it.
func (f sweepDBFixture) addPlay(t *testing.T, item, action, state string, endedAgo time.Duration) string {
	t.Helper()
	id := uuid.NewString()
	f.exec(t, `INSERT INTO watch_provider_scrobble_sessions
		(playback_session_id,connection_id,media_item_id,last_action,last_progress,duration_seconds,started_at,updated_at)
		VALUES ($1,$2,$3,$4,1000,7200,now()-$5::interval-interval '2 hours',now()-$5::interval)`,
		id, f.conn.ID, item, action, endedAgo)
	if state != "" {
		f.exec(t, `INSERT INTO playback_session_lifecycle
			(session_id,frontend,state,end_reason,seq,user_id,profile_id,media_file_id,requested_media_file_id,started_at,activity_at,updated_at)
			VALUES ($1::uuid,'native',$2,CASE WHEN $2='stopped' THEN 'expired' END,nextval('playback_session_lifecycle_seq'),
			        $3,$4,1,1,now()-$5::interval-interval '2 hours',now(),CASE WHEN $2='stopped' THEN now()-$5::interval ELSE now() END)`,
			id, state, f.conn.UserID, f.conn.ProfileID, endedAgo)
	}
	return id
}

// moveViewing hands the play id over to another screen, whose own play is in
// the given state. Both keep reporting to the provider under id.
func (f sweepDBFixture) moveViewing(t *testing.T, id, state string) string {
	t.Helper()
	next := uuid.NewString()
	f.exec(t, `INSERT INTO playback_session_lifecycle
		(session_id,frontend,state,end_reason,seq,user_id,profile_id,media_file_id,requested_media_file_id,started_at,activity_at,updated_at)
		VALUES ($1::uuid,'native',$2,CASE WHEN $2='stopped' THEN 'expired' END,nextval('playback_session_lifecycle_seq'),$3,$4,1,1,now(),now(),now())`,
		next, state, f.conn.UserID, f.conn.ProfileID)
	f.exec(t, `INSERT INTO playback_remote_profiles (user_id,profile_id) VALUES ($1,$2) ON CONFLICT DO NOTHING`, f.conn.UserID, f.conn.ProfileID)
	var folder, file int
	if err := f.repo.pool.QueryRow(t.Context(), `INSERT INTO media_folders(type,name) VALUES('movies',$1) RETURNING id`, next).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.repo.pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id=$1`, folder) })
	if err := f.repo.pool.QueryRow(t.Context(), `INSERT INTO media_files(media_folder_id,file_path) VALUES($1,$2) RETURNING id`, folder, "/"+next).Scan(&file); err != nil {
		t.Fatal(err)
	}
	for session, role := range map[string]string{id: "yielded", next: "writer"} {
		f.exec(t, `INSERT INTO playback_v3_attempts
			(playback_attempt_id,session_id,user_id,profile_id,requested_media_file_id,effective_media_file_id,current_plan_id,current_plan,normalized_request,expires_at)
			VALUES ($1::text,$1::uuid,$2,$3,$4,$4,'plan','{}','{}',now()+interval '1 day')`, session, f.conn.UserID, f.conn.ProfileID, file)
		f.exec(t, `INSERT INTO playback_remote_history (user_id,profile_id,playback_attempt_id,viewing_id,role) VALUES ($1,$2,$3::text,$4::uuid,$5)`,
			f.conn.UserID, f.conn.ProfileID, session, id, role)
	}
	return next
}

// sweepKeeper keeps the pause of an ended session.
type sweepKeeper struct {
	keyedScrobblerStub
	onStop func(ScrobbleEvent) error
}

func (p sweepKeeper) Pause(_ context.Context, _ ServerConfig, _ Connection, event ScrobbleEvent) error {
	return p.onStop(event)
}

func (sweepKeeper) AuthMethod() string { return AuthMethodAPIKey }

func (p sweepKeeper) Stop(_ context.Context, _ ServerConfig, _ Connection, event ScrobbleEvent) error {
	return p.onStop(event)
}

type sweepMirror struct{ sweepKeeper }

func (sweepMirror) stopsEndedSessions() {}

func (f sweepDBFixture) keeper(onStop func(ScrobbleEvent) error) sweepKeeper {
	return sweepKeeper{keyedScrobblerStub{key: f.conn.Provider}, onStop}
}

func (f sweepDBFixture) mirror(onStop func(ScrobbleEvent) error) sweepMirror {
	return sweepMirror{f.keeper(onStop)}
}

// The sweep runs at every server start. For a provider that keeps the pause it
// takes only plays that ended lately: an older one would be replayed as if it
// had just stopped. No provider may hear the end of a play another server
// still streams, and a session that cannot be sent now is left as it is.
func TestListEndedScrobblesDB(t *testing.T) {
	ctx := t.Context()
	f := newSweepDBFixture(t)
	const recent = 20 * time.Minute
	fromBeforeLifecycles := f.addPlay(t, "from-before-lifecycles", "pause", "", 30*24*time.Hour)
	endedYesterday := f.addPlay(t, "ended-yesterday", "pause", "stopped", 20*time.Hour)
	firstWatch := f.addPlay(t, "watched-again", "start", "stopped", 2*recent)
	f.addPlay(t, "started-again", "start", "stopped", 2*recent)
	f.addPlay(t, "started-again", "start", "playing", 0)
	f.addPlay(t, "still-playing", "start", "playing", recent)
	// The viewer went back to the play they had left for a second one.
	resumed := f.addPlay(t, "resumed-the-first", "start", "playing", 0)
	f.exec(t, `UPDATE watch_provider_scrobble_sessions SET started_at=started_at-interval '1 day' WHERE playback_session_id=$1`, resumed)
	f.addPlay(t, "resumed-the-first", "stop", "stopped", recent)
	// Here the play they went back to has ended as well, last of the two.
	resumedLast := f.addPlay(t, "resumed-and-left", "stop", "stopped", recent-2*time.Minute)
	leftFirst := f.addPlay(t, "resumed-and-left", "stop", "stopped", 2*recent)
	f.exec(t, `UPDATE watch_provider_scrobble_sessions SET started_at=started_at-interval '1 day' WHERE playback_session_id=$1`, resumedLast)
	f.addPlay(t, "start-not-recorded", "start", "", recent)
	f.addPlay(t, "just-ended", "start", "stopped", time.Second)
	f.addPlay(t, "stop-confirming", "stop_confirming", "stopped", recent)
	secondWatch := f.addPlay(t, "watched-again", "start", "stopped", recent)
	undeliveredStop := f.addPlay(t, "undelivered-stop", "stop", "stopped", recent-time.Minute)
	f.exec(t, `UPDATE watch_provider_scrobble_sessions SET updated_at=updated_at-interval '15 minutes' WHERE playback_session_id=$1`, secondWatch)

	list := func(keepers, mirrors []string) []string {
		t.Helper()
		sessions, err := f.repo.listEndedScrobbles(ctx, keepers, mirrors)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, session := range sessions {
			ids = append(ids, session.PlaybackSessionID)
			// The lifecycle row holds the end, not the last scrobble event.
			if ago := time.Since(session.EndedAt); session.PlaybackSessionID == secondWatch && (ago < recent-2*time.Minute || ago > recent+2*time.Minute) {
				t.Errorf("%s ended %s ago, want about %s", session.MediaItemID, ago, recent)
			}
		}
		return ids
	}
	own, none := []string{f.conn.Provider}, []string{}
	if got, want := list(own, none), []string{resumedLast, secondWatch, undeliveredStop}; !slices.Equal(got, want) {
		t.Errorf("provider that keeps the pause: listed %v, want %v", got, want)
	}
	if got, want := list(none, own), []string{fromBeforeLifecycles, resumedLast, endedYesterday, firstWatch, leftFirst, secondWatch, undeliveredStop}; !slices.Equal(got, want) {
		t.Errorf("provider that mirrors sessions: listed %v, want %v", got, want)
	}
	if got := list(none, none); len(got) != 0 {
		t.Errorf("unregistered provider: listed %v", got)
	}
	// Watched export has told the provider of one finished play and holds
	// another, which it will not send while it is off.
	exported := f.addPlay(t, "exported", "stop", "stopped", recent)
	pending := f.addPlay(t, "export-pending", "stop", "stopped", recent)
	f.exec(t, `UPDATE watch_provider_scrobble_sessions SET completed=true,history_id=playback_session_id WHERE playback_session_id IN ($1,$2)`, exported, pending)
	for id, status := range map[string]string{exported: historyExportStatusSent, pending: historyExportStatusPending} {
		if err := f.repo.UpsertHistoryExports(ctx, []HistoryExport{{ConnectionID: f.conn.ID, HistoryID: id, MediaItemID: "exported", WatchedAt: time.Now(), ProviderItemKey: id, Status: historyExportStatusPending}}); err != nil {
			t.Fatal(err)
		}
		f.exec(t, `UPDATE watch_provider_history_exports SET status=$2 WHERE history_id=$1`, id, status)
	}
	for _, export := range []bool{false, true} {
		f.exec(t, `UPDATE watch_provider_connections SET export_watched_enabled=$2 WHERE id=$1`, f.conn.ID, export)
		got := list(own, none)
		if slices.Contains(got, exported) || slices.Contains(got, pending) == export {
			t.Errorf("watched export on = %v: listed %v, want %s only while it is off and never %s", export, got, pending, exported)
		}
	}
	for _, off := range []string{"scrobble_enabled=false", "scrobble_enabled=true,rate_limited_until=now()+interval '1 hour'"} {
		f.exec(t, `UPDATE watch_provider_connections SET `+off+` WHERE id=$1`, f.conn.ID)
		if got := list(none, own); len(got) != 0 {
			t.Errorf("connection with %s: listed %v", off, got)
		}
	}
}

// A stop that could not be delivered goes out at a later server start, after
// the row that recorded the play's end is gone. It must still carry the day of
// the play, and an import of the provider's copy must recognize it.
func TestScrobbleSweepKeepsThePlaysDateDB(t *testing.T) {
	ctx := t.Context()
	f := newSweepDBFixture(t)
	id := f.addPlay(t, testMovieMediaID, "stop", "stopped", 20*time.Hour)
	// Only the lifecycle row knows the end; the session was last written
	// three hours earlier.
	f.exec(t, `UPDATE watch_provider_scrobble_sessions SET updated_at=updated_at-interval '3 hours',completed=true,history_id='history-1'
		WHERE playback_session_id=$1`, id)
	var ended time.Time
	if err := f.repo.pool.QueryRow(ctx, `SELECT updated_at FROM playback_session_lifecycle WHERE session_id=$1::uuid`, id).Scan(&ended); err != nil {
		t.Fatal(err)
	}
	var sent []time.Time
	failure := errors.New("plugin is down")
	service := NewService(f.repo, registryWith(t, f.mirror(func(event ScrobbleEvent) error {
		sent = append(sent, event.OccurredAt)
		return failure
	})))
	if err := service.SweepOpenScrobbles(ctx); err != nil {
		t.Fatal(err)
	}
	// Ten hours pass and the lifecycle row is pruned.
	f.exec(t, `DELETE FROM playback_session_lifecycle WHERE session_id=$1::uuid`, id)
	f.exec(t, `UPDATE watch_provider_scrobble_sessions SET updated_at=updated_at-interval '10 hours',started_at=started_at-interval '10 hours'
		WHERE playback_session_id=$1`, id)
	failure = nil
	for range 2 { // the second finds it delivered
		if err := service.SweepOpenScrobbles(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if len(sent) != 2 || !sent[0].Equal(ended) || !sent[1].Equal(ended.Add(-10*time.Hour)) {
		t.Fatalf("stops dated %v, want %v and then ten hours earlier", sent, ended)
	}
	stops, err := f.repo.ListScrobbleStops(ctx, f.conn.ID, []string{testMovieMediaID})
	if err != nil {
		t.Fatal(err)
	}
	for _, filedAt := range []time.Time{sent[1], time.Now()} {
		if !playNear(stops[testMovieMediaID], filedAt, importedWatchSamePlayWindow) {
			t.Errorf("the provider's copy filed at %v matches none of %v", filedAt, stops)
		}
	}
	// Servers before the sweep kept the play's end wrote updated_at for other
	// reasons too, always after the stop. A rewatch near that time is new.
	rewatched := time.Now().Add(24 * time.Hour)
	f.exec(t, `UPDATE watch_provider_scrobble_sessions SET updated_at=$2 WHERE playback_session_id=$1`, id, rewatched)
	if stops, err = f.repo.ListScrobbleStops(ctx, f.conn.ID, []string{testMovieMediaID}); err != nil {
		t.Fatal(err)
	}
	if playNear(stops[testMovieMediaID], rewatched, importedWatchSamePlayWindow) {
		t.Errorf("a later write to the row counts as a stop: %v", stops)
	}
}

// A Watch Party stop goes through the confirmed path, whose lease overwrites
// the play's end. The provider files the stop under that end, so an import must
// still find it there, or the viewer gets the watch twice.
func TestScrobbleSweepKeepsAPartyPlaysDateDB(t *testing.T) {
	ctx := t.Context()
	f := newSweepDBFixture(t)
	id := f.addPlay(t, testMovieMediaID, "start", "stopped", 5*time.Hour)
	f.exec(t, `UPDATE watch_provider_scrobble_sessions SET party_provider_account_id='account',history_id='history-1' WHERE playback_session_id=$1`, id)
	var sent []time.Time
	service := NewService(f.repo, registryWith(t, f.mirror(func(event ScrobbleEvent) error {
		sent = append(sent, event.OccurredAt)
		return nil
	})))
	if err := service.SweepOpenScrobbles(ctx); err != nil {
		t.Fatal(err)
	}
	stops, err := f.repo.ListScrobbleStops(ctx, f.conn.ID, []string{testMovieMediaID})
	if err != nil {
		t.Fatal(err)
	}
	if len(sent) != 1 || !playNear(stops[testMovieMediaID], sent[0], importedWatchSamePlayWindow) {
		t.Fatalf("sent stops dated %v, which match none of %v", sent, stops)
	}
}

// A finished play whose stop failed is the viewer's only record of it at a
// provider without watched export. It must arrive as finished, however late
// and even when the title was started again since.
func TestScrobbleSweepDeliversAFinishedPlayDB(t *testing.T) {
	for _, tt := range []struct {
		name          string
		mirror        bool
		exportWatched bool
		unwatched     bool
		unnamed       bool // the event does not name its history entry
		spanned       bool // the stop of a later episode in the play's file
		want          int
	}{
		{name: "provider that mirrors sessions", mirror: true, want: 1},
		{name: "provider that keeps the pause", want: 1},
		{name: "later episode of a multi-episode file", spanned: true, want: 1},
		{name: "watched export carries it", exportWatched: true},
		{name: "marked unwatched since", unwatched: true},
		{name: "marked unwatched since, without a history ID", unwatched: true, unnamed: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			f := newSweepDBFixture(t)
			f.exec(t, `UPDATE watch_provider_connections SET export_watched_enabled=$2 WHERE id=$1`, f.conn.ID, tt.exportWatched)
			failure := errors.New("provider is down")
			sent := make(chan ScrobbleEvent, 2)
			onStop := func(event ScrobbleEvent) error {
				sent <- event
				return failure
			}
			var provider Provider = f.keeper(onStop)
			if tt.mirror {
				provider = f.mirror(onStop)
			}
			service := NewService(f.repo, registryWith(t, provider))
			if tt.unwatched {
				db := openUserDB(t)
				watchedAt := time.Now() // only a later play still counts as watched
				if tt.unnamed {
					watchedAt = watchedAt.AddDate(0, -1, 0)
				}
				if err := userdb.AddHistory(db, userstore.WatchHistoryEntry{
					ID: "history-2", ProfileID: f.conn.ProfileID, MediaItemID: testMovieMediaID, WatchedAt: watchedAt.UTC().Format(time.RFC3339),
					DurationSeconds: 7200, Completed: true, Source: userstore.WatchHistorySourcePlayback,
				}); err != nil {
					t.Fatal(err)
				}
				service = service.WithUserStoreProvider(staticStoreProvider{store: userdb.NewSQLiteUserStore(db)})
			}
			historyID := "history-1"
			if tt.unnamed {
				historyID = ""
			}
			finished := f.addPlay(t, testMovieMediaID, "start", "stopped", 5*time.Hour)
			event := ScrobbleEvent{
				PlaybackSessionID: finished, UserID: f.conn.UserID, ProfileID: f.conn.ProfileID, MediaItemID: testMovieMediaID,
				HistoryID: historyID, PositionSeconds: 6900, DurationSeconds: 7200, Completed: true, OccurredAt: time.Now(),
			}
			if tt.spanned {
				f.exec(t, `UPDATE watch_provider_scrobble_sessions SET media_item_id='first-episode',stop_sent_at=now() WHERE playback_session_id=$1`, finished)
				event = event.SpannedEpisode(testMovieMediaID, historyID)
				finished = event.PlaybackSessionID
			}
			if err := service.ScrobbleStop(ctx, event); err != nil {
				t.Fatal(err)
			}
			<-sent
			waitForScrobbleQueues(t, service)
			// An earlier event can fail after the stop was recorded.
			if err := f.repo.UpdateScrobbleSession(ctx, finished, f.conn.ID, "start", 10, false, "", "rate limited", nil); !errors.Is(err, errScrobbleSuperseded) {
				t.Fatalf("late failure of the start: %v", err)
			}
			f.exec(t, `UPDATE watch_provider_scrobble_sessions SET updated_at=now()-interval '5 hours' WHERE playback_session_id=$1`, finished)
			// The viewer then watched ten minutes of it again.
			f.addPlay(t, testMovieMediaID, "stop", "stopped", 20*time.Minute)
			f.exec(t, `UPDATE watch_provider_scrobble_sessions SET stop_sent_at=updated_at WHERE connection_id=$1 AND playback_session_id<>$2`, f.conn.ID, finished)
			failure = nil
			if err := service.SweepOpenScrobbles(ctx); err != nil {
				t.Fatal(err)
			}
			if len(sent) != tt.want {
				t.Fatalf("sent %d stops, want %d", len(sent), tt.want)
			}
			if tt.want == 0 {
				return
			}
			if event := <-sent; event.PlaybackSessionID != finished || !event.Completed || event.PositionSeconds != 6900 {
				t.Fatalf("sent %+v, want the finished play", event)
			}
		})
	}
}

// A play's other episodes follow its Watch Party account: a viewer who links
// another account mid-play must not have them sent there. A repeated stop, after
// a server died part way, must not send a delivered one again.
func TestSpannedEpisodeStopDB(t *testing.T) {
	ctx := t.Context()
	f := newSweepDBFixture(t)
	play := f.addPlay(t, "first-episode", "start", "stopped", 5*time.Minute)
	f.exec(t, `UPDATE watch_provider_scrobble_sessions SET party_provider_account_id='account' WHERE playback_session_id=$1`, play)
	sent := make(chan ScrobbleEvent, 4)
	failure := errors.New("provider is down")
	service := NewService(f.repo, registryWith(t, f.keeper(func(event ScrobbleEvent) error {
		sent <- event
		return failure
	})))
	event := ScrobbleEvent{
		PlaybackSessionID: play, UserID: f.conn.UserID, ProfileID: f.conn.ProfileID, PositionSeconds: 6900, DurationSeconds: 7200, OccurredAt: time.Now(),
	}.SpannedEpisode(testMovieMediaID, "history-2")
	stop := func() {
		t.Helper()
		if err := service.ScrobbleStop(ctx, event); err != nil {
			t.Fatal(err)
		}
		waitForScrobbleQueues(t, service)
	}
	link := func(account string) {
		t.Helper()
		f.exec(t, `UPDATE watch_provider_connections SET provider_account_id=$2 WHERE id=$1`, f.conn.ID, account)
	}
	link("other-account")
	stop()
	if len(sent) != 0 {
		t.Fatal("the episode went to an account linked after the party started")
	}
	link("account")
	stop()
	link("other-account")
	stop() // its own session keeps the binding for a retry
	if len(sent) != 1 {
		t.Fatalf("sent %d stops, want only the one to the party's account", len(sent))
	}
	link("account")
	failure = nil
	stop()
	stop()
	if len(sent) != 2 {
		t.Fatalf("sent %d stops, want the failed one, its retry and no repeat after delivery", len(sent))
	}
}

// A play's other episodes reach the provider later when they could not be sent as
// it finished: the play's own stop met the rate limit, or the server died before
// it sent them. Without watched export nothing else reports them.
func TestUnsentSpannedEpisodeIsSweptDB(t *testing.T) {
	for _, tt := range []struct {
		name      string
		throttled bool
		submit    func(*Service, context.Context, ScrobbleEvent) error
	}{
		{"connection is rate limited", true, (*Service).ScrobbleStop},
		{"server died after saving it", false, (*Service).SaveSpannedStop},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			f := newSweepDBFixture(t)
			f.exec(t, `UPDATE watch_provider_connections SET export_watched_enabled=false,
				rate_limited_until=CASE WHEN $2 THEN now()+interval '1 hour' END WHERE id=$1`, f.conn.ID, tt.throttled)
			play := f.addPlay(t, "first-episode", "stop", "stopped", 5*time.Hour)
			f.exec(t, `UPDATE watch_provider_scrobble_sessions SET stop_sent_at=now() WHERE playback_session_id=$1`, play)
			sent := make(chan ScrobbleEvent, 2)
			service := NewService(f.repo, registryWith(t, f.keeper(func(event ScrobbleEvent) error {
				sent <- event
				return nil
			})))
			event := ScrobbleEvent{
				PlaybackSessionID: play, UserID: f.conn.UserID, ProfileID: f.conn.ProfileID, PositionSeconds: 6900, DurationSeconds: 7200, OccurredAt: time.Now(),
			}.SpannedEpisode(testMovieMediaID, "history-2")
			if err := tt.submit(service, ctx, event); err != nil {
				t.Fatal(err)
			}
			waitForScrobbleQueues(t, service)
			if len(sent) != 0 {
				t.Fatal("the stop was sent at once")
			}
			f.exec(t, `UPDATE watch_provider_connections SET rate_limited_until=NULL WHERE id=$1`, f.conn.ID)
			f.exec(t, `UPDATE watch_provider_scrobble_sessions SET updated_at=now()-interval '5 hours' WHERE playback_session_id=$1`, event.PlaybackSessionID)
			for range 2 { // the second finds it delivered
				if err := service.SweepOpenScrobbles(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if len(sent) != 1 {
				t.Fatalf("the sweep sent %d stops, want 1", len(sent))
			}
			if got := <-sent; got.MediaItemID != testMovieMediaID || !got.Completed {
				t.Fatalf("sent %+v, want the finished episode", got)
			}
		})
	}
}

// Slow providers can keep a sweep busy long enough for the viewer to play one
// of its later titles again. The old position must not follow the new one.
func TestScrobbleSweepSkipsAPlayRepeatedMeanwhileDB(t *testing.T) {
	for _, mirror := range []bool{false, true} {
		t.Run(fmt.Sprintf("mirror=%v", mirror), func(t *testing.T) {
			ctx := t.Context()
			f := newSweepDBFixture(t)
			f.addPlay(t, "movie-first", "stop", "stopped", 40*time.Minute)
			f.addPlay(t, "movie-second", "stop", "stopped", 30*time.Minute)
			var sent []string
			onStop := func(event ScrobbleEvent) error {
				sent = append(sent, event.MediaItemID)
				again := f.addPlay(t, "movie-second", "stop", "stopped", 5*time.Minute)
				f.exec(t, `UPDATE watch_provider_scrobble_sessions SET stop_sent_at=now(),updated_at=now(),started_at=now()-interval '10 minutes' WHERE playback_session_id=$1`, again)
				return nil
			}
			var provider Provider = f.keeper(onStop)
			if mirror {
				provider = f.mirror(onStop)
			}
			if err := NewService(f.repo, registryWith(t, provider)).SweepOpenScrobbles(ctx); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(sent, []string{"movie-first"}) {
				t.Fatalf("sent %v, want only movie-first", sent)
			}
		})
	}
}

// The sweep rewrites the time of each play it takes. That must not look like a
// new report and hold back another missed play of the title.
func TestScrobbleSweepSendsTwoMissedPlaysOfATitleDB(t *testing.T) {
	f := newSweepDBFixture(t)
	endedLast := f.addPlay(t, testMovieMediaID, "pause", "stopped", 20*time.Minute)
	f.exec(t, `UPDATE watch_provider_scrobble_sessions SET updated_at=updated_at-interval '5 minutes' WHERE playback_session_id=$1`, endedLast)
	reportedLast := f.addPlay(t, testMovieMediaID, "stop", "stopped", 22*time.Minute)
	var sent []string
	service := NewService(f.repo, registryWith(t, f.mirror(func(event ScrobbleEvent) error {
		sent = append(sent, event.PlaybackSessionID)
		return nil
	})))
	if err := service.SweepOpenScrobbles(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 2 || !slices.Contains(sent, reportedLast) || !slices.Contains(sent, endedLast) {
		t.Fatalf("sent stops of %v, want %s and %s", sent, reportedLast, endedLast)
	}
}

// A provider that keys by title would end its current session on the stop of
// another play. That stop waits for the live play, even one that started first
// and was resumed, and is then sent for a provider that keys by session. It
// reports its own play: the other position may belong to another account.
func TestScrobbleSweepWaitsForAnotherPlayDB(t *testing.T) {
	for _, resumed := range []bool{false, true} {
		t.Run(fmt.Sprintf("resumed=%v", resumed), func(t *testing.T) {
			ctx := t.Context()
			f := newSweepDBFixture(t)
			swept := f.addPlay(t, testMovieMediaID, "stop", "stopped", 5*time.Hour)
			other := f.addPlay(t, testMovieMediaID, "start", "playing", time.Hour)
			if resumed {
				f.exec(t, `UPDATE watch_provider_scrobble_sessions SET started_at=started_at-interval '1 day' WHERE playback_session_id=$1`, other)
			}
			var sent []ScrobbleEvent
			service := NewService(f.repo, registryWith(t, f.mirror(func(event ScrobbleEvent) error {
				sent = append(sent, event)
				return nil
			})))
			if err := service.SweepOpenScrobbles(ctx); err != nil {
				t.Fatal(err)
			}
			if len(sent) != 0 {
				t.Fatalf("sent %+v while another play of the title was live", sent)
			}
			f.exec(t, `UPDATE playback_session_lifecycle SET state='stopped',end_reason='stopped',updated_at=now()-interval '10 minutes'
				WHERE session_id=$1::uuid`, other)
			f.exec(t, `UPDATE watch_provider_scrobble_sessions SET last_action='stop',stop_sent_at=updated_at,last_progress=4000 WHERE playback_session_id=$1`, other)
			if err := service.SweepOpenScrobbles(ctx); err != nil {
				t.Fatal(err)
			}
			if len(sent) != 1 || sent[0].PlaybackSessionID != swept || sent[0].PositionSeconds != 1000 {
				t.Fatalf("sent %+v, want one stop of %s at its own position", sent, swept)
			}
		})
	}
}

// Servers start together after a deploy, and an undelivered stop stays open
// while it is being sent, so a second sweep must wait for the first.
func TestScrobbleSweepRunsOnOneServerDB(t *testing.T) {
	ctx := t.Context()
	f := newSweepDBFixture(t)
	f.addPlay(t, testMovieMediaID, "stop", "stopped", 20*time.Minute)
	resent := 0
	// A repository of its own shares only the database, as another server does.
	second := NewService(NewPostgresRepository(f.repo.pool, f.repo.cipher), registryWith(t, f.mirror(func(ScrobbleEvent) error {
		resent++
		return nil
	})))
	sent := 0
	first := NewService(f.repo, registryWith(t, f.mirror(func(ScrobbleEvent) error {
		sent++
		waiting, cancel := context.WithCancel(ctx)
		defer cancel()
		result := make(chan error, 1)
		go func() { result <- second.SweepOpenScrobbles(waiting) }()
		for blocked := false; !blocked; {
			if err := f.repo.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype='advisory' AND classid=$1 AND NOT granted
				AND database=(SELECT oid FROM pg_database WHERE datname=current_database()))`, scrobbleSweepLockClass).Scan(&blocked); err != nil {
				t.Error(err)
				break
			}
			if len(result) > 0 {
				t.Error("a second server swept while the first was sending")
				break
			}
		}
		cancel()
		<-result
		return nil
	})))
	if err := first.SweepOpenScrobbles(ctx); err != nil {
		t.Fatal(err)
	}
	if err := second.SweepOpenScrobbles(ctx); err != nil {
		t.Fatal(err)
	}
	if sent != 1 || resent != 0 {
		t.Fatalf("first server sent %d stops and the second %d, want 1 and 0", sent, resent)
	}
}

// A viewing that moved to another screen keeps the first screen's session ID,
// whose own play has ended. The provider must not hear that the viewing ended
// until the last screen stops.
func TestScrobbleSweepFollowsAMovedViewingDB(t *testing.T) {
	for _, mirror := range []bool{false, true} {
		t.Run(fmt.Sprintf("mirror=%v", mirror), func(t *testing.T) {
			ctx := t.Context()
			f := newSweepDBFixture(t)
			first := f.addPlay(t, testMovieMediaID, "pause", "stopped", 2*time.Hour)
			second := f.moveViewing(t, first, "playing")
			f.exec(t, `UPDATE watch_provider_scrobble_sessions SET last_error='offline' WHERE playback_session_id=$1`, first)
			var sent []ScrobbleEvent
			onEvent := func(event ScrobbleEvent) error {
				sent = append(sent, event)
				return nil
			}
			var provider Provider = f.keeper(onEvent)
			if mirror {
				provider = f.mirror(onEvent)
			}
			service := NewService(f.repo, registryWith(t, provider))
			if err := service.SweepOpenScrobbles(ctx); err != nil {
				t.Fatal(err)
			}
			if len(sent) != 0 {
				t.Fatalf("sent %+v while the second screen was playing", sent)
			}
			var ended time.Time
			if err := f.repo.pool.QueryRow(ctx, `UPDATE playback_session_lifecycle SET state='stopped',end_reason='expired',updated_at=now()-interval '10 minutes'
				WHERE session_id=$1::uuid RETURNING updated_at`, second).Scan(&ended); err != nil {
				t.Fatal(err)
			}
			if err := service.SweepOpenScrobbles(ctx); err != nil {
				t.Fatal(err)
			}
			if len(sent) != 1 || sent[0].PlaybackSessionID != first || sent[0].PositionSeconds != 1000 || !sent[0].OccurredAt.Equal(ended) {
				t.Fatalf("sent %+v, want one event of %s at 1000, dated %v", sent, first, ended)
			}
		})
	}
}
