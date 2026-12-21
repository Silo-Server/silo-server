package handlers

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/types/known/durationpb"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/watchsync"
)

// Each case uses its own PostgreSQL attempt, room and linked accounts.
// Opening separate dispatch sessions for that isolation can take over a second.
func TestPartyStartConnectionRecoveryDB(t *testing.T) {
	t.Run("reconnect", testPartyStartReconnect)
	t.Run("opt out during setup", testPartyStartOptOut)
	t.Run("unreadable connection", testPartyStartUnreadableConnection)
	t.Run("throttled before enqueue", testPartyStartAlreadyThrottled)
	t.Run("plugin retry after", func(t *testing.T) { testPartyStartPlugin(t, false) })
	t.Run("lost plugin reply", func(t *testing.T) { testPartyStartPlugin(t, true) })
}

type observedPartyStart struct {
	*partyStartProvider
	session        string
	sent           atomic.Pointer[watchsync.Connection]
	pauses         atomic.Int32
	controlStopped atomic.Bool
}

// Order a second session on the same connection so its confirmed Stop
// drains any asynchronous pause or resume before we inspect provider calls.
func (p *observedPartyStart) ScrobbleOrderingKey(conn watchsync.Connection, _ watchsync.ScrobbleEvent) string {
	return conn.ID
}

func (p *observedPartyStart) Pause(context.Context, watchsync.ServerConfig, watchsync.Connection, watchsync.ScrobbleEvent) error {
	p.pauses.Add(1)
	return nil
}

func (p *observedPartyStart) Stop(ctx context.Context, cfg watchsync.ServerConfig, conn watchsync.Connection, event watchsync.ScrobbleEvent) error {
	if event.PlaybackSessionID != p.session {
		p.controlStopped.Store(true)
		return nil
	}
	return p.partyStartProvider.Stop(ctx, cfg, conn, event)
}

func (p *observedPartyStart) Start(ctx context.Context, cfg watchsync.ServerConfig, conn watchsync.Connection, event watchsync.ScrobbleEvent) error {
	p.sent.Store(&conn)
	return p.partyStartProvider.Start(ctx, cfg, conn, event)
}

// endPartyPlay ends record's play long enough ago for the scrobble sweep to
// take it.
func endPartyPlay(t *testing.T, pool *pgxpool.Pool, record playback.AttemptRecordV3) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), `UPDATE watch_provider_scrobble_sessions SET updated_at=now()-interval '10 minutes'
		WHERE playback_session_id=$1`, record.SessionID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), `INSERT INTO playback_session_lifecycle
		(session_id,frontend,state,end_reason,seq,user_id,profile_id,media_file_id,requested_media_file_id,started_at,updated_at)
		VALUES ($1,'native','stopped','expired',nextval('playback_session_lifecycle_seq'),$2,$3,$4,$4,now(),now()-interval '10 minutes')`,
		record.SessionID, record.UserID, record.ProfileID, record.RequestedMediaFileID); err != nil {
		t.Fatal(err)
	}
}

