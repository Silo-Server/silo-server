package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/playback/planstore"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/watchsync"
	"github.com/Silo-Server/silo-server/internal/watchtogether"
)

type partyStartProvider struct {
	key     string
	starts  atomic.Int32
	stops   atomic.Int32
	setup   func() string
	start   func(context.Context) error
	stop    func()
	stopErr error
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
func (p *partyStartProvider) Start(ctx context.Context, _ watchsync.ServerConfig, _ watchsync.Connection, _ watchsync.ScrobbleEvent) error {
	p.starts.Add(1)
	if p.start != nil {
		return p.start(ctx)
	}
	return nil
}
func (*partyStartProvider) Pause(context.Context, watchsync.ServerConfig, watchsync.Connection, watchsync.ScrobbleEvent) error {
	return nil
}
func (p *partyStartProvider) Stop(context.Context, watchsync.ServerConfig, watchsync.Connection, watchsync.ScrobbleEvent) error {
	p.stops.Add(1)
	if p.stop != nil {
		p.stop()
	}
	return p.stopErr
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
	for _, p := range []*partyStartProvider{provider, {key: "party-disabled"}} {
		if err := registry.Register(p); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO watch_provider_connections(user_id,profile_id,provider,scrobble_enabled,provider_account_id)
	 VALUES ($1,$2,'party-ready',true,'account-ready'),($1,$2,'party-disabled',false,'account-disabled'),
	 ($1,$2,'party-missing',true,'account-missing')`, user, profile); err != nil {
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
	t.Run("submission ordering", testPartySubmissionOrdering)
	t.Run("lost start receipt", testPartyLostStartReceipt)
	t.Run("submission timeout", testPartySubmissionTimeout)
	t.Run("unsupported plugin media", testPartyUnsupportedMedia)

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
			queuePreparedStart(t, pool, queue, r)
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
			err := queue.DispatchPartyStarts(ctx, r.SessionID)
			if err != nil || provider.starts.Load() != 0 || provider.stops.Load() != 0 {
				t.Fatalf("superseded start reached provider: starts=%d stops=%d err=%v", provider.starts.Load(), provider.stops.Load(), err)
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

func queuePreparedStart(t *testing.T, pool *pgxpool.Pool, queue *watchsync.Service, r playback.AttemptRecordV3) watchsync.ScrobbleEvent {
	t.Helper()
	ctx := t.Context()
	event := watchsync.ScrobbleEvent{UserID: r.UserID, ProfileID: r.ProfileID, PlaybackSessionID: r.SessionID, MediaItemID: "next", Kind: "episode", OccurredAt: time.Now()}
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE playback_v3_attempts SET party_preparation_revision=NULL WHERE session_id=$1`, r.SessionID); err != nil {
			return err
		}
		return queue.QueuePartyStart(ctx, tx, event)
	})
	if err != nil {
		t.Fatal(err)
	}
	return event
}

