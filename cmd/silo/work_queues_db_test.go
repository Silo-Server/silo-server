package main

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/adminjob"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/database/workpoll"
	"github.com/Silo-Server/silo-server/internal/downloads"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/historyimport"
	"github.com/Silo-Server/silo-server/internal/jellycompat"
	"github.com/Silo-Server/silo-server/internal/libraryingest"
	"github.com/Silo-Server/silo-server/internal/mail"
	"github.com/Silo-Server/silo-server/internal/metadata/translation"
	"github.com/Silo-Server/silo-server/internal/nodepairing"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/notifications"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/playback/planstore"
	"github.com/Silo-Server/silo-server/internal/progresssync"
	"github.com/Silo-Server/silo-server/internal/scanqueue"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/serversettings"
	subtitleai "github.com/Silo-Server/silo-server/internal/subtitles/ai"
	"github.com/Silo-Server/silo-server/internal/subtitles/subsync"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
	"github.com/Silo-Server/silo-server/internal/watchtogether"
	"github.com/Silo-Server/silo-server/internal/worker"
)

// claimableRows has, for every queue, rows its worker claims, recovers or
// expires, each as the rest of an INSERT INTO.
var claimableRows = map[string][]string{
	"admin_jobs":              {`admin_jobs (status) VALUES ('queued')`, `admin_jobs (status) VALUES ('running')`},
	"catalog_item_changes":    {`catalog_item_change_events (content_id) VALUES ('item')`},
	"download_changes":        {`download_change_events (change) VALUES ('created')`},
	"email_verifications":     {`notification_email_verifications (dispatch_state) VALUES ('queued')`, `notification_email_verifications (dispatch_state) VALUES ('sending')`},
	"history_imports_queued":  {`history_import_runs (status) VALUES ('queued')`},
	"history_imports_running": {`history_import_runs (status) VALUES ('running')`},
	"jellycompat_pending_terminals": {
		`jellycompat_playback_sessions (expires_at, data) VALUES (now() + interval '1 hour', '{"Terminal": true, "TerminalScrobbleEvent": {"a": 1}}')`,
		`jellycompat_playback_sessions (expires_at, data) VALUES (now() + interval '1 hour', '{"Terminal": true, "TerminalScrobbleEvent": {"a": 1}, "TerminalFallbackSent": true, "TerminalAuthoritative": true}')`,
	},
	"live_playback_sessions":    {`playback_session_lifecycle (state) VALUES ('playing')`, `playback_session_lifecycle (state) VALUES ('paused')`},
	"metadata_translation_jobs": {`metadata_translation_jobs (status) VALUES ('pending')`, `metadata_translation_jobs (status) VALUES ('running')`},
	"node_pairings":             {`node_pairings (expires_at) VALUES (now() - interval '1 minute')`},
	"open_watch_together_rooms": {`watch_together_rooms (phase) VALUES ('lobby')`, `watch_together_rooms (phase) VALUES ('playing')`},
	"party_preparations": {
		`playback_v3_attempts (party_preparation_revision) VALUES (3)`,
		`watch_provider_scrobble_sessions (last_action) VALUES ('party_start_pending')`,
		`watch_provider_scrobble_sessions (last_action) VALUES ('party_start_sending')`,
		`watch_provider_scrobble_sessions (last_action) VALUES ('party_stop_pending')`,
		`watch_provider_scrobble_sessions (last_action) VALUES ('party_stop_sending')`,
	},
	"plugin_destination_delivery_attempts": claimableAttempts("plugin_destination_delivery_attempts"),
	"progress_bootstrap_snapshots":         {`progress_bootstrap_snapshots (expires_at) VALUES (now() - interval '1 minute')`},
	"push_delivery_attempts":               claimableAttempts("push_delivery_attempts"),
	"release_events":                       {`release_events (item_id) VALUES ('item')`, `watchlist_title_promotions (retry_at) VALUES (now() - interval '1 minute')`},
	"scan_runs_accepted":                   {`scan_runs (status) VALUES ('accepted')`},
	"scan_runs_active":                     {`scan_runs (status) VALUES ('accepted')`, `scan_runs (status) VALUES ('running')`},
	"stream_nodes":                         {`stream_nodes (id) VALUES (1)`},
	"subtitle_ai_jobs":                     {`subtitle_ai_jobs (status) VALUES ('pending')`, `subtitle_ai_jobs (status) VALUES ('running')`},
	"subtitle_sync_jobs":                   {`subtitle_sync_jobs (status) VALUES ('pending')`, `subtitle_sync_jobs (status) VALUES ('running')`},
	"synced_playback_sessions":             {`playback_sessions_sync (session_id) VALUES ('session')`, `node_heartbeats (updated_at) VALUES (now() - interval '1 hour')`},
	"watch_party_guests":                   {`watch_together_guests (created_at) VALUES (now())`, `watch_together_guest_streams (created_at) VALUES (now())`},
	"web_push_delivery_attempts":           claimableAttempts("web_push_delivery_attempts"),
	"webhook_delivery_attempts":            claimableAttempts("webhook_delivery_attempts"),
}