func testPartyStartReconnect(t *testing.T) {
	for _, when := range []string{"before recovery", "during setup", "refresh same account", "after successful start"} {
		t.Run(when, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			_, pool, provider, record := preparedPartyDB(t)
			// The startup sweep is global, so only register a provider that
			// belongs to this session.
			provider.key = "party-reconnect-" + record.SessionID
			observed := &observedPartyStart{partyStartProvider: provider, session: record.SessionID}
			queue := partyDispatchService(t, pool, observed)
			cipher, err := secret.New([]byte("party-start-integration-test-secret"))
			if err != nil {
				t.Fatal(err)
			}
			repo := watchsync.NewPostgresRepository(pool, cipher)
			original, err := repo.UpsertConnection(ctx, watchsync.Connection{
				Provider: provider.key, UserID: record.UserID, ProfileID: record.ProfileID,
				ProviderAccountID: "account-a", AccessToken: "fixture-original", ScrobbleEnabled: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			event := queuePreparedStart(t, pool, queue, record)
			var changed atomic.Bool
			reconnect := sync.OnceFunc(func() {
				next := original
				next.AccessToken = "fixture-replacement"
				var saved watchsync.Connection
				var err error
				if when == "refresh same account" {
					saved, err = repo.UpdateConnectionTokens(ctx, original, next)
				} else {
					next.ID = ""
					next.ProviderAccountID = "account-b"
					saved, err = repo.UpsertConnection(ctx, next)
				}
				if err != nil || saved.ID != original.ID || saved.ProviderAccountID != next.ProviderAccountID {
					t.Errorf("replacement did not reuse the connection: %v", err)
					return
				}
				changed.Store(true)
			})
			if when == "after successful start" {
				if err := queue.DispatchPartyStarts(ctx, record.SessionID); err != nil || provider.starts.Load() != 1 {
					t.Fatalf("initial start: calls=%d err=%v", provider.starts.Load(), err)
				}
				reconnect()
				checkPartyPlaybackAfterRebind(t, ctx, pool, queue, observed, event)
				endPartyPlay(t, pool, record)
				if err := queue.SweepOpenScrobbles(ctx); err != nil || provider.stops.Load() != 0 || observed.pauses.Load() != 0 {
					t.Fatalf("startup sweep sent the first account's play to its replacement: stops=%d pauses=%d err=%v", provider.stops.Load(), observed.pauses.Load(), err)
				}
				return
			}
			if when == "during setup" {
				provider.setup = func() string {
					reconnect()
					return watchsync.AuthMethodAPIKey
				}
			} else {
				reconnect()
			}
			for range 2 {
				if err := queue.DispatchPartyStarts(ctx, record.SessionID); err != nil {
					t.Fatal(err)
				}
			}
			if !changed.Load() {
				t.Fatal("account did not change before dispatch")
			}
			sent := observed.sent.Load()
			if when == "refresh same account" {
				if sent == nil || sent.ProviderAccountID != original.ProviderAccountID || sent.AccessToken != "fixture-replacement" || provider.starts.Load() != 1 {
					t.Fatalf("expected one start with refreshed credentials, calls=%d", provider.starts.Load())
				}
			} else if sent != nil {
				t.Fatal("delivered an old party start after an account switch")
			}
		})
	}
}

func checkPartyPlaybackAfterRebind(t *testing.T, ctx context.Context, pool *pgxpool.Pool, queue *watchsync.Service, provider *observedPartyStart, event watchsync.ScrobbleEvent) {
	t.Helper()
	if err := queue.ScrobblePause(ctx, event); err != nil {
		t.Fatal(err)
	}
	if row := readPartyStart(t, pool, event.PlaybackSessionID, provider.key); row.action != "start" {
		t.Errorf("pause changed the original account's receipt to %q", row.action)
	}
	if err := queue.ScrobbleStart(ctx, event); err != nil {
		t.Fatal(err)
	}
	if row := readPartyStart(t, pool, event.PlaybackSessionID, provider.key); row.action != "start" {
		t.Errorf("resume changed the original account's receipt to %q", row.action)
	}
	event.PlaybackSessionID = uuid.NewString()
	if err := queue.ScrobbleStopConfirmed(ctx, event); err != nil || !provider.controlStopped.Load() {
		t.Fatalf("control session did not confirm its stop: %v", err)
	}
	if provider.starts.Load() != 1 || provider.pauses.Load() != 0 {
		t.Errorf("playback reached replacement account: starts=%d pauses=%d", provider.starts.Load(), provider.pauses.Load())
	}
}

type partyStartRow struct {
	action    string
	account   string
	updated   time.Time
	throttled bool
}

func readPartyStart(t *testing.T, pool *pgxpool.Pool, session, provider string) partyStartRow {
	t.Helper()
	var got partyStartRow
	err := pool.QueryRow(t.Context(), `SELECT p.last_action,p.party_provider_account_id,p.updated_at,COALESCE(c.rate_limited_until>now(),false)
		FROM watch_provider_scrobble_sessions p JOIN watch_provider_connections c ON c.id=p.connection_id
		WHERE p.playback_session_id=$1 AND c.provider=$2`, session, provider).Scan(&got.action, &got.account, &got.updated, &got.throttled)
	if err != nil {
		t.Fatalf("reading queued start for %s: %v", provider, err)
	}
	return got
}

// Move past the ordinary retry delay without sleeping. A disabled or
// throttled connection is still ineligible despite the age of the row.
func agePartyStart(t *testing.T, pool *pgxpool.Pool, session string) {
	t.Helper()
	tag, err := pool.Exec(t.Context(), `UPDATE watch_provider_scrobble_sessions SET updated_at=now()-interval '5 minutes'
		WHERE playback_session_id=$1 AND last_action='party_start_pending'`, session)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("expected one pending retry, rows=%d, err=%v", tag.RowsAffected(), err)
	}
}

