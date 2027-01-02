package trickplay

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/pathscope"
)

// errParked ends an attempt that parked its row (Repository.Park).
var errParked = errors.New("trickplay row parked until a sidecar arrives")

// importSidecar is the first step of a job: it imports a usable sidecar
// beside the file and publishes it, reporting done. Otherwise it records what
// it found and leaves the file to FFmpeg, or parks it in a library that only
// imports. A sidecar the last attempt refused is not read again until it
// changes, the recipe changes, or a requeue forgets the verdict.
func (s *Service) importSidecar(ctx context.Context, job *Job, recipe Recipe) (Published, bool, error) {
	dirPath, base := filepath.Dir(job.FilePath), filepath.Base(job.FilePath)
	var entries []fs.DirEntry
	var video fs.FileInfo
	err := fspath.ErrRelayed
	if !fspath.IsRelayed(job.FilePath) {
		entries, err = fspath.ReadDir(dirPath)
		if err == nil {
			video, err = fspath.Stat(job.FilePath)
		}
	}
	if err != nil {
		// This server cannot read the folder, or the file is a relayed input,
		// which has none. A sidecar a scan saw, or a library that only
		// imports, is left to a server that can; otherwise FFmpeg runs as it
		// did before sidecars, wherever the file is readable.
		if job.ImportOnly || (job.ObservedSidecarFP != nil && *job.ObservedSidecarFP != "") {
			return Published{}, true, &inputError{err: err}
		}
		return Published{}, false, nil
	}
	sidecars := sidecarEntries(base, entries)
	fingerprint, _ := sidecarFingerprint(dirPath, sidecars, nil)

	status := ""
	switch {
	case len(sidecars) == 0:
		if job.ImportOnly {
			status = SidecarAwaiting
		}
	case job.SidecarStatus == SidecarInvalid && job.EvaluatedSidecarFP == fingerprint:
		status = SidecarInvalid
	default:
		published, err := s.importSidecars(ctx, job, recipe, dirPath, video, sidecars, fingerprint)
		var invalid *sidecarInvalidError
		switch {
		case err == nil:
			return published, true, nil
		case errors.Is(err, errSidecarStale):
			status = SidecarStale
		case errors.As(err, &invalid):
			status = SidecarInvalid
			s.logger.InfoContext(ctx, "trickplay sidecar refused", "file_id", job.FileID, "reason", invalid.reason)
		default:
			// A retry waits out its backoff: recording what was read keeps a
			// scan's observation of the same sidecar from waking it early. An
			// earlier refusal stays only with the sidecar it was made on.
			check := SidecarCheck{Fingerprint: fingerprint, Recipe: recipe.String(), Observed: job.ObservedSidecarFP}
			if fingerprint == job.EvaluatedSidecarFP {
				check.Status = job.SidecarStatus
			}
			if _, rerr := s.queue.RecordSidecarCheck(ctx, job.FileID, job.LeaseToken, check); rerr != nil && ctx.Err() == nil {
				s.logger.WarnContext(ctx, "record trickplay sidecar check failed", "file_id", job.FileID, "error", rerr)
			}
			return Published{}, true, err
		}
	}

	check := SidecarCheck{Fingerprint: fingerprint, Status: status, Recipe: recipe.String(), Observed: job.ObservedSidecarFP}
	if job.ImportOnly {
		ok, err := s.queue.Park(ctx, job.FileID, job.LeaseToken, s.store.Identity(), check)
		if err != nil {
			return Published{}, true, leaseAware(ctx, err)
		}
		if !ok {
			return Published{}, true, errLeaseLost
		}
		return Published{}, true, errParked
	}
	if fingerprint != job.EvaluatedSidecarFP || status != job.SidecarStatus || job.ObservedSidecarFP == nil || *job.ObservedSidecarFP != fingerprint {
		ok, err := s.queue.RecordSidecarCheck(ctx, job.FileID, job.LeaseToken, check)
		if err != nil {
			return Published{}, true, leaseAware(ctx, err)
		}
		if !ok {
			return Published{}, true, errLeaseLost
		}
	}
	return Published{}, false, nil
}