func claimableAttempts(table string) []string {
	return []string{
		table + ` (outcome, next_retry_at) VALUES ('retrying', now() - interval '1 second')`,
		table + ` (outcome, attempted_at) VALUES ('pending', now() - interval '2 minutes')`,
	}
}

// finishedRows are rows no worker has anything left to do for.
var finishedRows = []string{
	`admin_jobs (status) VALUES ('completed')`,
	`history_import_runs (status) VALUES ('completed')`,
	`notification_email_verifications (dispatch_state) VALUES ('delivered')`,
	`playback_session_lifecycle (state) VALUES ('stopped')`,
	`playback_v3_attempts (party_preparation_revision, stopped_at) VALUES (3, now()), (NULL, NULL)`,
	`release_events (item_id, processed_at) VALUES ('item', now())`,
	`scan_runs (status) VALUES ('completed')`,
	`watch_together_guests (ended_at) VALUES (now())`,
	`watch_together_guest_streams (ended_at) VALUES (now())`,
	`watch_together_rooms (phase) VALUES ('ended')`,
	`webhook_delivery_attempts (outcome, next_retry_at) VALUES ('delivered', NULL), ('retrying', now() + interval '1 hour')`,
}

// emptyQueueTables returns a pool on which the tables the queues read are empty
// copies without constraints, in a schema of their own.
func emptyQueueTables(t *testing.T) *pgxpool.Pool {
	t.Helper()
	admin := multinodeTestPool(t)
	schema := fmt.Sprintf("work_queues_%d", time.Now().UnixNano())
	exec := func(sql string) {
		t.Helper()
		if _, err := admin.Exec(t.Context(), sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE SCHEMA ` + schema)
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), `DROP SCHEMA `+schema+` CASCADE`) })
	for _, rows := range claimableRows {
		for _, row := range rows {
			table, _, _ := strings.Cut(row, " ")
			exec(`CREATE TABLE IF NOT EXISTS ` + schema + `.` + table + ` AS SELECT * FROM public.` + table + ` WITH NO DATA`)
		}
	}
	config := admin.Config()
	config.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// startQueueWorkers starts every worker that watches a queue. They run until ctx
// ends; stop waits for them.
func startQueueWorkers(t *testing.T, ctx context.Context, pool *pgxpool.Pool, queues *workpoll.Poller) (stop func()) {
	t.Helper()
	cipher, err := secret.New([]byte("work-queue-test-master-key-0123456789"))
	if err != nil {
		t.Fatal(err)
	}
	var loops sync.WaitGroup
	loops.Go(func() {
		notifications.NewHub("work-queue-test", nil).RunItemChangePublisher(ctx, catalog.NewItemChangeOutbox(pool), queues)
	})
	loops.Go(func() {
		downloads.RunChangePublisher(ctx, downloads.NewChangeOutbox(pool), queues, func(context.Context, downloads.ChangeEvent) error { return nil })
	})
	loops.Go(func() { progresssync.NewService(pool, nil, nil, nil).RunCleanup(ctx, queues, nil) })

	jobs := adminjob.NewRunner(adminjob.NewRepository(pool), nil, nil, nil, nil, nil, nil, nil, nil)
	jobs.Start(queues)
	scanqueue.NewService(scanqueue.NewRepository(pool), catalog.NewFolderRepository(pool), &libraryingest.Executor{}, nil, ctx, 1, 1).Start(queues)
	historyimport.NewService(ctx, historyimport.NewRepository(pool, cipher), nil).StartBackgroundWork(queues)
	cleaner := worker.NewSessionCleaner(pool, 0)
	cleaner.Start(queues)

	player := handlers.NewPlaybackHandler(playback.NewSessionManager(1, 1))
	player.PlanStoreV3 = planstore.NewPostgres(pool)
	player.StartPartyPreparationSweep(ctx, queues)
	player.StartLifecycleSweep(ctx, pool, queues)
	nodes := handlers.NewNodeHandler(nodepool.NewRepository(pool), nil, nil, nil, nil, nil, nil)
	nodes.SetConfigurationStore(nodepool.NewAdminConfigurationStore(pool))
	nodes.StartConfigurationReconciliation(ctx, queues)
	rooms := watchtogether.NewService(watchtogether.NewRepository(pool), nil, nil, nil, nil, nil)
	rooms.StartHostExpirySweep(queues)
	player.PartyGuests = rooms
	player.StartPartyGuestSweep(ctx, queues)

	nodepairing.New(nodepairing.Options{AppContext: ctx, Store: nodepool.NewPairingStore(pool, cipher)}).StartSweep(ctx, queues)
	subtitleai.NewService(ctx, subtitleai.Config{}, subtitleai.NewPgJobRepository(pool), nil, nil, nil, nil, nil, nil, "", nil, nil).Recover(queues)
	translation.NewService(ctx, translation.Config{}, translation.NewPgRepository(pool), nil, nil, nil, nil, nil).Recover(queues)

	settings := serversettings.NewServerSettingsRepo(pool)
	system := notifications.NewSystem(pool, settings, pgstore.NewPostgresProvider(pool), nil, auth.NewUserRepository(pool),
		evt.NewHub("work-queue-test", nil), nil, cipher, mail.NewSMTPSender(settings), nil)
	system.Start(ctx, queues)
	subsync.NewService(subsync.Deps{AppContext: ctx, WorkQueues: queues, Jobs: subsync.NewStore(pool), Settings: settings})
	compatDeps := jellycompat.NewDependencies(&config.Config{})
	compatDeps.PlaybackStore = jellycompat.NewDurableCompatPlaybackStore(pool, time.Hour, nil)
	compatDeps.WatchScrobbler = struct {
		jellycompat.PlaybackWatchScrobbler
	}{}
	jellycompat.NewServerWithDependencies(compatDeps).StartBackgroundTasks(ctx, queues)
	return func() {
		jobs.Stop()
		cleaner.Stop()
		rooms.Close()
		system.Wait()
		loops.Wait()
	}
}

// Every queue's condition is true for the rows its worker takes, and false
// without them. The worker finds work the condition misses only at its
// fallback, minutes later, and nothing else would show it: the poller only logs
// a condition that fails.
func TestWorkQueueConditionsRunDB(t *testing.T) {
	pool := emptyQueueTables(t)
	// Each worker registers its queue as it starts. The ended context stops
	// it before it takes any work, and keeps the poller to the checks below.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	queues := workpoll.Start(ctx, pool)
	startQueueWorkers(t, ctx, pool, queues)()

	names := queues.Names()
	slices.Sort(names)
	if want := slices.Sorted(maps.Keys(claimableRows)); !slices.Equal(names, want) {
		t.Fatalf("watched queues:\n got %q\nwant %q", names, want)
	}
	insert := func(row string) (remove func()) {
		t.Helper()
		if _, err := pool.Exec(t.Context(), `INSERT INTO `+row); err != nil {
			t.Fatalf("%s: %v", row, err)
		}
		table, _, _ := strings.Cut(row, " ")
		return func() {
			if _, err := pool.Exec(t.Context(), `TRUNCATE `+table); err != nil {
				t.Fatal(err)
			}
		}
	}
	busy := func() []string {
		t.Helper()
		names, err := queues.Check(t.Context())
		if err != nil {
			t.Fatalf("checking the work queues: %v", err)
		}
		return names
	}
	removeFinished := make([]func(), 0, len(finishedRows))
	for _, row := range finishedRows {
		removeFinished = append(removeFinished, insert(row))
	}
	if got := busy(); len(got) != 0 {
		t.Errorf("queues with nothing to claim count as busy: %q", got)
	}
	for _, remove := range removeFinished {
		remove()
	}
	for queue, rows := range claimableRows {
		for _, row := range rows {
			remove := insert(row)
			if got := busy(); !slices.Contains(got, queue) {
				t.Errorf("%s: not busy with %s", queue, row)
			}
			remove()
		}
	}
}
