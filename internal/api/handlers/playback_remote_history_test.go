package handlers

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/playback/planstore"
	"github.com/Silo-Server/silo-server/internal/playback/remotehistory"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

type remoteHistoryPlans struct {
	*playback.MemoryPlanStoreV3
	policy remotehistory.Policy
}

func (s remoteHistoryPlans) RemoteHistory(context.Context, int, string, string) (remotehistory.Policy, error) {
	return s.policy, nil
}

func TestRemoteHistoryDisabledPreservesOrdinaryPlayback(t *testing.T) {
	f := newPlaybackServiceFixture(t)
	f.handler.PlanStoreV3 = remoteHistoryPlans{f.handler.PlanStoreV3.(*playback.MemoryPlanStoreV3), remotehistory.Policy{ViewingID: uuid.NewString()}}
	owner, err := f.handler.playbackHistory(f.ctx, f.session)
	if err != nil || !owner.Writer || owner.ViewingID != "" {
		t.Fatalf("disabled Remote used the remote ownership policy: %+v, %v", owner, err)
	}
}

func TestRemoteHistoryEffects(t *testing.T) {
	root := uuid.NewString()
	for _, tc := range []struct {
		name               string
		writer, checkpoint bool
		position           float64
	}{
		{"follower", false, false, 450},
		{"source yielding", true, true, 900},
		{"source yielded before finalization", false, true, 900},
		{"last screen", true, false, 900},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPlaybackServiceFixture(t)
			store := newPlaybackTestStore(t)
			provider := &recordingPlaybackWatchScrobbler{}
			f.handler.WatchScrobbler = provider
			f.handler.StoreProvider = testUserStoreProvider{store: store}
			f.handler.fileResolver = testPlaybackFileResolver{file: &models.MediaFile{ID: 100, ContentID: "movie", Duration: 3600}}
			command := PlaybackStopCommand{StopID: uuid.NewString(), Sequence: 2, Position: new(900.0)}
			f.handler.RemoteHistoryEnabled = true
			plans := remoteHistoryPlans{f.handler.PlanStoreV3.(*playback.MemoryPlanStoreV3), remotehistory.Policy{
				ViewingID: root, Writer: tc.writer, Checkpoint: tc.checkpoint, StopID: command.StopID,
			}}
			f.handler.PlanStoreV3 = plans
			if err := store.UpdateProgress(t.Context(), f.caller.ProfileID, "movie", 450, 3600, f.handler.playbackThresholds(f.ctx)); err != nil {
				t.Fatal(err)
			}
			if _, err := f.handler.ApplyProgressV2(f.ctx, f.caller, f.session.ID, PlaybackProgressCommand{Sequence: 1, Position: 800}); err != nil {
				t.Fatal(err)
			}
			if current, err := f.manager.GetSession(f.session.ID); err != nil || current.Position != 800 {
				t.Fatalf("live sample lost: %v %v", current, err)
			}
			stopped, err := f.handler.StopPlaybackV2(f.ctx, f.caller, f.session.ID, command)
			if err != nil {
				t.Fatal(err)
			}
			if (stopped.HistoryID != "") != (tc.writer && !tc.checkpoint) {
				t.Errorf("unexpected history %#v", stopped)
			}
			if tc.writer && !tc.checkpoint {
				if len(provider.stops) != 1 || provider.stops[0].PlaybackSessionID != root {
					t.Fatal("final provider stop did not use the original viewing")
				}
			} else if len(provider.stops)+len(provider.pauses) != 0 {
				t.Fatal("an intermediate stop ended playback for providers")
			}
			progress, err := store.GetProgress(t.Context(), f.caller.ProfileID, "movie")
			if err != nil || progress == nil || progress.PositionSeconds != tc.position {
				t.Fatalf("progress=%+v err=%v, want %.1f", progress, err, tc.position)
			}
			if !tc.writer && tc.checkpoint {
				// Replay the delayed checkpoint after the viewer has sought back.
				if err := store.SetProgress(f.ctx, f.caller.ProfileID, "movie", 300, 3600, f.handler.playbackThresholds(f.ctx)); err != nil {
					t.Fatal(err)
				}
				receipt, _, err := plans.StopAttempt(f.ctx, f.session.ID, command.StopID, nil)
				if err != nil {
					t.Fatal(err)
				}
				f.session.Position = *command.Position
				result := f.handler.persistStopAndHistory(f.handler.withNativeStop(f.ctx, nil, f.session.ID, receipt), f.session)
				if result.WatchStateErr != nil || result.ProgressWritten {
					t.Fatalf("recovered checkpoint superseded a newer seek: %+v", result)
				}
			}
		})
	}
}

