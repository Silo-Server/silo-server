package handlers

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/playback/planstore"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/watchsync"
	"github.com/Silo-Server/silo-server/internal/watchtogether"
)

type partyStartProvider struct {
	key    string
	starts atomic.Int32
	setup  func() string
}

func (p *partyStartProvider) Key() string         { return p.key }
func (p *partyStartProvider) DisplayName() string { return p.key }
func (p *partyStartProvider) AuthMethod() string {
	if p.setup != nil {
		return p.setup()
	}
	return watchsync.AuthMethodAPIKey
}
func (p *partyStartProvider) Capabilities() watchsync.Capabilities {
	return watchsync.Capabilities{ScrobblePlayback: true}
}
func (p *partyStartProvider) Start(context.Context, watchsync.ServerConfig, watchsync.Connection, watchsync.ScrobbleEvent) error {
	p.starts.Add(1)
	return nil
}
func (*partyStartProvider) Pause(context.Context, watchsync.ServerConfig, watchsync.Connection, watchsync.ScrobbleEvent) error {
	return nil
}
func (*partyStartProvider) Stop(context.Context, watchsync.ServerConfig, watchsync.Connection, watchsync.ScrobbleEvent) error {
	return nil
}

// The event view is read after the lifecycle insert, before the ordinary
// background start tasks run. Interrupt the handler at that precise point.
type interruptPartyStart struct {
	lifecycleTestViews
	afterStart func()
}

func (v interruptPartyStart) ReadAdminPlaybackSessions(context.Context, PlaybackSessionsQuery, string, int) ([]AdminPlaybackSessionView, error) {
	v.afterStart()
	return nil, nil
}

func preparedPartyDB(t *testing.T) (*PlaybackHandler, *pgxpool.Pool, *partyStartProvider, playback.AttemptRecordV3) {
	t.Helper()
	ctx, pool, user := lifecycleTestDB(t)
	file := lifecycleTestFile(t, ctx, pool)
	profile, room, session := uuid.NewString(), uuid.NewString(), uuid.NewString()
	if _, err := pool.Exec(ctx, `INSERT INTO user_profiles(user_id,id,name) VALUES($1,$2,'Viewer')`, user, profile); err != nil {
		t.Fatal(err)
	}
	registry := watchsync.NewRegistry()
	provider := &partyStartProvider{key: "party-ready"}
	for _, p := range []*partyStartProvider{provider, {key: "party-disabled"}, {key: "party-limited"}} {
		if err := registry.Register(p); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO watch_provider_connections(user_id,profile_id,provider,scrobble_enabled,rate_limited_until)
	 VALUES ($1,$2,'party-ready',true,NULL),($1,$2,'party-disabled',false,NULL),
	 ($1,$2,'party-limited',true,NOW()+interval '1 hour'),($1,$2,'party-missing',true,NULL)`, user, profile); err != nil {
		t.Fatal(err)
	}
	cipher, err := secret.New([]byte("party-start-integration-test-secret"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO watch_together_rooms(id,code,join_token,host_user_id,host_profile_id,phase,playback_state,selection_revision,selected_file_id,anchor_updated_at,runtime)
	VALUES($1,$1,$1,$2,$3,'playing','playing',3,$4,NOW()-INTERVAL '1 second',
	jsonb_build_object('selection_revision',3,'released_transition','next',
	  'members',jsonb_build_object($2::int::text||':'||$3::text,
	  jsonb_build_object('session_id',$5::text,'connected',true,'lease_until',now()+interval '1 hour'))))`, room, user, profile, file, session); err != nil {
		t.Fatal(err)
	}
	record := playback.AttemptRecordV3{UserID: user, ProfileID: profile, RequestedMediaFileID: file, EffectiveMediaFileID: file,
		PlaybackAttemptID: uuid.NewString(), SessionID: session, CurrentPlanID: "base", PartyPreparationRevision: 3, ExpiresAt: time.Now().Add(time.Hour),
		NormalizedRequest: playback.StartRequestV3{WatchPartyPreparation: &playback.WatchPartyPreparationV3{RoomID: room, TransitionID: "next"}}}
	store := planstore.NewPostgres(pool)
	if err = store.SaveAttempt(ctx, record); err != nil {
		t.Fatal(err)
	}
	h, view, _ := partyFixture(t)
	h.AdminStore = NewPGPlaybackAdminStore(pool, nil)
	h.PlanStoreV3 = store
	h.WatchScrobbler = watchsync.NewService(watchsync.NewPostgresRepository(pool, cipher), registry)
	h.fileResolver = testPlaybackFileResolver{file: &models.MediaFile{ID: file, ContentID: "next", Duration: 100}}
	view.state = watchtogether.Snapshot{RoomID: room, Phase: watchtogether.RoomPhasePlaying, PlaybackState: watchtogether.RoomPlaybackStatePlaying,
		AttachedSessionID: session, SelectionRevision: 3, SelectedFileID: &file, AnchorUpdatedAt: time.Now().Add(-time.Second).Format(time.RFC3339Nano),
		Members: []watchtogether.MemberSummary{{UserID: user, ProfileID: profile, Connected: true}}}
	return h, pool, provider, record
}

