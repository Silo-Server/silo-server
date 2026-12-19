package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/taskmanager"
)

// ArtworkStorageSweepCheckpointKey is the machine-managed sweep cursor. It is
// scoped to the storage identity for the same reason the reconcile checkpoint
// is: a storage move must never resume an older location's walk.
const ArtworkStorageSweepCheckpointKey = config.ArtworkStorageSweepCheckpointKey

// artworkSweepCorePrefixes start every sweep cycle, in this order. The rest of
// the cycle is every other prefix the artwork revision GC tracks revisions
// under (ArtworkStorageSweepRunner.Prefixes), sorted: metadata plugins and the
// core fallbacks (nfo/, imdb/, remote/, unknown/) each cache under a prefix of
// their own, and naming them here would need a core change per plugin.
//
// The sweep never walks the bucket root: it also holds namespaces this task
// does not model (diagnostics, backups, subtitles, collection uploads), and
// parseArtworkObjectKey only accepts keys shaped like cached artwork.
//
// A node running an older release reads a checkpoint for a prefix it does not
// know as the start of a cycle and restarts at local/. Keeping these three
// first means that only happens after tvdb/, where its own rotation wraps
// anyway, so an upgrade never keeps the core prefixes from being swept.
var artworkSweepCorePrefixes = []string{"local/", "tmdb/", "tvdb/"}

// artworkSweepPagesPerRun bounds one scheduled run. The sweep is a background
// reclaim, not a deadline: capping the work keeps a run's storage cost
// predictable and lets a large bucket be walked across many runs instead of one
// long one holding a connection.
const artworkSweepPagesPerRun = 200

type artworkSweepCheckpoint struct {
	Identity string `json:"identity"`
	Prefix   string `json:"prefix"`
	Token    string `json:"token"`
}

// ArtworkStorageSweepRunner is the sweep surface. Satisfied by
// *metadata.ArtworkStorageSweeper; nil when storage is not configured.
type ArtworkStorageSweepRunner interface {
	SweepPrefix(ctx context.Context, prefix, token string, maxPages int) (metadata.ArtworkStorageSweepStats, error)
	Prefixes(ctx context.Context) (tracked, aliased []string, err error)
}

// SweepArtworkStorageTask deletes stored artwork objects no catalog surface
// references.
//
// The artwork revision GC collects displaced revisions it was told about. This
// is the backstop for the ones it was not: a revision whose candidate row never
// got enqueued is invisible to the GC forever, and without this nothing ever
// reads the bucket back to notice. On the deployment this was built against,
// that leak had reached 27% of the artwork bucket.
type SweepArtworkStorageTask struct {
	runner   ArtworkStorageSweepRunner
	settings ArtworkReconcileSettingsStore
	identity string
}

func NewSweepArtworkStorageTask(runner ArtworkStorageSweepRunner, settings ArtworkReconcileSettingsStore, identity string) *SweepArtworkStorageTask {
	return &SweepArtworkStorageTask{runner: runner, settings: settings, identity: identity}
}

func (t *SweepArtworkStorageTask) Key() string  { return "sweep_artwork_storage" }
func (t *SweepArtworkStorageTask) Name() string { return "Sweep Artwork Storage" }
func (t *SweepArtworkStorageTask) Description() string {
	return "Deletes cached artwork objects that no catalog record references, reclaiming revisions the artwork garbage collector never saw"
}
func (t *SweepArtworkStorageTask) Category() taskmanager.TaskCategory {
	return taskmanager.TaskCategoryMetadata
}
func (t *SweepArtworkStorageTask) IsHidden() bool { return false }

func (t *SweepArtworkStorageTask) DefaultTriggers() []taskmanager.TriggerConfig {
	// Daily. The sweep only reclaims space, so running it often buys nothing;
	// running it rarely lets the leak grow between passes.
	return []taskmanager.TriggerConfig{
		{Type: taskmanager.TriggerTypeInterval, IntervalMs: int64((24 * time.Hour) / time.Millisecond)},
	}
}

// ShouldRun skips scheduled runs when the sweep cannot work safely.
func (t *SweepArtworkStorageTask) ShouldRun(ctx context.Context) (bool, error) {
	if t.runner == nil || t.settings == nil {
		return false, nil
	}
	return true, nil
}

func (t *SweepArtworkStorageTask) parseCheckpoint(raw string) artworkSweepCheckpoint {
	start := artworkSweepCheckpoint{Identity: t.identity, Prefix: artworkSweepCorePrefixes[0]}
	if raw == "" {
		return start
	}
	var saved artworkSweepCheckpoint
	if json.Unmarshal([]byte(raw), &saved) != nil {
		return start
	}
	// A checkpoint from a different bucket carries a continuation token that
	// is meaningless here; restart rather than resume into nowhere.
	if saved.Identity != t.identity {
		return start
	}
	// The cursor is resumed without asking which prefixes are tracked: that
	// lookup reads the whole GC table, and only picking the next prefix needs
	// it. A prefix the sweep refuses would be refused on every run.
	if !metadata.ArtworkSweepablePrefix(saved.Prefix) {
		return start
	}
	return saved
}

// sweepPrefixes returns one sweep cycle in two parts: the core prefixes in
// their order, then every other prefix the GC tracks artwork under, sorted. A
// core prefix whose name is also tracked under another spelling is left out,
// for the reason ArtworkStorageSweeper.Prefixes leaves such names out.
func (t *SweepArtworkStorageTask) sweepPrefixes(ctx context.Context) (core, tracked []string, err error) {
	found, aliased, err := t.runner.Prefixes(ctx)
	if err != nil {
		return nil, nil, err
	}
	for _, prefix := range artworkSweepCorePrefixes {
		if !slices.Contains(aliased, prefix) {
			core = append(core, prefix)
		}
	}
	for _, prefix := range found {
		if !slices.Contains(artworkSweepCorePrefixes, prefix) {
			tracked = append(tracked, prefix)
		}
	}
	return core, tracked, nil
}