// A different process has a separate ordered queue. Its confirmed stop and
// a change of selection must wait for a Start already inside the provider.
func testPartySubmissionOrdering(t *testing.T) {
	for _, action := range []string{"confirmed stop", "replace selection"} {
		t.Run(action, func(t *testing.T) {
			h, pool, provider, record := preparedPartyDB(t)
			queue := h.WatchScrobbler.(*watchsync.Service)
			event := queuePreparedStart(t, pool, queue, record)
			app := "party-writer-" + uuid.NewString()
			config := pool.Config()
			config.ConnConfig.RuntimeParams["application_name"] = app
			peer, err := pgxpool.NewWithConfig(t.Context(), config)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(peer.Close)
			other := partyDispatchService(t, peer, provider)
			if err := peer.Ping(t.Context()); err != nil {
				t.Fatal(err)
			}

			entered, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			var returned, outOfOrder atomic.Bool
			provider.start = func(ctx context.Context) error {
				close(entered)
				select {
				case <-release:
					returned.Store(true)
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			provider.stop = func() { outOfOrder.Store(!returned.Load()) }
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			started := make(chan error, 1)
			go func() { started <- queue.DispatchPartyStarts(ctx, record.SessionID) }()
			select {
			case <-entered:
			case err := <-started:
				t.Fatalf("start never entered provider: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			finished := make(chan error, 1)
			go func() {
				if action == "confirmed stop" {
					finished <- other.ScrobbleStopConfirmed(ctx, event)
					return
				}
				_, err := peer.Exec(ctx, `UPDATE watch_together_rooms SET selection_revision=selection_revision+1,runtime='{}' WHERE id=$1`, record.NormalizedRequest.WatchPartyPreparation.RoomID)
				finished <- err
			}()
			waitForPartyWriter(t, ctx, pool, app, finished)
			unblock()
			if err := <-started; err != nil {
				t.Fatal(err)
			}
			if err := <-finished; err != nil || outOfOrder.Load() {
				t.Fatalf("concurrent %s: out of order=%v, err=%v", action, outOfOrder.Load(), err)
			}
			if action == "confirmed stop" && provider.stops.Load() != 1 {
				t.Fatalf("confirmed stop reached provider %d times", provider.stops.Load())
			}
		})
	}
}

func waitForPartyWriter(t *testing.T, ctx context.Context, pool *pgxpool.Pool, app string, finished <-chan error) {
	t.Helper()
	for {
		var blocked bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity
			WHERE datname=current_database() AND application_name=$1 AND cardinality(pg_blocking_pids(pid))>0)`, app).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			return
		}
		select {
		case err := <-finished:
			t.Fatalf("competing writer finished while Start was blocked: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// A short sweep or the expiry of the room lock must not cancel an already
// submitted Start or let another worker send Stop ahead of it.
func testPartySubmissionTimeout(t *testing.T) {
	h, pool, provider, record := preparedPartyDB(t)
	queue := h.WatchScrobbler.(*watchsync.Service)
	event := queuePreparedStart(t, pool, queue, record)
	other := partyDispatchService(t, pool, provider)
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var applied atomic.Bool
	provider.start = func(ctx context.Context) error {
		close(entered)
		<-release
		if err := ctx.Err(); err != nil {
			return err
		}
		applied.Store(true)
		return nil
	}
	provider.stop = func() {
		if !applied.Load() {
			t.Error("Stop overtook an outstanding Start")
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	dispatched := make(chan error, 1)
	go func() { dispatched <- queue.DispatchPartyStarts(ctx, record.SessionID) }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// Wait for the short room lock to be released while the provider is busy.
	lockCtx, stop := context.WithTimeout(ctx, 3*time.Second)
	defer stop()
	if _, err := pool.Exec(lockCtx, `SELECT 1 FROM watch_together_rooms WHERE id=$1 FOR UPDATE`, record.NormalizedRequest.WatchPartyPreparation.RoomID); err != nil {
		t.Fatalf("slow provider held the room: %v", err)
	}
	event.PositionSeconds = 20
	if err := other.ScrobbleStop(ctx, event); err != nil {
		t.Fatal(err)
	}
	event.PositionSeconds = 67
	if err := other.ScrobbleStopConfirmed(ctx, event); !errors.Is(err, watchsync.ErrConfirmedStopInProgress) {
		t.Fatalf("unexpected confirmation with a live Start: %v", err)
	}
	if err := other.DispatchPartyStarts(ctx, record.SessionID); err != nil {
		t.Fatal(err)
	}
	if provider.stops.Load() != 0 || provider.starts.Load() != 1 {
		t.Fatalf("while blocked: starts=%d stops=%d", provider.starts.Load(), provider.stops.Load())
	}
	unblock()
	if err := <-dispatched; err != nil {
		t.Fatalf("provider lost its dispatch budget: %v", err)
	}
	if err := other.DispatchPartyStarts(ctx, record.SessionID); err != nil {
		t.Fatal(err)
	}
	var progress float64
	err := pool.QueryRow(ctx, `SELECT last_progress FROM watch_provider_scrobble_sessions
		WHERE playback_session_id=$1 AND last_action='stop_confirmed' AND stop_sent_at IS NOT NULL`, record.SessionID).Scan(&progress)
	if err != nil || progress != 67 || provider.stops.Load() != 1 || provider.starts.Load() != 1 {
		t.Fatalf("after start: progress=%v stops=%d starts=%d err=%v", progress, provider.stops.Load(), provider.starts.Load(), err)
	}
}

func partyDispatchService(t *testing.T, pool *pgxpool.Pool, provider watchsync.Provider) *watchsync.Service {
	t.Helper()
	registry := watchsync.NewRegistry()
	if err := registry.Register(provider); err != nil {
		t.Fatal(err)
	}
	cipher, err := secret.New([]byte("party-start-integration-test-secret"))
	if err != nil {
		t.Fatal(err)
	}
	return watchsync.NewService(watchsync.NewPostgresRepository(pool, cipher), registry)
}

func testPartyUnsupportedMedia(t *testing.T) {
	_, pool, provider, record := preparedPartyDB(t)
	plugin, err := watchsync.NewPluginProvider(watchsync.PluginProviderOptions{
		InstallationID: 1, CapabilityID: "movies", ProviderKey: provider.key,
		Descriptor: &pluginv1.WatchSyncProviderDescriptor{
			AuthMethods:         []pluginv1.WatchSyncAuthMethod{pluginv1.WatchSyncAuthMethod_WATCH_SYNC_AUTH_METHOD_API_KEY},
			ScrobblePlayback:    true,
			SupportedMediaTypes: []pluginv1.WatchSyncMediaType{pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE},
		},
		ResolveClient: func(context.Context, int, string) (watchsync.WatchSyncPluginClient, error) {
			t.Error("unsupported episode reached the plugin")
			return nil, errors.New("unavailable")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	queue := partyDispatchService(t, pool, plugin)
	queuePreparedStart(t, pool, queue, record)
	if err := queue.DispatchPartyStarts(t.Context(), record.SessionID); err != nil {
		t.Fatal(err)
	}
	var count int
	err = pool.QueryRow(t.Context(), `SELECT count(*) FROM watch_provider_scrobble_sessions WHERE playback_session_id=$1`, record.SessionID).Scan(&count)
	if err != nil || count != 0 {
		t.Fatalf("unsupported episode left %d queued or started sessions: %v", count, err)
	}
}

// Restore the last durable state just before a worker recorded the
// provider's reply. The episode has since been replaced in the room.
func partyStartWithoutReceipt(t *testing.T) (*watchsync.Service, *pgxpool.Pool, *partyStartProvider, watchsync.ScrobbleEvent) {
	t.Helper()
	ctx := t.Context()
	h, pool, provider, record := preparedPartyDB(t)
	queue := h.WatchScrobbler.(*watchsync.Service)
	event := queuePreparedStart(t, pool, queue, record)
	if err := queue.DispatchPartyStarts(ctx, record.SessionID); err != nil {
		t.Fatal(err)
	}
	tag, err := pool.Exec(ctx, `UPDATE watch_provider_scrobble_sessions
		SET last_action='party_start_sending',updated_at=now()-interval '5 minutes'
		WHERE playback_session_id=$1 AND last_action='start'`, record.SessionID)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("could not simulate loss of start receipt: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE watch_together_rooms SET selection_revision=selection_revision+1,runtime='{}' WHERE id=$1`, record.NormalizedRequest.WatchPartyPreparation.RoomID); err != nil {
		t.Fatal(err)
	}
	return queue, pool, provider, event
}

func testPartyLostStartReceipt(t *testing.T) {
	t.Run("stop retry", testPartyStopRetry)
	t.Run("destination replaced", testPartyStopRebind)
	t.Run("confirmed while pending", testPartyPendingStopConfirmation)

	ctx := t.Context()
	queue, pool, provider, event := partyStartWithoutReceipt(t)
	other := partyDispatchService(t, pool, provider)
	results := make(chan error, 2)
	for _, service := range []*watchsync.Service{queue, other} {
		go func() { results <- service.DispatchPartyStarts(ctx, event.PlaybackSessionID) }()
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if provider.starts.Load() != 1 || provider.stops.Load() != 1 {
		t.Fatalf("after recovery: starts=%d stops=%d, want one of each", provider.starts.Load(), provider.stops.Load())
	}
	if err := other.ScrobbleStopConfirmed(ctx, event); err != nil || provider.stops.Load() != 1 {
		t.Fatalf("confirmed stop after recovery: stops=%d err=%v", provider.stops.Load(), err)
	}
}

func testPartyStopRetry(t *testing.T) {
	ctx := t.Context()
	queue, pool, provider, event := partyStartWithoutReceipt(t)
	provider.stopErr = errors.New("provider unavailable")
	if err := queue.DispatchPartyStarts(ctx, event.PlaybackSessionID); !errors.Is(err, provider.stopErr) {
		t.Fatalf("failed stop: %v", err)
	}
	provider.stopErr = nil
	if err := queue.DispatchPartyStarts(ctx, event.PlaybackSessionID); err != nil || provider.stops.Load() != 1 {
		t.Fatalf("immediate retry: stops=%d err=%v", provider.stops.Load(), err)
	}
	tag, err := pool.Exec(ctx, `UPDATE watch_provider_scrobble_sessions SET updated_at=now()-interval '5 minutes'
		WHERE playback_session_id=$1 AND last_action='party_stop_pending' AND last_error<>''`, event.PlaybackSessionID)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("failed cleanup lost its retry: %v", err)
	}
	for range 2 {
		if err := queue.DispatchPartyStarts(ctx, event.PlaybackSessionID); err != nil {
			t.Fatal(err)
		}
	}
	if provider.starts.Load() != 1 || provider.stops.Load() != 2 {
		t.Fatalf("after stop retry: starts=%d stops=%d", provider.starts.Load(), provider.stops.Load())
	}
}

func testPartyStopRebind(t *testing.T) {
	ctx := t.Context()
	queue, pool, provider, event := partyStartWithoutReceipt(t)
	var rebound atomic.Bool
	provider.setup = func() string {
		tag, err := pool.Exec(ctx, `UPDATE watch_provider_connections SET provider_account_id='replacement'
			WHERE user_id=$1 AND profile_id=$2 AND provider=$3`, event.UserID, event.ProfileID, provider.key)
		if err != nil || tag.RowsAffected() != 1 {
			t.Errorf("rebind during stop setup: %v", err)
		}
		rebound.Store(true)
		return watchsync.AuthMethodAPIKey
	}
	if err := queue.DispatchPartyStarts(ctx, event.PlaybackSessionID); err != nil {
		t.Fatal(err)
	}
	if !rebound.Load() || provider.stops.Load() != 0 {
		t.Fatalf("rebound=%t stops=%d, replacement must not receive a stop", rebound.Load(), provider.stops.Load())
	}
	if _, err := pool.Exec(ctx, `UPDATE watch_provider_scrobble_sessions SET updated_at=now()-interval '5 minutes'
		WHERE playback_session_id=$1`, event.PlaybackSessionID); err != nil {
		t.Fatal(err)
	}
	if err := queue.DispatchPartyStarts(ctx, event.PlaybackSessionID); err != nil {
		t.Fatal(err)
	}
	var action string
	err := pool.QueryRow(ctx, `SELECT last_action FROM watch_provider_scrobble_sessions WHERE playback_session_id=$1`, event.PlaybackSessionID).Scan(&action)
	if err != nil || action != "party_stop_abandoned" || provider.stops.Load() != 0 {
		t.Fatalf("replaced account: action=%s stops=%d err=%v", action, provider.stops.Load(), err)
	}
	if err := queue.ScrobbleStopConfirmed(ctx, event); err != nil || provider.stops.Load() != 0 {
		t.Fatalf("later confirmation reached replacement: stops=%d err=%v", provider.stops.Load(), err)
	}
}

// A real terminal event can arrive after the recovery sweep queued a Stop.
// It can finish that delivery for the same account, never for a new one.
func testPartyPendingStopConfirmation(t *testing.T) {
	for _, replace := range []bool{false, true} {
		ctx := t.Context()
		queue, pool, provider, event := partyStartWithoutReceipt(t)
		if _, err := pool.Exec(ctx, `UPDATE watch_provider_scrobble_sessions SET last_action='party_stop_pending'
			WHERE playback_session_id=$1`, event.PlaybackSessionID); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE watch_provider_connections SET scrobble_enabled=false
			WHERE user_id=$1 AND profile_id=$2 AND provider=$3`, event.UserID, event.ProfileID, provider.key); err != nil {
			t.Fatal(err)
		}
		if err := queue.DispatchPartyStarts(ctx, event.PlaybackSessionID); err != nil || provider.stops.Load() != 0 {
			t.Fatalf("opted out: stops=%d err=%v", provider.stops.Load(), err)
		}
		if _, err := pool.Exec(ctx, `UPDATE watch_provider_connections SET scrobble_enabled=true,
			provider_account_id=CASE WHEN $4 THEN 'replacement' ELSE provider_account_id END
			WHERE user_id=$1 AND profile_id=$2 AND provider=$3`, event.UserID, event.ProfileID, provider.key, replace); err != nil {
			t.Fatal(err)
		}
		want := int32(1)
		if replace {
			want = 0
		}
		if err := queue.ScrobbleStopConfirmed(ctx, event); err != nil || provider.stops.Load() != want {
			t.Fatalf("after confirmation: replaced=%t stops=%d want=%d err=%v", replace, provider.stops.Load(), want, err)
		}
		if err := queue.DispatchPartyStarts(ctx, event.PlaybackSessionID); err != nil || provider.stops.Load() != want {
			t.Fatalf("after recovery: replaced=%t stops=%d want=%d err=%v", replace, provider.stops.Load(), want, err)
		}
	}
}