// No roster refresh is guaranteed between stops. The first stop may
// checkpoint, but must leave the terminal commit for the last screen.
func TestRemoteLastScreenHistoryDB(t *testing.T) {
	for _, scenario := range []string{"natural", "stop all", "partial stop", "both stops pending", "late start"} {
		for _, backend := range []string{"postgres", "sqlite"} {
			t.Run(scenario+"/"+backend, func(t *testing.T) {
				_, pool, user := lifecycleTestDB(t)
				ctx := apimw.SetClaims(newAuthorizedPlaybackContext(), &auth.Claims{UserID: user, Role: "user", TokenType: auth.TokenTypeAccess})
				file := lifecycleTestFile(t, ctx, pool)
				const profile = "profile-1"
				must := func(err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
				}
				mgr := playback.NewSessionManager(2, 2)
				h := newKeyedPlaybackHandler(mgr)
				h.InstallationID = serviceInstallation
				h.RemoteHistoryEnabled = true
				h.PlanStoreV3 = planstore.NewPostgres(pool)
				h.fileResolver = testPlaybackFileResolver{file: &models.MediaFile{ID: file, ContentID: "movie", Duration: 3600}}
				provider := &recordingPlaybackWatchScrobbler{}
				h.WatchScrobbler = provider
				h.StoreProvider = pgstore.NewPostgresProvider(pool)
				if backend == "sqlite" {
					h.StoreProvider = testUserStoreProvider{store: newPlaybackTestStore(t)}
				}
				store, err := h.StoreProvider.ForUser(ctx, user)
				must(err)
				if backend == "postgres" {
					must(store.CreateProfile(ctx, userstore.Profile{ID: profile, Name: "Viewer"}))
				}
				_, err = pool.Exec(ctx, "INSERT INTO playback_remote_profiles(user_id,profile_id) VALUES ($1,$2)", user, profile)
				must(err)
				start := func(attempt string) string {
					t.Helper()
					play, err := mgr.StartSession(user, profile, file, playback.PlayDirect, false)
					must(err)
					must(h.PlanStoreV3.SaveAttempt(ctx, playback.AttemptRecordV3{PlaybackAttemptID: attempt, SessionID: play.ID, UserID: user, ProfileID: profile, RequestedMediaFileID: file, EffectiveMediaFileID: file, ExpiresAt: time.Now().Add(time.Hour)}))
					return play.ID
				}
				sync := func(outputs []remotehistory.Output, starts ...remotehistory.Start) {
					t.Helper()
					must(pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return remotehistory.Sync(ctx, tx, user, profile, outputs, starts) }))
				}
				stop := func(id string, pos float64) string {
					t.Helper()
					view, err := h.StopPlaybackV2(ctx, PlaybackCaller{UserID: user, ProfileID: profile, InstallationID: serviceInstallation}, id, PlaybackStopCommand{StopID: uuid.NewString(), Sequence: 1, Position: &pos})
					must(err)
					return view.HistoryID
				}
				leader := remotehistory.Output{SessionID: start(uuid.NewString()), Writer: true}
				join := remotehistory.Start{SourceSessionID: leader.SessionID, AttemptID: uuid.NewString()}
				sync([]remotehistory.Output{leader}, join)
				peer := remotehistory.Output{SessionID: start(join.AttemptID)}
				if scenario == "late start" {
					// The new screen saved its attempt but has not presented a
					// frame. It may never start, so the first stop is final.
					// Its own play must still be saved once it is confirmed.
					first := stop(leader.SessionID, 420)
					peer.Writer = true
					sync([]remotehistory.Output{peer})
					last := stop(peer.SessionID, 960)
					if first == "" || last == "" || first == last || len(provider.stops) != 2 ||
						provider.stops[1].PlaybackSessionID != peer.SessionID || provider.stops[1].PositionSeconds != 960 {
						t.Errorf("stops split across viewings: %q then %q, provider %+v", first, last, provider.stops)
					}
					pos, err := store.GetProgress(ctx, profile, "movie")
					must(err)
					if pos == nil || pos.PositionSeconds != 960 {
						t.Errorf("late screen lost its resume position: %+v", pos)
					}
					return
				}
				leader.Finishing = scenario != "natural"
				sync([]remotehistory.Output{leader, peer})
				if scenario == "both stops pending" {
					// Both replicas recorded their stops before either ran its writers.
					plans := h.PlanStoreV3.(playback.ProgressStoreV3)
					_, _, err = plans.StopAttempt(ctx, leader.SessionID, uuid.NewString(), &playback.ProgressSampleV3{Sequence: 1, Position: 420})
					must(err)
					_, _, err = plans.StopAttempt(ctx, peer.SessionID, uuid.NewString(), &playback.ProgressSampleV3{Sequence: 1, Position: 960})
					must(err)
				}
				if stop(leader.SessionID, 420) != "" || len(provider.stops) != 0 {
					t.Error("leader committed the viewing before the last screen")
				}
				if scenario == "partial stop" {
					peer.Writer = true
					sync([]remotehistory.Output{peer})
				}
				if stop(peer.SessionID, 960) == "" || len(provider.stops) != 1 || provider.stops[0].PlaybackSessionID != leader.SessionID || provider.stops[0].PositionSeconds != 960 {
					t.Errorf("last screen did not close the viewing: %+v", provider.stops)
				}
				pos, err := store.GetProgress(ctx, profile, "movie")
				must(err)
				if pos == nil || pos.PositionSeconds != 960 {
					t.Fatalf("final resume: %+v", pos)
				}
			})
		}
	}
}