func testPartyStartOptOut(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	h, pool, provider, record := preparedPartyDB(t)
	queue := h.WatchScrobbler.(*watchsync.Service)
	queuePreparedStart(t, pool, queue, record)
	var disabled atomic.Bool
	setEnabled := func(enabled bool) {
		tag, err := pool.Exec(ctx, `UPDATE watch_provider_connections SET scrobble_enabled=$1,updated_at=clock_timestamp() WHERE user_id=$2 AND provider=$3`, enabled, record.UserID, provider.key)
		if err != nil || tag.RowsAffected() != 1 {
			t.Errorf("setting scrobble enabled=%t: %v", enabled, err)
		}
	}
	provider.setup = func() string {
		if disabled.CompareAndSwap(false, true) {
			setEnabled(false)
		}
		return watchsync.AuthMethodAPIKey
	}
	err := queue.DispatchPartyStarts(ctx, record.SessionID)
	if !disabled.Load() || provider.starts.Load() != 0 || readPartyStart(t, pool, record.SessionID, provider.key).action != "party_start_pending" {
		t.Fatalf("opt-out during setup: calls=%d, err=%v", provider.starts.Load(), err)
	}
	agePartyStart(t, pool, record.SessionID)
	err = queue.DispatchPartyStarts(ctx, record.SessionID)
	if provider.starts.Load() != 0 || readPartyStart(t, pool, record.SessionID, provider.key).action != "party_start_pending" {
		t.Fatalf("disabled connection lost pending start or sent it: %v", err)
	}
	setEnabled(true)
	agePartyStart(t, pool, record.SessionID)
	if err := queue.DispatchPartyStarts(ctx, record.SessionID); err != nil || provider.starts.Load() != 1 {
		t.Fatalf("after opt-in: calls=%d err=%v", provider.starts.Load(), err)
	}
}

func testPartyStartUnreadableConnection(t *testing.T) {
	ctx := t.Context()
	h, pool, provider, record := preparedPartyDB(t)
	queue := h.WatchScrobbler.(*watchsync.Service)
	const broken = "party-disabled"
	update := func(encoded string) {
		tag, err := pool.Exec(ctx, `UPDATE watch_provider_connections SET scrobble_enabled=true, plugin_credentials=$1 WHERE user_id=$2 AND provider=$3`, encoded, record.UserID, broken)
		if err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("preparing second connection: %v", err)
		}
	}
	update("")
	queuePreparedStart(t, pool, queue, record)
	update("invalid-json")
	err := queue.DispatchPartyStarts(ctx, record.SessionID)
	row := readPartyStart(t, pool, record.SessionID, broken)
	if provider.starts.Load() != 1 || row.action != "party_start_pending" {
		t.Fatalf("bad connection blocked the batch: good calls=%d bad action=%s err=%v", provider.starts.Load(), row.action, err)
	}
	err = queue.DispatchPartyStarts(ctx, record.SessionID)
	again := readPartyStart(t, pool, record.SessionID, broken)
	if err != nil || again.action != row.action || !again.updated.Equal(row.updated) {
		t.Fatalf("retried unreadable credentials immediately: %v", err)
	}
	update("")
	agePartyStart(t, pool, record.SessionID)
	if err := queue.DispatchPartyStarts(ctx, record.SessionID); err != nil || provider.starts.Load() != 1 || readPartyStart(t, pool, record.SessionID, broken).action != "start" {
		t.Fatalf("repair did not deliver only the failed start: %v", err)
	}
}

func testPartyStartAlreadyThrottled(t *testing.T) {
	ctx := t.Context()
	h, pool, provider, record := preparedPartyDB(t)
	queue := h.WatchScrobbler.(*watchsync.Service)
	if _, err := pool.Exec(ctx, `UPDATE watch_provider_connections SET rate_limited_until=now()+interval '1 hour'
		WHERE user_id=$1 AND provider=$2`, record.UserID, provider.key); err != nil {
		t.Fatal(err)
	}
	queuePreparedStart(t, pool, queue, record)
	pending := readPartyStart(t, pool, record.SessionID, provider.key)
	if !pending.throttled || pending.action != "party_start_pending" || pending.account != "account-ready" {
		t.Fatalf("expected a start bound to the throttled account, got %+v", pending)
	}
	if err := queue.DispatchPartyStarts(ctx, record.SessionID); err != nil {
		t.Fatal(err)
	}
	after := readPartyStart(t, pool, record.SessionID, provider.key)
	if provider.starts.Load() != 0 || after.action != pending.action || !after.updated.Equal(pending.updated) {
		t.Fatalf("claimed a throttled start: calls=%d row=%+v", provider.starts.Load(), after)
	}
	if _, err := pool.Exec(ctx, `UPDATE watch_provider_connections SET rate_limited_until=now()-interval '1 minute'
		WHERE user_id=$1 AND provider=$2`, record.UserID, provider.key); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := queue.DispatchPartyStarts(ctx, record.SessionID); err != nil {
			t.Fatal(err)
		}
	}
	if row := readPartyStart(t, pool, record.SessionID, provider.key); provider.starts.Load() != 1 || row.action != "start" {
		t.Fatalf("after throttle expired: calls=%d action=%s", provider.starts.Load(), row.action)
	}
}