// These cases use real PostgreSQL transactions to exercise claims shared by
// multiple workers and changes to the room between claim and delivery.
func TestPreparedPartyActivationDB(t *testing.T) {
	t.Run("provider queue", testPartyStartQueue)

	for _, scenario := range []string{"failed lifecycle", "interrupted", "expired claim", "stop before dispatch", "restored without room", "client persistence"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			h, pool, provider, r := preparedPartyDB(t)
			activate := func(h *PlaybackHandler) error {
				return h.ActivateWatchParty(ctx, r.NormalizedRequest.WatchPartyPreparation.RoomID, r.UserID, r.ProfileID, r.SessionID)
			}
			if scenario == "client persistence" {
				if _, err := pool.Exec(ctx, `UPDATE playback_v3_attempts SET normalized_request=jsonb_set(normalized_request,'{progress_persistence}','"client"') WHERE session_id=$1`, r.SessionID); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "failed lifecycle" {
				// The start facts constraint rejects a non-object.
				h.LiveRowJSON = func(*playback.Session) (json.RawMessage, error) { return json.RawMessage("[]"), nil }
				if err := activate(h); err == nil {
					t.Fatal("promotion succeeded without its lifecycle")
				}
				current, err := h.PlanStoreV3.GetAttempt(ctx, r.SessionID)
				if err != nil || current.PartyPreparationRevision != 3 {
					t.Fatalf("lost retryable preparation: %v", err)
				}
				h.LiveRowJSON = nil
			}
			h.LifecycleViews = interruptPartyStart{afterStart: func() {
				if scenario == "stop before dispatch" {
					_, _, err := h.PlanStoreV3.(playback.ProgressStoreV3).StopAttempt(ctx, r.SessionID, uuid.NewString(), nil)
					if err != nil {
						t.Fatal(err)
					}
					return
				}
				panic("lost activation worker")
			}}
			func() {
				defer func() {
					if v := recover(); v != nil && v != "lost activation worker" {
						panic(v)
					}
				}()
				if err := activate(h); err != nil {
					t.Fatal(err)
				}
			}()
			h.waitForPlaybackStartSideEffectsV3(ctx, r.SessionID)
			other, _, _ := partyFixture(t)
			other.PlanStoreV3 = planstore.NewPostgres(pool)
			other.WatchScrobbler = h.WatchScrobbler
			if scenario != "stop before dispatch" {
				checkPartySubmission(t, pool, scenario, r, other)
				if err := activate(other); err != nil {
					t.Fatal(err)
				}
			}
			// The old node and its replacement can reconcile at the same time.
			var sweep sync.WaitGroup
			for _, api := range []*PlaybackHandler{h, other} {
				sweep.Go(func() { api.reconcilePartyPreparations(ctx, api.PlanStoreV3.(partyPreparationStore)) })
			}
			sweep.Wait()
			var delivered int
			err := pool.QueryRow(ctx, `SELECT count(*) FROM watch_provider_scrobble_sessions WHERE playback_session_id=$1 AND last_action='start'`, r.SessionID).Scan(&delivered)
			want := 1
			if scenario == "stop before dispatch" || scenario == "restored without room" || scenario == "client persistence" {
				want = 0
			}
			if err != nil || delivered != want || int(provider.starts.Load()) != want {
				t.Fatalf("delivered %d, calls %d, want %d: %v", delivered, provider.starts.Load(), want, err)
			}
		})
	}
}

