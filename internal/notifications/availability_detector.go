package notifications

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

const (
	availabilityDetectTimeout = 2 * time.Minute
	// markFullScanTimeout outlasts a database restart.
	markFullScanTimeout = time.Minute
	markFullScanPause   = time.Second
)

// AvailabilityDetector turns completed ingest runs into episode_availability
// facts and release events. It runs after matching/reconcile is complete so
// a release is tied to an actual resolved episode, and it never blocks or
// fails the ingest itself.
type AvailabilityDetector struct {
	releases *ReleaseRepository
	logger   *slog.Logger
	// nudge wakes the fanout worker after new release events land; may be nil.
	nudge func()
}

// NewAvailabilityDetector creates an AvailabilityDetector.
func NewAvailabilityDetector(releases *ReleaseRepository) *AvailabilityDetector {
	return &AvailabilityDetector{
		releases: releases,
		logger:   slog.Default().With("component", "notifications.availability"),
	}
}

// SetFanoutNudge wires the fanout worker wake signal.
func (d *AvailabilityDetector) SetFanoutNudge(nudge func()) {
	if d != nil {
		d.nudge = nudge
	}
}

// AvailabilityKinds selects which content kinds an ingest scope covers.
// Each kind keeps its own seed marker and silent-seeding semantics.
type AvailabilityKinds struct {
	Episodes   bool
	Movies     bool
	Audiobooks bool
	Ebooks     bool
}

// Any reports whether at least one kind is selected.
func (k AvailabilityKinds) Any() bool {
	return k.Episodes || k.Movies || k.Audiobooks || k.Ebooks
}

// availabilityKindOps abstracts the per-kind recording calls so episode and
// movie passes share one detection flow; seed state is kind-keyed in the
// repository itself.
type availabilityKindOps struct {
	kind             string
	recordForLibrary func(ctx context.Context, libraryID int, emitEvents bool) (int, int, error)
	recordForPaths   func(ctx context.Context, libraryID int, scopePaths []string, emitEvents bool) (int, int, error)
}

// MarkFullScan marks the library's kinds seeded as of now, the end of a full
// scan, unless an earlier scan did. The ingest calls it before it reports the
// scan completed and fails the scan with it: a first scan that counts as done
// without its end stored would let the next one take its place, and titles that
// arrived in between would never be announced. A write that fails is retried
// with the same end.
func (d *AvailabilityDetector) MarkFullScan(ctx context.Context, libraryID int, kinds AvailabilityKinds) error {
	if d == nil || d.releases == nil {
		return nil
	}
	ended := time.Now()
	ctx, cancel := context.WithTimeout(ctx, markFullScanTimeout)
	defer cancel()
	if kinds.Episodes {
		if err := d.markFirstScanEnded(ctx, libraryID, EventKindEpisode, ended); err != nil {
			return err
		}
	}
	for _, k := range flatItemKinds {
		if k.Selected(kinds) {
			if err := d.markFirstScanEnded(ctx, libraryID, k.Kind, ended); err != nil {
				return err
			}
		}
	}
	return nil
}

func (d *AvailabilityDetector) markFirstScanEnded(ctx context.Context, libraryID int, kind string, ended time.Time) error {
	for {
		err := d.releases.MarkFirstScanEnded(ctx, libraryID, kind, ended)
		// The foreign key refuses a library that was deleted during its scan.
		if pgErr, ok := errors.AsType[*pgconn.PgError](err); err == nil || (ok && pgErr.Code == "23503") {
			return err
		}
		d.logger.WarnContext(ctx, "storing the end of a full scan failed",
			"library_id", libraryID, "kind", kind, "error", err)
		select {
		case <-ctx.Done():
			return err
		case <-time.After(markFullScanPause):
		}
	}
}

// HandleIngestCompleted records newly available content for a completed
// ingest scope. fullLibrary distinguishes whole-library scans (set-based
// detection, and the scan that seeds a new library) from subtree/file scans
// (path-bounded detection).
//
// Seeding semantics: a library without a seed marker records availability
// silently — "newly available" means newly released to this server, not newly
// seen by the notifications feature. MarkFullScan writes the marker before the
// first full scan completes, so that scan and later ones emit release events,
// but only for titles whose files arrived after it (newReleaseWindow).
func (d *AvailabilityDetector) HandleIngestCompleted(ctx context.Context, libraryID int, fullLibrary bool, scopePaths []string, kinds AvailabilityKinds) {
	if d == nil || d.releases == nil {
		return
	}
	// The scan context is done once the scan finishes; detection runs on its
	// own deadline so cancellation of the parent does not drop availability.
	detectCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), availabilityDetectTimeout)
	defer cancel()

	if kinds.Episodes {
		d.runKind(detectCtx, libraryID, fullLibrary, scopePaths, availabilityKindOps{
			kind:             EventKindEpisode,
			recordForLibrary: d.releases.RecordAvailabilityForLibrary,
			recordForPaths:   d.releases.RecordAvailabilityForPaths,
		})
	}
	for _, k := range flatItemKinds {
		if k.Selected(kinds) {
			d.runKind(detectCtx, libraryID, fullLibrary, scopePaths, d.flatKindOps(k))
		}
	}
}

// flatKindOps binds one flat item kind's registry entry to the shared
// detection flow.
func (d *AvailabilityDetector) flatKindOps(k flatItemKind) availabilityKindOps {
	return availabilityKindOps{
		kind: k.Kind,
		recordForLibrary: func(ctx context.Context, libraryID int, emitEvents bool) (int, int, error) {
			return d.releases.RecordItemAvailabilityForLibrary(ctx, k, libraryID, emitEvents)
		},
		recordForPaths: func(ctx context.Context, libraryID int, scopePaths []string, emitEvents bool) (int, int, error) {
			return d.releases.RecordItemAvailabilityForPaths(ctx, k, libraryID, scopePaths, emitEvents)
		},
	}
}

func (d *AvailabilityDetector) runKind(ctx context.Context, libraryID int, fullLibrary bool, scopePaths []string, ops availabilityKindOps) {
	seeded, err := d.releases.IsContentSeeded(ctx, libraryID, ops.kind)
	if err != nil {
		d.logger.WarnContext(ctx, "seed state lookup failed",
			"library_id", libraryID, "kind", ops.kind, "error", err)
		return
	}
	// An unseeded library records availability silently. A subtree/file
	// ingest never marks it: only a successful full scan proves the back
	// catalog has been captured.
	var inserted, events int
	if fullLibrary {
		inserted, events, err = ops.recordForLibrary(ctx, libraryID, seeded)
	} else {
		inserted, events, err = ops.recordForPaths(ctx, libraryID, scopePaths, seeded)
	}
	if err != nil {
		d.logger.WarnContext(ctx, "availability detection failed",
			"library_id", libraryID, "kind", ops.kind, "error", err)
		return
	}

	if inserted > 0 || events > 0 {
		d.logger.InfoContext(ctx, "availability recorded",
			"library_id", libraryID,
			"kind", ops.kind,
			"full_library", fullLibrary,
			"availability_rows", inserted,
			"release_events", events,
		)
	}
	if events > 0 && d.nudge != nil {
		d.nudge()
	}
}