// importSidecars tries the file's sidecars, best first: a .trickplay folder,
// whose sheets are copied as they are, then BIF files by how close their
// width and interval are to the recipe's. It returns the first one that
// imports, else the best one's error. A sidecar refused after its upload
// began gives that revision up for the next.
func (s *Service) importSidecars(ctx context.Context, job *Job, recipe Recipe, dirPath string, video fs.FileInfo, sidecars []string, fingerprint string) (Published, error) {
	dir, err := openSidecarDir(dirPath)
	if err != nil {
		return Published{}, &inputError{err: err}
	}
	defer func() { _ = dir.Close() }()
	stem := strings.TrimSuffix(filepath.Base(job.FilePath), filepath.Ext(job.FilePath))
	type candidate struct {
		name               string
		bif                bool
		width, intervalSec int
	}
	var candidates []candidate
	for _, name := range sidecars {
		if name == stem+trickplayDirSuffix {
			candidates = append(candidates, candidate{name: name})
			continue
		}
		width, intervalSec, _ := parseBIFName(stem, name)
		candidates = append(candidates, candidate{name: name, bif: true, width: width, intervalSec: intervalSec})
	}
	// The .trickplay folder first, then BIF files whose names give a width,
	// then the rest.
	rank := func(c candidate) int {
		switch {
		case !c.bif:
			return 0
		case c.width > 0:
			return 1
		}
		return 2
	}
	byWidth := closestWidth(recipe.Width)
	byInterval := closestWidth(recipe.IntervalMS / 1000)
	slices.SortStableFunc(candidates, func(a, b candidate) int {
		return cmp.Or(cmp.Compare(rank(a), rank(b)), byWidth(a.width, b.width), byInterval(a.intervalSec, b.intervalSec))
	})
	candidates = candidates[:min(len(candidates), maxSidecarCandidates)]

	var revision, stored int64
	upload := func(index int, data []byte) error {
		// One budget across every candidate: the sheets of one refused
		// partway stay in the store until their grace ends, so aliases of
		// one oversized sidecar cannot each store their own.
		if stored += int64(len(data)); stored > maxSidecarBytes {
			return invalidSidecar("the sidecars beside the file make more than %d bytes of sheets", maxSidecarBytes)
		}
		if revision == 0 {
			rev, ok, err := s.queue.BeginUpload(ctx, job.FileID, job.LeaseToken)
			if err != nil {
				return leaseAware(ctx, err)
			}
			if !ok {
				return errLeaseLost
			}
			revision = rev
		}
		key := SheetKey(job.FileID, revision, index)
		if err := s.store.Put(ctx, key, data); err != nil {
			return leaseAware(ctx, fmt.Errorf("store %s: %w", key, err))
		}
		return nil
	}
	var first error
	for _, c := range candidates {
		var sheets sidecarSheets
		var err error
		if c.bif {
			sheets, err = importBIF(ctx, dir, c.name, c.intervalSec, video, job.DurationSeconds, recipe, upload)
		} else {
			sheets, err = importTrickplayFolder(ctx, dir, c.name, video, job.DurationSeconds, recipe, upload)
		}
		if err == nil {
			return s.publishImported(ctx, job, recipe, revision, sheets, fingerprint)
		}
		var invalid *sidecarInvalidError
		if !errors.Is(err, errSidecarStale) && !errors.As(err, &invalid) {
			return Published{}, err
		}
		if revision != 0 {
			ok, aerr := s.queue.AbandonUpload(ctx, job.FileID, job.LeaseToken)
			if aerr != nil {
				return Published{}, leaseAware(ctx, aerr)
			}
			if !ok {
				return Published{}, errLeaseLost
			}
			revision = 0
		}
		first = cmp.Or(first, err)
		if stored > maxSidecarBytes {
			break
		}
	}
	return Published{}, first
}