func TestRemoteShortStopEndsProviderSession(t *testing.T) {
	for _, pos := range []float64{0, 1} {
		f := newPlaybackServiceFixture(t)
		provider := &recordingPlaybackWatchScrobbler{}
		f.handler.WatchScrobbler = provider
		f.handler.StoreProvider = testUserStoreProvider{store: newPlaybackTestStore(t)}
		f.handler.fileResolver = testPlaybackFileResolver{file: &models.MediaFile{ID: 100, ContentID: "movie", Duration: 3600}}
		f.handler.RemoteHistoryEnabled = true
		root, stopID := uuid.NewString(), uuid.NewString()
		f.handler.PlanStoreV3 = remoteHistoryPlans{f.handler.PlanStoreV3.(*playback.MemoryPlanStoreV3), remotehistory.Policy{
			ViewingID: root, Writer: true, StopID: stopID,
		}}
		stop, err := f.handler.StopPlaybackV2(f.ctx, f.caller, f.session.ID, PlaybackStopCommand{StopID: stopID, Sequence: 1, Position: &pos})
		if err != nil || stop.HistoryID != "" || len(provider.stops) != 1 || provider.stops[0].PlaybackSessionID != root {
			t.Errorf("at %v seconds got history %q, %d provider stops, err %v", pos, stop.HistoryID, len(provider.stops), err)
		}
	}
}

func TestLastScreenAbortEndsTheProviderSession(t *testing.T) {
	for _, last := range []bool{true, false} {
		f := newPlaybackServiceFixture(t)
		provider := &recordingPlaybackWatchScrobbler{}
		f.handler.WatchScrobbler = provider
		f.handler.fileResolver = testPlaybackFileResolver{file: &models.MediaFile{ID: 100, ContentID: "movie", Duration: 3600}}
		f.handler.RemoteHistoryEnabled = true
		root := uuid.NewString()
		f.handler.PlanStoreV3 = remoteHistoryPlans{f.handler.PlanStoreV3.(*playback.MemoryPlanStoreV3), remotehistory.Policy{
			ViewingID: root, LastFollower: last, StopID: abortStopID(f.session.ID),
		}}
		f.handler.scrobbleAbortedSession(f.ctx, f.session)
		if ended := len(provider.pauses) == 1 && provider.pauses[0].PlaybackSessionID == root && provider.pauses[0].SessionEnded; ended != last {
			t.Errorf("last=%v: provider events %+v", last, provider.pauses)
		}
	}
}
