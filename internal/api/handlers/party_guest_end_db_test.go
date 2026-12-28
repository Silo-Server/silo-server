package handlers

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/playback/connectionstore"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/watchtogether"
)

// endReasonOf is why the guest's seat ended, or "" while it has not.
func (w *partyGuestWorld) endReasonOf(guest string) string {
	w.t.Helper()
	var reason string
	if err := w.pool.QueryRow(w.t.Context(), `SELECT end_reason FROM watch_together_guests WHERE id=$1`, guest).Scan(&reason); err != nil {
		w.t.Fatal(err)
	}
	return reason
}

func (w *partyGuestWorld) historyRows(session string) int {
	w.t.Helper()
	return w.count(`SELECT count(*) FROM admin_playback_history WHERE session_id=$1`, session)
}

// Every way a guest can lose the stream is only a committed change to the
// database here: the server that made it is gone, and so is the one that plays
// the stream. The sweep of any other server ends it.
func TestPartyGuestStreamEndsDB(t *testing.T) {
	pool := partyGuestTestDB(t)
	run := func(name string, test func(*testing.T, *partyGuestWorld)) {
		t.Run(name, func(t *testing.T) { test(t, newPartyGuestWorld(t, pool)) })
	}

	const stopHost = `UPDATE playback_v3_attempts SET stopped_at=now()-$2::interval WHERE session_id=$1::uuid`
	for _, end := range []struct {
		name   string
		change func(*partyGuestWorld)
		seat   string
		plays  bool
	}{
		{"nothing changed", func(*partyGuestWorld) {}, "", true},
		{"the guest left", func(w *partyGuestWorld) {
			if err := w.rooms.EndGuest(w.t.Context(), w.guest.GuestID, watchtogether.GuestEndLeft); err != nil {
				w.t.Fatal(err)
			}
		}, watchtogether.GuestEndLeft, false},
		{"the party ended", func(w *partyGuestWorld) {
			w.exec(`UPDATE watch_together_rooms SET phase='ended' WHERE id=$1`, w.room)
		}, watchtogether.GuestEndRoomEnded, false},
		{"the party went back to the lobby", func(w *partyGuestWorld) {
			w.exec(`UPDATE watch_together_rooms SET phase='lobby' WHERE id=$1`, w.room)
		}, "", false},
		{"the next title", func(w *partyGuestWorld) {
			w.exec(`UPDATE watch_together_rooms SET selection_revision=4 WHERE id=$1`, w.room)
		}, "", false},
		{"the host may not invite guests", func(w *partyGuestWorld) {
			w.exec(`UPDATE users SET watch_party_guests_allowed=false WHERE id=$1`, w.user)
		}, watchtogether.GuestEndNotAllowed, false},
		{"the host's account was disabled", func(w *partyGuestWorld) {
			w.exec(`UPDATE users SET enabled=false WHERE id=$1`, w.user)
		}, watchtogether.GuestEndNotAllowed, false},
		{"the host signed out", func(w *partyGuestWorld) {
			w.exec(`UPDATE auth_sessions SET revoked_at=now() WHERE id=$1`, w.login)
		}, "", false},
		{"the host stopped a minute ago", func(w *partyGuestWorld) { w.exec(stopHost, w.host, "1 minute") }, "", true},
		{"the host stopped three minutes ago", func(w *partyGuestWorld) { w.exec(stopHost, w.host, "3 minutes") }, "", false},
		{"the host restarted", func(w *partyGuestWorld) {
			w.exec(stopHost, w.host, "3 minutes")
			next := uuid.NewString()
			if err := w.plans.SaveAttempt(w.t.Context(), playback.AttemptRecordV3{UserID: w.user, ProfileID: w.profile, LoginSessionID: w.login,
				RequestedMediaFileID: w.file.ID, EffectiveMediaFileID: w.file.ID, PlaybackAttemptID: uuid.NewString(), SessionID: next,
				CurrentPlanID: "host-plan", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
				w.t.Fatal(err)
			}
			w.exec(`UPDATE watch_together_rooms SET runtime=jsonb_set(runtime,ARRAY['members',host_user_id::text||':'||host_profile_id,'session_id'],to_jsonb($2::text)) WHERE id=$1`, w.room, next)
		}, "", true},
		{"the server switched guests off", func(w *partyGuestWorld) {
			w.exec(`UPDATE server_settings SET value='false' WHERE key='watch_party.guests_enabled'`)
			w.t.Cleanup(func() {
				_, _ = w.pool.Exec(context.Background(), `UPDATE server_settings SET value='true' WHERE key='watch_party.guests_enabled'`)
			})
		}, watchtogether.GuestEndDisabled, false},
	} {
		run(end.name, func(t *testing.T, w *partyGuestWorld) {
			session := w.mustStart(w.server(nil), "attempt-played")
			end.change(w)
			w.server(nil).playback.sweepPartyGuests(t.Context())
			if end.plays {
				w.requireLive(session)
			} else {
				w.requireLive()
			}
			if got := w.endReasonOf(w.guest.GuestID); got != end.seat {
				t.Errorf("seat ended with %q, want %q", got, end.seat)
			}
		})
	}

	// Nothing is left to say the session was a guest's but its stream row.
	run("the host's account was deleted", func(t *testing.T, w *partyGuestWorld) {
		w.mustStart(w.server(nil), "attempt-played")
		w.exec(`DELETE FROM users WHERE id=$1`, w.user)
		w.server(nil).playback.sweepPartyGuests(t.Context())
		w.requireLive()
	})
	run("the media file was deleted", func(t *testing.T, w *partyGuestWorld) {
		w.mustStart(w.server(nil), "attempt-played")
		w.exec(`DELETE FROM media_files WHERE id=$1`, w.file.ID)
		w.server(nil).playback.sweepPartyGuests(t.Context())
		w.requireLive()
	})

	run("the guest's own stop leaves the seat", func(t *testing.T, w *partyGuestWorld) {
		server := w.server(nil)
		session := w.mustStart(server, "attempt-played")
		stop := PlaybackStopCommand{StopID: uuid.NewString()}
		if _, err := server.Stop(t.Context(), w.addGuest("Grace"), partyGuestTestCaller, session, stop); err == nil {
			t.Fatal("another guest stopped the stream")
		}
		w.requireLive(session)
		if _, err := server.Stop(t.Context(), w.guest, partyGuestTestCaller, session, stop); err != nil {
			t.Fatal(err)
		}
		server.playback.sweepPartyGuests(t.Context())
		w.requireLive()
		if got := w.endReasonOf(w.guest.GuestID); got != "" {
			t.Fatalf("seat ended with %q", got)
		}
	})

	run("a leaving guest's stream ends at once", func(t *testing.T, w *partyGuestWorld) {
		w.mustStart(w.server(nil), "attempt-played")
		if err := w.rooms.EndGuest(t.Context(), w.guest.GuestID, watchtogether.GuestEndLeft); err != nil {
			t.Fatal(err)
		}
		if err := w.server(nil).EndAll(t.Context(), w.guest.GuestID); err != nil {
			t.Fatal(err)
		}
		w.requireLive()
	})

	run("two sweeps record one play", func(t *testing.T, w *partyGuestWorld) {
		session := w.mustStart(w.server(nil), "attempt-played")
		w.exec(`UPDATE watch_together_rooms SET phase='ended' WHERE id=$1`, w.room)
		var sweeps sync.WaitGroup
		for _, server := range []*PartyGuestPlayback{w.server(nil), w.server(nil)} {
			sweeps.Go(func() { server.playback.sweepPartyGuests(t.Context()) })
		}
		sweeps.Wait()
		w.requireLive()
		if rows := w.historyRows(session); rows != 1 {
			t.Fatalf("%d history rows, want 1", rows)
		}
	})

	// A server can stop between any two steps of an end.
	for _, crash := range []string{"after the attempt stopped", "after the end was claimed"} {
		run("a crash "+crash, func(t *testing.T, w *partyGuestWorld) {
			session := w.mustStart(w.server(nil), "attempt-played")
			w.exec(`UPDATE watch_together_rooms SET phase='ended' WHERE id=$1`, w.room)
			if err := w.rooms.RevokeGuestStreams(t.Context()); err != nil {
				t.Fatal(err)
			}
			if _, _, err := w.plans.StopAttempt(t.Context(), session, partyGuestStopID(session), nil); err != nil {
				t.Fatal(err)
			}
			if crash == "after the end was claimed" {
				// The dead server's claim has lapsed.
				if claimed, err := w.plans.ClaimStopFinalization(t.Context(), session, time.Now().Add(-time.Second)); err != nil || !claimed {
					t.Fatalf("claim = %t, %v", claimed, err)
				}
			}
			w.server(nil).playback.sweepPartyGuests(t.Context())
			w.requireLive()
			if rows := w.historyRows(session); rows != 1 {
				t.Fatalf("%d history rows, want 1", rows)
			}
		})
	}

	run("Redis is down for the end", func(t *testing.T, w *partyGuestWorld) {
		session := w.mustStart(w.server(nil), "attempt-played")
		w.exec(`DELETE FROM users WHERE id=$1`, w.user)
		sweeper := w.server(nil).playback
		address := w.redis.Addr()
		w.redis.Close()
		sweeper.sweepPartyGuests(t.Context())
		if open := w.count(`SELECT count(*) FROM watch_together_guest_streams WHERE session_id=$1::uuid AND ended_at IS NULL`, session); open != 1 {
			t.Fatalf("%d open rows without a deny marker, want 1", open)
		}
		if err := w.redis.StartAddr(address); err != nil {
			t.Fatal(err)
		}
		// A marker is written at most once every few seconds while Redis fails.
		retry, giveUp := time.NewTicker(100*time.Millisecond), time.After(30*time.Second)
		defer retry.Stop()
		for w.count(`SELECT count(*) FROM watch_together_guest_streams WHERE session_id=$1::uuid AND ended_at IS NULL`, session) > 0 {
			sweeper.sweepPartyGuests(t.Context())
			select {
			case <-retry.C:
			case <-giveUp:
				t.Fatal("the row never closed")
			}
		}
		w.requireLive()
	})

	run("one stream that cannot end", func(t *testing.T, w *partyGuestWorld) {
		w.exec(`INSERT INTO watch_together_guest_streams(attempt_id,guest_id,room_id,host_user_id,host_profile_id,host_login_session_id,display_name,file_id,selection_revision,start_position,session_id,created_at,revoked_at)
			SELECT $1||n,gen_random_uuid(),$1,$2,$3,$4,'Guest',$5,3,0,CASE WHEN n%2=0 THEN gen_random_uuid() END,now()-n*interval '1 second',now() FROM generate_series(1,250) n`,
			w.room, w.user, w.profile, w.login, w.file.ID)
		stuck := w.room + "200"
		w.server(&stuckPartyGuestStream{PartyGuestAuthority: w.rooms, attempt: stuck}).playback.sweepPartyGuests(t.Context())
		if open := w.count(`SELECT count(*) FROM watch_together_guest_streams WHERE room_id=$1 AND ended_at IS NULL`, w.room); open != 1 {
			t.Fatalf("%d rows are still open, want only the stuck one", open)
		}
	})

	run("an administrator ends the stream", func(t *testing.T, w *partyGuestWorld) {
		session := w.mustStart(w.server(nil), "attempt-played")
		steps := &partyGuestSteps{PartyGuestAuthority: w.rooms, endSeat: errors.New("connection refused")}
		other := w.server(steps).playback
		if err := other.endSessionAsAdmin(t.Context(), session); err == nil {
			t.Fatal("an end that left the seat open was reported as done")
		}
		w.requireLive(session)

		steps.endSeat = nil
		if err := other.endSessionAsAdmin(t.Context(), session); err != nil {
			t.Fatal(err)
		}
		if got := w.endReasonOf(w.guest.GuestID); got != watchtogether.GuestEndAdmin {
			t.Fatalf("seat ended with %q", got)
		}
		if err := other.endSessionAsAdmin(t.Context(), session); !errors.Is(err, ErrSessionEndedByAdmin) {
			t.Fatalf("repeat = %v, want already ended", err)
		}
		other.sweepPartyGuests(t.Context())
		w.requireLive()
		if err := other.endSessionAsAdmin(t.Context(), session); !errors.Is(err, ErrSessionEndedByAdmin) {
			t.Fatalf("repeat after the sweep = %v, want already ended", err)
		}
	})

	run("the party ended the stream before the administrator", func(t *testing.T, w *partyGuestWorld) {
		session := w.mustStart(w.server(nil), "attempt-played")
		w.exec(`UPDATE watch_together_rooms SET selection_revision=4 WHERE id=$1`, w.room)
		other := w.server(nil).playback
		other.sweepPartyGuests(t.Context())
		if err := other.endSessionAsAdmin(t.Context(), session); !errors.Is(err, ErrSessionEndedByAdmin) {
			t.Fatalf("end = %v, want already ended", err)
		}
		if got := w.endReasonOf(w.guest.GuestID); got != watchtogether.GuestEndAdmin {
			t.Fatalf("seat ended with %q", got)
		}
	})

	run("an administrator's server died after the seat", func(t *testing.T, w *partyGuestWorld) {
		session := w.mustStart(w.server(nil), "attempt-played")
		if guest, err := w.rooms.EndGuestBySession(t.Context(), session, watchtogether.GuestEndAdmin); err != nil || !guest {
			t.Fatalf("end seat = %t, %v", guest, err)
		}
		w.server(nil).playback.sweepPartyGuests(t.Context())
		w.requireLive()
	})

	run("the guest's viewing stays out of the host's records", func(t *testing.T, w *partyGuestWorld) {
		server := w.server(nil)
		store := newPlaybackTestStore(t)
		server.playback.StoreProvider, server.playback.DeviceSightings = testUserStoreProvider{store: store}, NewDeviceSightings()
		server.playback.Connections = &connectionstore.Store{Pool: pool}
		req := partyGuestRequest("attempt-measured-" + w.room)
		req.ClientFeatures = append(req.ClientFeatures, playback.FeatureBufferingQualityV1)
		estimate := 20_000
		req.BandwidthEstimateKbps, req.BandwidthEstimateSource = &estimate, "observed_rebuffer"
		caller := partyGuestTestCaller
		caller.DeclaredDevice = NewDeviceMetadata("guest-device", "Guest browser", "web")
		ctx := clientip.SetContext(t.Context(), "203.0.113.7")
		started, err := server.Start(ctx, w.guest, caller, 3, req)
		if err != nil || started.PlaybackPlan == nil {
			t.Fatalf("start: %v, %+v", err, started.Terminal)
		}
		session := started.SessionID
		server.playback.waitForPlaybackStartSideEffectsV3(ctx, session)
		devices, err := store.(userstore.DeviceRegistry).ListDevices(t.Context())
		if err != nil || len(devices) != 0 {
			t.Errorf("the guest's browser is a device of the host: %+v, %v", devices, err)
		}
		if live, err := server.playback.sessionMgr.GetSession(session); err != nil || live.DeviceID != "guest-device" {
			t.Errorf("the live session is %+v, %v, want the guest's device", live, err)
		}
		if _, err := server.Progress(t.Context(), w.guest, partyGuestTestCaller, session, PlaybackProgressCommand{Sequence: 1, Position: 3500}); err != nil {
			t.Fatal(err)
		}
		if _, err := server.Stop(t.Context(), w.guest, partyGuestTestCaller, session, PlaybackStopCommand{StopID: uuid.NewString()}); err != nil {
			t.Fatal(err)
		}
		for _, profile := range []string{w.profile, w.guest.ProfileID()} {
			progress, err := store.GetProgress(t.Context(), profile, w.file.ContentID)
			if err != nil || progress != nil {
				t.Errorf("profile %s has progress %+v, %v", profile, progress, err)
			}
			history, err := store.ListHistory(t.Context(), profile, 10, 0)
			if err != nil || len(history) != 0 {
				t.Errorf("profile %s has history %+v, %v", profile, history, err)
			}
		}
		if kept := w.count(`SELECT count(*) FROM playback_connections WHERE user_id=$1`, w.user); kept != 0 {
			t.Errorf("%d connections of the guest were kept for the host", kept)
		}
		var name string
		if err := w.pool.QueryRow(t.Context(), `SELECT profile_name FROM admin_playback_history WHERE session_id=$1`, session).Scan(&name); err != nil || name != "Ada" {
			t.Fatalf("admin history names %q, %v, want the guest", name, err)
		}
	})

	run("the host's lists leave the guest out", func(t *testing.T, w *partyGuestWorld) {
		session := w.mustStart(w.server(nil), "attempt-played")
		w.exec(`INSERT INTO playback_sessions_sync(session_id,user_id,profile_id,media_file_id,play_method,reporting_node,started_at,updated_at,last_sync_at,is_paused)
			VALUES($1,$2,$3,$4,'direct_play','node-1',now(),now(),now(),false)`, session, w.user, w.guest.ProfileID(), w.file.ID)
		loader := NewPlaybackSessionsLoader(pool, nil, nil)
		loader.PartyGuestNames = w.rooms.GuestNames
		listed, err := loader.Load(t.Context(), PlaybackSessionsQuery{UserID: w.user, Lifecycle: true})
		if err != nil || len(listed) != 1 || listed[0].SessionID != session || !listed[0].WatchPartyGuest || listed[0].ProfileName != "Ada" {
			t.Fatalf("an administrator sees %+v, %v, want the guest by name", listed, err)
		}
		listed, err = loader.Load(t.Context(), PlaybackSessionsQuery{UserID: w.user, Lifecycle: true, ExcludePartyGuests: true})
		if err != nil || len(listed) != 0 {
			t.Fatalf("the household sees %+v, %v", listed, err)
		}
	})

	run("the server's totals count the guest and its people do not", func(t *testing.T, w *partyGuestWorld) {
		window := AdminInsightsWindowQuery{Range: "7d", TZ: "UTC"}
		activity := func(q AdminInsightsWindowQuery) AdminInsightsActivitySummary {
			t.Helper()
			got, err := (&AdminInsightsProvider{pool: pool}).Activity(t.Context(), q)
			if err != nil {
				t.Fatal(err)
			}
			return got.Summary
		}
		before := activity(window)
		w.exec(`INSERT INTO admin_playback_history(session_id,user_id,profile_id,profile_name,media_file_id,play_method,started_at,ended_at,watched_seconds,duration_seconds,played_seconds,measured)
			SELECT gen_random_uuid()::text,$1,who.id,who.name,$4,'direct',now()-interval '1 hour',now(),3000,3600,3000,true
			FROM (VALUES($2::text,'Host'),($3::text,'Ada')) who(id,name)`, w.user, w.profile, w.guest.ProfileID(), w.file.ID)
		if after := activity(window); after.Plays != before.Plays+2 || after.UniqueProfiles != before.UniqueProfiles+1 {
			t.Errorf("server totals went from %d plays by %d profiles to %d by %d, want both plays and one profile more",
				before.Plays, before.UniqueProfiles, after.Plays, after.UniqueProfiles)
		}
		window.UserID = w.user
		if host := activity(window); host.Plays != 1 {
			t.Errorf("the host's own activity has %d plays, want 1", host.Plays)
		}
		window.UserID = 0
		people, err := (&AdminInsightsProvider{pool: pool}).People(t.Context(), AdminInsightsPeopleQuery{AdminInsightsWindowQuery: window, Sort: "watch_time", Dir: "desc", Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		for _, account := range people.Accounts {
			if account.UserID == w.user && account.Plays != 1 {
				t.Errorf("the host has %d plays, want only their own", account.Plays)
			}
		}
		for _, profile := range people.TopProfiles {
			if profile.ProfileID == w.guest.ProfileID() {
				t.Errorf("the guest is ranked as a profile: %+v", profile)
			}
		}
	})

	run("a guest who was refused has a name", func(t *testing.T, w *partyGuestWorld) {
		w.exec(`INSERT INTO playback_start_refusals(user_id,profile_id,media_item_id,media_file_id,reason)
			VALUES($1,$2,'item',$4,'stream_limit_reached'),($1,$3,'item',$4,'stream_limit_reached')`,
			w.user, w.guest.ProfileID(), playback.PartyGuestProfileID(uuid.NewString()), w.file.ID)
		problems, err := queryAdminInsightsProblems(t.Context(), pool, AdminInsightsProblemsQuery{AdminInsightsWindowQuery: AdminInsightsWindowQuery{Range: "7d", TZ: "UTC"}, Legacy: true})
		if err != nil {
			t.Fatal(err)
		}
		names := map[string]bool{}
		for _, refusal := range problems.Refusals {
			if refusal.UserID == w.user {
				names[refusal.ProfileName] = true
			}
		}
		if len(names) != 2 || !names["Ada"] || !names[""] {
			t.Fatalf("refused guests are named %v, want Ada and one without a name", names)
		}
	})

	run("a guest only reaches their own stream", func(t *testing.T, w *partyGuestWorld) {
		server := w.server(nil)
		session := w.mustStart(server, "attempt-played")
		other := w.addGuest("Grace")
		_, err := server.Progress(t.Context(), other, partyGuestTestCaller, session, PlaybackProgressCommand{Sequence: 1, Position: 10})
		requirePlaybackError(t, err, 404, "session_not_found", "")
		_, err = server.Progress(t.Context(), w.guest, partyGuestTestCaller, w.host, PlaybackProgressCommand{Sequence: 1, Position: 10})
		requirePlaybackError(t, err, 410, "playback_session_ended", "watch_party")
		host := PlaybackCaller{UserID: w.user, ProfileID: w.profile, InstallationID: serviceInstallation}
		if _, err := server.playback.StopPlaybackV2(newAuthorizedPlaybackContext(), host, session, PlaybackStopCommand{StopID: uuid.NewString()}); err == nil {
			t.Fatal("the host's profile stopped the guest's stream")
		}
		w.requireLive(session)
	})
}

// The host's account runs the guest's session but does not own it, also in a
// request that selected no profile, which may read any other session.
func TestMayReadSessionOfPartyGuest(t *testing.T) {
	guest := playback.PartyGuestProfileID("66666666-6666-4666-8666-666666666666")
	for _, test := range []struct {
		selected, session string
		want              bool
	}{
		{guest, guest, true}, {"", guest, false}, {"host", guest, false}, {guest, "host", false},
		{"", "host", true}, {"host", "", true}, {"host", "host", true}, {"host", "other", false},
	} {
		if got := mayReadSessionOf(test.selected, test.session); got != test.want {
			t.Errorf("profile %q reads the session of %q = %t, want %t", test.selected, test.session, got, test.want)
		}
	}
}

// stuckPartyGuestStream cannot close one stream.
type stuckPartyGuestStream struct {
	watchtogether.PartyGuestAuthority
	attempt string
}

func (s *stuckPartyGuestStream) FinishGuestStream(ctx context.Context, attempt string, revoke bool) error {
	if attempt == s.attempt {
		return errors.New("connection refused")
	}
	return s.PartyGuestAuthority.FinishGuestStream(ctx, attempt, revoke)
}