// publishImported publishes the sheets of an imported sidecar.
func (s *Service) publishImported(ctx context.Context, job *Job, recipe Recipe, revision int64, sheets sidecarSheets, fingerprint string) (Published, error) {
	published := Published{
		Recipe:        recipe,
		StoreIdentity: s.store.Identity(),
		// Sheets imported for an HDR file are whatever its writer made; the
		// conversion is recorded as FFmpeg's would be, so the tone-map sweep
		// leaves them alone.
		ToneMapSource: toneMapKey(sheetsToneMap(&models.MediaFile{HDR: job.HDR, VideoTracks: job.VideoTracks})),
		Height:        sheets.height,
		Count:         sheets.count,
		SheetBytes:    sheets.sheetBytes,
		Decoder:       "sidecar",
		Sidecar: &ImportedSidecar{Source: sheets.source, Width: sheets.width, Columns: sheets.columns, Rows: sheets.rows,
			IntervalMS: sheets.intervalMS, Fingerprint: fingerprint, Observed: job.ObservedSidecarFP},
	}
	err := s.publish(ctx, job, revision, &published)
	return published, err
}

// SidecarObservation is a file whose sidecars a scan saw change.
type SidecarObservation struct {
	FileID      int
	Fingerprint string
}

// CheckSidecars records the sidecars a scan of library folderID saw beside
// its files. listing maps each folder the scan read to the names of its
// .trickplay folders and .bif files. A file whose sidecars differ from what
// its last attempt read is requeued by the reconcile pass this starts; only
// files already queued for previews are checked. A file with a sidecar that leads
// to a directory the scan found offline (pathscope.WithOffline) is left as it is.
func (s *Service) CheckSidecars(ctx context.Context, folderID int, listing map[string][]string) error {
	if s == nil || s.repo == nil || len(listing) == 0 {
		return nil
	}
	dirs := make([]string, 0, len(listing))
	withSidecars := make([]bool, 0, len(listing))
	for dir, names := range listing {
		dirs = append(dirs, dir)
		withSidecars = append(withSidecars, len(names) > 0)
	}
	files, err := s.repo.sidecarCheckFiles(ctx, folderID, dirs, withSidecars)
	if err != nil {
		return err
	}
	offline := pathscope.Offline(ctx)
	indexes := make(map[string]map[string][]string)
	var changed []SidecarObservation
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		dir := filepath.Dir(f.path)
		names, read := listing[dir]
		if !read {
			continue
		}
		var matches []string
		if len(names) > 0 {
			if indexes[dir] == nil {
				indexes[dir] = sidecarsByStem(names)
			}
			base := filepath.Base(f.path)
			matches = indexes[dir][strings.TrimSuffix(base, filepath.Ext(base))]
		}
		fingerprint, ok := sidecarFingerprint(dir, matches, offline)
		if !ok {
			// What was last seen stands until the directory answers again.
			continue
		}
		if f.observed == nil || *f.observed != fingerprint {
			changed = append(changed, SidecarObservation{FileID: f.id, Fingerprint: fingerprint})
		}
	}
	if len(changed) == 0 {
		return nil
	}
	if err := s.repo.RecordObservedSidecars(ctx, changed); err != nil {
		return err
	}
	s.ReconcileSoon()
	return nil
}

// reconcileIfSidecarsChanged asks for a reconcile pass when a scan, on any
// server, saw fileID's sidecars change while a job held its lease: the pass
// that scan asked for skipped the row. It runs once the job's outcome is
// recorded.
func (s *Service) reconcileIfSidecarsChanged(ctx context.Context, fileID int) {
	if s.repo == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	// A failed read asks too: a pass that finds nothing costs less than a
	// change left until the periodic one.
	if changed, err := s.repo.sidecarsChanged(ctx, fileID); err != nil || changed {
		s.ReconcileSoon()
	}
}