func checkPartySubmission(t *testing.T, pool *pgxpool.Pool, scenario string, r playback.AttemptRecordV3, other *PlaybackHandler) {
	t.Helper()
	ctx := t.Context()
	var lifecycle, queued int
	err := pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM playback_session_lifecycle WHERE session_id=$1::text::uuid AND state='playing'),
		(SELECT count(*) FROM watch_provider_scrobble_sessions WHERE playback_session_id=$1)`, r.SessionID).Scan(&lifecycle, &queued)
	want := 1
	if scenario == "client persistence" {
		want = 0
	}
	if err != nil || lifecycle != 1 || queued != want {
		t.Fatalf("after worker exit: lifecycle=%d, queued=%d, want 1 and %d: %v", lifecycle, queued, want, err)
	}
	switch scenario {
	case "restored without room":
		// Full backup excludes room credentials, but retains the attempt
		// and Watch Sync session. No restored start may reach a provider.
		_, err = pool.Exec(ctx, `DELETE FROM watch_together_rooms WHERE id=$1`, r.NormalizedRequest.WatchPartyPreparation.RoomID)
	case "expired claim":
		_, err = pool.Exec(ctx, `UPDATE watch_provider_scrobble_sessions SET last_action='party_start_sending' WHERE playback_session_id=$1`, r.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		other.reconcilePartyPreparations(ctx, other.PlanStoreV3.(partyPreparationStore))
		tag, ageErr := pool.Exec(ctx, `UPDATE watch_provider_scrobble_sessions SET updated_at=now()-interval '5 minutes'
		 WHERE playback_session_id=$1 AND last_action='party_start_sending'`, r.SessionID)
		if ageErr != nil || tag.RowsAffected() != 1 {
			t.Fatalf("stole a live dispatch claim: %v", ageErr)
		}
	}
	if err != nil {
		t.Fatal(err)
	}
}

func testPartyStartQueue(t *testing.T) {
	for _, scenario := range []string{"setup retry", "superseded before claim", "detached before claim", "same file newer revision", "detached during setup"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			h, pool, provider, r := preparedPartyDB(t)
			queue := h.WatchScrobbler.(*watchsync.Service)
			err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, `UPDATE playback_v3_attempts SET party_preparation_revision=NULL WHERE session_id=$1`, r.SessionID); err != nil {
					return err
				}
				return queue.QueuePartyStart(ctx, tx, watchsync.ScrobbleEvent{UserID: r.UserID, ProfileID: r.ProfileID, PlaybackSessionID: r.SessionID, MediaItemID: "next", OccurredAt: time.Now()})
			})
			if err != nil {
				t.Fatal(err)
			}
			room := r.NormalizedRequest.WatchPartyPreparation.RoomID
			change := func(query string) {
				if _, err := pool.Exec(ctx, query, room); err != nil {
					t.Error(err)
				}
			}
			const detach = `UPDATE watch_together_rooms SET runtime=jsonb_set(runtime,'{members}','{}') WHERE id=$1`
			switch scenario {
			case "superseded before claim":
				change(`UPDATE watch_together_rooms SET runtime=jsonb_set(runtime,'{released_transition}','"other"') WHERE id=$1`)
			case "detached before claim":
				change(detach)
			}
			var setups atomic.Int32
			provider.setup = func() string {
				setups.Add(1)
				switch scenario {
				case "same file newer revision":
					change(`UPDATE watch_together_rooms SET selection_revision=4,runtime=jsonb_set(runtime,'{selection_revision}','4') WHERE id=$1`)
				case "detached during setup":
					change(detach)
				case "setup retry":
					if setups.Load() == 1 {
						return watchsync.AuthMethodDeviceCode
					}
				}
				return watchsync.AuthMethodAPIKey
			}
			if scenario == "setup retry" {
				checkPartySetupRetry(t, pool, queue, provider, r.SessionID)
				return
			}
			err = queue.DispatchPartyStarts(ctx, r.SessionID)
			if err != nil || provider.starts.Load() != 0 {
				t.Fatalf("superseded start reached provider: calls=%d err=%v", provider.starts.Load(), err)
			}
			if (scenario == "superseded before claim" || scenario == "detached before claim") && setups.Load() != 0 {
				t.Fatal("stale claim loaded provider credentials")
			}
		})
	}
}

func checkPartySetupRetry(t *testing.T, pool *pgxpool.Pool, queue *watchsync.Service, provider *partyStartProvider, sessionID string) {
	t.Helper()
	ctx := t.Context()
	if err := queue.DispatchPartyStarts(ctx, sessionID); err == nil || provider.starts.Load() != 0 {
		t.Fatalf("setup failure: calls=%d err=%v", provider.starts.Load(), err)
	}
	// A sweep immediately after a failure must respect the retry delay.
	if err := queue.DispatchPartyStarts(ctx, sessionID); err != nil || provider.starts.Load() != 0 {
		t.Fatalf("immediate retry: calls=%d err=%v", provider.starts.Load(), err)
	}
	tag, err := pool.Exec(ctx, `UPDATE watch_provider_scrobble_sessions SET updated_at=now()-interval '5 minutes'
	WHERE playback_session_id=$1 AND last_action='party_start_pending'`, sessionID)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("lost retryable start after setup failure: %v", err)
	}
	for range 2 {
		if err = queue.DispatchPartyStarts(ctx, sessionID); err != nil {
			t.Fatal(err)
		}
	}
	if provider.starts.Load() != 1 {
		t.Fatalf("starts after recovery=%d", provider.starts.Load())
	}
}
