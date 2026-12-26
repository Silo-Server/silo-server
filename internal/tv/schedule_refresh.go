package tv

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// ScheduleRefreshDelay is how long a ScheduleRefresher waits after a library
// scan before it looks for schedules to rebuild.
const ScheduleRefreshDelay = 30 * time.Second

// ScheduleRefresher rebuilds a scheduled channel's slots soon after a
// library scan changed the length of a file they play or found such a file
// gone, instead of at the next hourly run. A slot is laid out as long as its
// file was when the slot was generated, so a file replaced by a longer or
// shorter one leaves the slots after it at the wrong times until the channel
// is rebuilt; and a file the scan marked missing cannot be played, so its
// slot is a hole in the guide until the rebuild fills it. A slot that already
// started keeps its times, as in every rebuild, unless its file is gone.
//
// The node that ran the scan calls LibraryChanged, so a scan is acted on once
// however many API servers there are. The work is bounded by channels, not
// files: a burst of scans is folded into one pass, a pass finds the channels
// with a stale slot in one query, and each of those is rebuilt once.
// A file whose length changed outside a scan (playback can shorten a stored
// duration) is left to the hourly run.
type ScheduleRefresher struct {
	refresh func(ctx context.Context, libraryIDs []int)
	delay   time.Duration

	mu      sync.Mutex
	pending map[int]struct{}
	wake    chan struct{}
}

// NewScheduleRefresher rebuilds through materializer and tells events which
// channels' guides changed. It does nothing while TV channels are off.
func NewScheduleRefresher(materializer *Materializer, settings *SettingsReader, events *Events, delay time.Duration) *ScheduleRefresher {
	return newScheduleRefresher(refreshWhileEnabled(settings.Enabled, materializer.RebuildStale, events.ScheduleChanged), delay)
}

// refreshWhileEnabled is one pass: while TV channels are on, and their switch
// can be read, it rebuilds and publishes the channels whose guide changed.
// While they are off it reads and writes nothing: no viewer reads a schedule
// then, and turning them on builds every channel.
func refreshWhileEnabled(
	enabled func(context.Context) (bool, error),
	rebuild func(context.Context, []int) ([]string, error),
	publish func(context.Context, []string),
) func(context.Context, []int) {
	return func(ctx context.Context, libraryIDs []int) {
		if on, err := enabled(ctx); err != nil || !on {
			return
		}
		changed, err := rebuild(ctx, libraryIDs)
		if err != nil {
			slog.WarnContext(ctx, "rebuilding TV schedules after a library scan failed", "component", "tv", "error", err)
		}
		publish(ctx, changed)
	}
}

func newScheduleRefresher(refresh func(context.Context, []int), delay time.Duration) *ScheduleRefresher {
	return &ScheduleRefresher{refresh: refresh, delay: delay, pending: map[int]struct{}{}, wake: make(chan struct{}, 1)}
}

// LibraryChanged marks a library a scan changed. It never blocks, so it is
// safe to call from an event bus observer.
func (s *ScheduleRefresher) LibraryChanged(libraryID int) {
	if s == nil || libraryID <= 0 {
		return
	}
	s.mu.Lock()
	s.pending[libraryID] = struct{}{}
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Run makes one pass for the libraries marked since the last, delay after
// the first of them was marked, until ctx ends. Libraries marked during the
// wait join the pass; one marked during a pass gets the next.
func (s *ScheduleRefresher) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
		}
		timer := time.NewTimer(s.delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		s.mu.Lock()
		libraryIDs := make([]int, 0, len(s.pending))
		for id := range s.pending {
			libraryIDs = append(libraryIDs, id)
		}
		clear(s.pending)
		s.mu.Unlock()
		if len(libraryIDs) > 0 {
			slices.Sort(libraryIDs)
			s.refresh(ctx, libraryIDs)
		}
	}
}

// RebuildStale rebuilds every enabled scheduled channel with a slot, on air
// or to come, whose file in one of libraryIDs is marked missing, or with one
// to come whose file no longer has the length it was laid out for. changed
// lists the channels whose guide changed. One channel's failure does not stop
// the others; the error returned joins them.
func (m *Materializer) RebuildStale(ctx context.Context, libraryIDs []int) (changed []string, err error) {
	stale, err := m.repo.staleScheduleChannels(ctx, libraryIDs, time.Now())
	if err != nil {
		return nil, err
	}
	changed, finished, err := m.materializeEach(ctx, stale, nil)
	if len(stale) > 0 && finished {
		m.logger.InfoContext(ctx, "TV schedules rebuilt after a library scan changed or lost a scheduled file", "component", "tv",
			"channels", len(stale), "changed", len(changed))
	}
	return changed, err
}