type partyRetryClient struct {
	watchsync.WatchSyncPluginClient
	calls     atomic.Int32
	loseReply bool
	stops     atomic.Int32
}

func (c *partyRetryClient) ApplyEvents(ctx context.Context, in *pluginv1.WatchSyncApplyEventsRequest) (*pluginv1.WatchSyncApplyEventsResponse, error) {
	// Trakt reserves ten seconds for its reply and twenty for the request.
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) <= 30*time.Second {
		return nil, errors.New("insufficient provider request budget")
	}
	if len(in.GetEvents()) != 1 {
		return nil, errors.New("expected one playback event")
	}
	event := in.GetEvents()[0]
	result := &pluginv1.WatchSyncApplyResult{EventId: event.GetEventId(), Status: pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED}
	if event.GetOperation() == pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_STOP {
		c.stops.Add(1)
	} else if event.GetOperation() != pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_START {
		return nil, errors.New("unexpected playback event")
	} else if c.calls.Add(1) == 1 {
		if c.loseReply {
			return nil, errors.New("transport lost after start")
		}
		result.Status = pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY
		result.Fault = &pluginv1.WatchSyncFault{Code: pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_RATE_LIMITED, RetryAfter: durationpb.New(time.Hour)}
	}
	return &pluginv1.WatchSyncApplyEventsResponse{Results: []*pluginv1.WatchSyncApplyResult{result}}, nil
}

func testPartyStartPlugin(t *testing.T, loseReply bool) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, pool, provider, record := preparedPartyDB(t)
	// Throttles apply across all connections to an external account.
	if _, err := pool.Exec(ctx, `UPDATE watch_provider_connections SET provider_account_id='throttled-'||id::text
		WHERE provider=$1 AND user_id=$2`, provider.key, record.UserID); err != nil {
		t.Fatal(err)
	}
	client := &partyRetryClient{loseReply: loseReply}
	plugin, err := watchsync.NewPluginProvider(watchsync.PluginProviderOptions{
		InstallationID: 1, CapabilityID: "episodes", ProviderKey: provider.key,
		Descriptor: &pluginv1.WatchSyncProviderDescriptor{
			AuthMethods:         []pluginv1.WatchSyncAuthMethod{pluginv1.WatchSyncAuthMethod_WATCH_SYNC_AUTH_METHOD_API_KEY},
			ScrobblePlayback:    true,
			SupportedMediaTypes: []pluginv1.WatchSyncMediaType{pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_EPISODE},
		},
		ResolveClient: func(context.Context, int, string) (watchsync.WatchSyncPluginClient, error) { return client, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	queue := partyDispatchService(t, pool, plugin)
	queuePreparedStart(t, pool, queue, record)
	err = queue.DispatchPartyStarts(ctx, record.SessionID)
	if loseReply {
		if err == nil || client.calls.Load() != 1 {
			t.Fatalf("expected an interrupted start: %v", err)
		}
		if _, err := pool.Exec(ctx, "UPDATE watch_together_rooms SET runtime='{}' WHERE id=$1", record.NormalizedRequest.WatchPartyPreparation.RoomID); err != nil {
			t.Fatal(err)
		}
		agePartyStart(t, pool, record.SessionID)
		if err := queue.DispatchPartyStarts(ctx, record.SessionID); err != nil || client.stops.Load() != 1 || client.calls.Load() != 1 {
			t.Fatalf("lost plugin response: starts=%d stops=%d err=%v", client.calls.Load(), client.stops.Load(), err)
		}
		return
	}
	row := readPartyStart(t, pool, record.SessionID, provider.key)
	if client.calls.Load() != 1 || !row.throttled || row.action != "party_start_pending" {
		t.Fatalf("plugin retry: calls=%d action=%s throttled=%t err=%v", client.calls.Load(), row.action, row.throttled, err)
	}
	agePartyStart(t, pool, record.SessionID)
	err = queue.DispatchPartyStarts(ctx, record.SessionID)
	if client.calls.Load() != 1 || readPartyStart(t, pool, record.SessionID, provider.key).action != "party_start_pending" {
		t.Fatalf("start retried or disappeared during provider throttle: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE watch_provider_connections SET rate_limited_until=now()-interval '1 minute' WHERE provider=$1 AND user_id=$2`, provider.key, record.UserID); err != nil {
		t.Fatal(err)
	}
	agePartyStart(t, pool, record.SessionID)
	if err := queue.DispatchPartyStarts(ctx, record.SessionID); err != nil || client.calls.Load() != 2 || readPartyStart(t, pool, record.SessionID, provider.key).action != "start" {
		t.Fatalf("retry after throttle: calls=%d err=%v", client.calls.Load(), err)
	}
}