func (t *SweepArtworkStorageTask) saveCheckpoint(ctx context.Context, previous string, cp artworkSweepCheckpoint) {
	encoded, err := json.Marshal(cp)
	if err != nil {
		return
	}
	// SweepPrefix releases its lock before returning. Publish progress only if
	// another node hasn't moved the cursor since this run read it.
	if err := t.settings.UpdateAtomic(ctx, func(current map[string]string) (map[string]string, error) {
		if current[ArtworkStorageSweepCheckpointKey] != previous {
			return nil, nil
		}
		return map[string]string{ArtworkStorageSweepCheckpointKey: string(encoded)}, nil
	}); err != nil {
		// Losing the cursor costs re-walking a prefix, which is wasted listing
		// but never wrong: the sweep is idempotent.
		slog.WarnContext(ctx, "artwork storage sweep: saving checkpoint failed",
			"component", "taskmanager", "error", err)
	}
}

// nextPrefix returns the prefix after current in the cycle sweepPrefixes
// builds, wrapping to the first, and "" when the cycle is empty. Current can
// have left the cycle while the cursor was on it: a tracked prefix once the GC
// has deleted its last revision, a core one once its name is tracked under
// another spelling. The cycle then goes on from where current stood rather
// than starting over.
func nextPrefix(core, tracked []string, current string) string {
	cycle := slices.Concat(core, tracked)
	if len(cycle) == 0 {
		return ""
	}
	if i := slices.Index(cycle, current); i >= 0 {
		return cycle[(i+1)%len(cycle)]
	}
	if i := slices.Index(artworkSweepCorePrefixes, current); i >= 0 {
		for _, prefix := range artworkSweepCorePrefixes[i+1:] {
			if slices.Contains(core, prefix) {
				return prefix
			}
		}
		if len(tracked) > 0 {
			return tracked[0]
		}
		return cycle[0]
	}
	for _, prefix := range tracked {
		if prefix > current {
			return prefix
		}
	}
	return cycle[0]
}

func (t *SweepArtworkStorageTask) Execute(ctx context.Context, progress taskmanager.ProgressReporter) error {
	if t.runner == nil || t.settings == nil {
		progress.Report(100, "Artwork storage sweep is not configured")
		return nil
	}

	previous, err := t.settings.Get(ctx, ArtworkStorageSweepCheckpointKey)
	if err != nil {
		return fmt.Errorf("reading artwork storage sweep checkpoint: %w", err)
	}
	cp := t.parseCheckpoint(previous)
	progress.Report(5, fmt.Sprintf("Sweeping %s", cp.Prefix))

	stats, err := t.runner.SweepPrefix(ctx, cp.Prefix, cp.Token, artworkSweepPagesPerRun)

	// Persist whatever progress was made before reporting an error: the work
	// already done is real, and re-walking it on the next run is pure waste.
	//
	// A skipped run with no completed page did none, and another node may be
	// mid-sweep holding the lock: writing our stale cursor back would drag that
	// node's progress backwards. A later unsafe page still leaves the cursor at
	// the last completed page, which is real progress and must be persisted.
	//
	// A page the anomaly guard refused moves the sweep on to the next prefix.
	// Resuming at that page would refuse it again on every run, and since the
	// prefixes are walked in turn, the ones after it would never be swept. The
	// refused prefix is walked again from its start when the cycle comes back
	// to it, by which time the GC may have caught up with what stopped it.
	switch {
	case stats.Skipped && stats.Pages == 0:
	case stats.PrefixDone, stats.StoppedOnAnomaly:
		// Without the tracked prefixes there is no telling which comes next.
		// Leave the cursor where this run found it and fail; the next run walks
		// the rest of this prefix again and retries.
		core, tracked, prefixesErr := t.sweepPrefixes(ctx)
		if prefixesErr != nil {
			err = errors.Join(err, fmt.Errorf("listing tracked prefixes: %w", prefixesErr))
			break
		}
		// With every prefix left out there is nothing safe to sweep next;
		// keep the cursor, and the next finished run asks again.
		if next := nextPrefix(core, tracked, cp.Prefix); next != "" {
			t.saveCheckpoint(ctx, previous, artworkSweepCheckpoint{Identity: t.identity, Prefix: next})
		}
	default:
		t.saveCheckpoint(ctx, previous, artworkSweepCheckpoint{Identity: t.identity, Prefix: cp.Prefix, Token: stats.NextToken})
	}

	if data, marshalErr := json.Marshal(stats); marshalErr == nil {
		progress.SetResultData(data)
	}
	if err != nil {
		return fmt.Errorf("sweeping artwork storage: %w", err)
	}

	if stats.Skipped {
		message := stats.SkipReason
		if message == "" {
			message = "Artwork storage sweep skipped"
		}
		progress.Report(100, message)
		return nil
	}

	progress.Report(100, fmt.Sprintf(
		"Swept %d objects in %s: %d referenced, %d deleted, %d left to artwork GC, %d too new, %d unrecognized",
		stats.Scanned, cp.Prefix, stats.Referenced, stats.Deleted, stats.LeftToGC, stats.TooNew, stats.Unparsable,
	))
	return nil
}