// staleScheduleChannels lists the enabled scheduled channels with a slot
// not over at now whose file is in one of libraryIDs and is marked missing,
// or with one starting after now whose file has a known length other than the
// slot's. A rebuild replaces both: a missing file is no candidate, so its
// slot goes, on air or not, and the next files move up, and afterwards the
// channel is no longer listed. A slot on air whose file changed length is left
// out on purpose: a rebuild keeps it as it is, so it would list its channel
// until it ended. A file that lost its length and is still present is left
// out too: the hourly run drops its slots.
func (r *Repository) staleScheduleChannels(ctx context.Context, libraryIDs []int, now time.Time) ([]string, error) {
	if len(libraryIDs) == 0 {
		return nil, nil
	}
	return queryAll(ctx, r.db, pgx.RowTo[string], `
		SELECT DISTINCT p.channel_id
		FROM tv_epg_programs p
		JOIN tv_channels c ON c.id = p.channel_id AND c.enabled AND c.source_id = $1
		JOIN media_files mf ON mf.id = p.file_id
		WHERE p.origin = $2 AND p.end_at > $3
		  AND mf.media_folder_id = ANY ($4::int[])
		  AND (mf.missing_since IS NOT NULL
		       OR (p.start_at > $3 AND mf.duration > 0 AND p.end_at - p.start_at <> make_interval(secs => mf.duration)))
		ORDER BY p.channel_id`, ScheduledSourceID, ProgramOriginScheduled, now, libraryIDs)
}

// CollectionSyncPoll is how often a ScheduleRefresher looks for library
// collections synced since a channel that plays them was built.
const CollectionSyncPoll = time.Minute

// WatchCollectionSyncs rebuilds, until ctx ends, the channels that take
// titles from a library collection synced from a list, soon after a sync:
// every interval it looks for such a channel whose timeline was built before
// its collection's last sync, rebuilds it, and tells events when its guide
// changed. It reads one statement a pass and nothing more while no sync
// happened, and nothing at all while TV channels are off.
//
// It looks instead of being told because a sync runs wherever the collection
// scheduler or an administrator's request ran it, on any server; the look
// costs less than a way for each of those to tell every server. A manual
// collection edited by hand, and a smart collection whose matches changed,
// are left to the hourly run.
func WatchCollectionSyncs(ctx context.Context, materializer *Materializer, settings *SettingsReader, events *Events, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if on, err := settings.Enabled(ctx); err != nil || !on {
			continue
		}
		changed, err := materializer.RebuildAfterCollectionSync(ctx)
		if err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "rebuilding TV schedules after a collection sync failed", "component", "tv", "error", err)
		}
		events.ScheduleChanged(ctx, changed)
	}
}

// RebuildAfterCollectionSync rebuilds every enabled scheduled channel whose
// rule names a library collection that has been synced and whose row was
// written after the channel's timeline was last built. changed lists the
// channels whose guide changed. A build records its time, so a channel is
// rebuilt once for a sync.
//
// Both times are the database's: a build's is the start of its transaction
// (Materialize) and a collection's is the updated_at a sync sets with its
// status, after it stored the members. The sync's own last_sync_at is the
// syncing server's clock and is read only to tell a synced collection from
// one that never was; comparing it with a build made on another server
// would miss a sync whenever that server's clock ran ahead. Any other write
// of a synced collection's row rebuilds its channels too, which changes
// nothing a viewer sees.
func (m *Materializer) RebuildAfterCollectionSync(ctx context.Context) (changed []string, err error) {
	// Each rule's collections are named first, so the collections are read
	// by id, not every one against every rule.
	stale, err := queryAll(ctx, m.repo.db, pgx.RowTo[string], `
		WITH named AS (
			SELECT r.channel_id, r.built_at, r.selector->>'library_collection_id' AS collection_id
			FROM tv_virtual_rules r WHERE r.selector ? 'library_collection_id'
			UNION ALL
			SELECT r.channel_id, r.built_at, listed.id
			FROM tv_virtual_rules r
			CROSS JOIN LATERAL jsonb_array_elements_text(
				CASE WHEN jsonb_typeof(r.selector->'sources'->'library_collection_ids') = 'array'
				     THEN r.selector->'sources'->'library_collection_ids' ELSE '[]'::jsonb END) AS listed (id)
		)
		SELECT DISTINCT n.channel_id
		FROM named n
		JOIN tv_channels c ON c.id = n.channel_id AND c.enabled AND c.source_id = $1
		JOIN library_collections lc ON lc.id = n.collection_id
		 AND lc.last_sync_at IS NOT NULL AND lc.updated_at > n.built_at
		ORDER BY n.channel_id`, ScheduledSourceID)
	if err != nil {
		return nil, err
	}
	changed, finished, err := m.materializeEach(ctx, stale, nil)
	if len(stale) > 0 && finished {
		m.logger.InfoContext(ctx, "TV schedules rebuilt after a library collection was synced", "component", "tv",
			"channels", len(stale), "changed", len(changed))
	}
	return changed, err
}
