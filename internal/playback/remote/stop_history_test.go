package remote

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/playback/planstore"
	"github.com/Silo-Server/silo-server/internal/playback/remotehistory"
)

func TestStopEverywhereHistoryDB(t *testing.T) {
	for _, outcome := range []string{"ended", "failed", "timeout", "lost leader reply"} {
		t.Run(outcome, func(t *testing.T) {
			ctx := t.Context()
			pool, user, _, _, start, must := transferFixture(t)
			plans := planstore.NewPostgres(pool)
			api := New(pool, playback.NewSessionManager(2, 0))
			a := Actor{user, "viewer", uuid.NewString()}
			b := Actor{user, "viewer", uuid.NewString()}
			role := func(session string) remotehistory.Policy {
				t.Helper()
				p, err := plans.RemoteHistory(ctx, user, a.ProfileID, session)
				must(err)
				return p
			}
			first := start(a, uuid.NewString())
			lead, err := api.Sync(ctx, a, SyncRequest{Name: "First", Platform: "tvos", SessionID: first})
			must(err)
			peer, err := api.Sync(ctx, b, SyncRequest{Name: "Second", Platform: "roku"})
			must(err)
			offer, err := api.Operate(ctx, b, OperationRequest{ID: uuid.NewString(), Action: actionAdd,
				SourceID: lead.SelfID, SessionID: first, TargetIDs: []string{peer.SelfID}})
			must(err)
			mount, err := api.Respond(ctx, b, response(offer.Commands[0], resultReady))
			must(err)
			second := start(b, mount.Commands[0].PlaybackAttemptID)
			playing := response(mount.Commands[0], resultStarted)
			playing.SessionID = second
			_, err = api.Respond(ctx, b, playing)
			must(err)

			stop, err := api.Operate(ctx, a, OperationRequest{ID: uuid.NewString(), Action: actionStopAll, SourceID: lead.SelfID, SessionID: first})
			must(err)
			report := SyncRequest{Name: "Second", Platform: "roku", SessionID: second}
			peer, err = api.Sync(ctx, b, report)
			must(err)
			_, _, err = plans.StopAttempt(ctx, first, uuid.NewString(), nil)
			must(err)
			if outcome != "lost leader reply" {
				_, err = api.Respond(ctx, a, response(stop.Commands[0], resultEnded))
				must(err)
			}
			if !role(first).Writer || role(second).Writer {
				t.Fatal("the original writer must own the last sample while the group stops")
			}
			before, err := plans.ApplyProgress(ctx, second, playback.ProgressSampleV3{Sequence: 1, Position: 60})
			must(err)
			cmd := peer.Commands[0]
			switch outcome {
			case "ended":
				_, _, err = plans.StopAttempt(ctx, second, uuid.NewString(), nil)
				must(err)
				_, err = api.Respond(ctx, b, response(cmd, resultEnded))
				must(err)
				if !role(first).Writer || role(second).Writer {
					t.Fatal("a successful stop must keep one final writer")
				}
				return
			case "failed":
				_, err = api.Respond(ctx, b, response(cmd, statusFailed))
			default:
				// Advance just the room clock to the actual command deadline.
				_, err = api.change(ctx, b, false, func(_ pgx.Tx, r *room, _ string, _ int64) error {
					r.expire(cmd.ExpiresAtMS)
					return nil
				})
			}
			must(err)
			report.Position = 90
			_, err = api.Sync(ctx, b, report)
			must(err)
			after, err := plans.ApplyProgress(ctx, second, playback.ProgressSampleV3{Sequence: 2, Position: 90})
			must(err)
			survivor := role(second)
			if role(first).Writer || survivor.ViewingID != first || survivor.Accepts(before.AcceptedAt) || !survivor.Accepts(after.AcceptedAt) {
				t.Fatalf("survivor must own only subsequent progress for this viewing: first=%+v second=%+v", role(first), survivor)
			}
		})
	}
}
