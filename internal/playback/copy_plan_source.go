package playback

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync/atomic"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/playback/keyframes"
)

// The cache key includes the device, inode and ctime. Those can change under
// an unchanged file: chown, setfattr and backups touch the ctime, and a
// remount, SMB or FUSE can renumber it. This second fingerprint keeps only the
// size, the modification time and the bytes read while planning the cuts.
// Never accept it alone as proof that the rest of a file is unchanged.
func copySourceIdentity(idx keyframes.Index) string {
	file := idx.File
	if file.Revision == "" || len(idx.Sample) == 0 {
		return ""
	}
	return copyRevision(fmt.Sprintf("%x:%x:%x", file.ModTime.UnixNano(), file.Size, idx.Sample))
}

// maxCopySourceReads bounds the reads of a source whose revision changes
// while it is read, so a file still being written is refused.
const maxCopySourceReads = 3

// errCopySourceChanged reports a source whose revision isn't the expected one.
var errCopySourceChanged = errors.New("the source file changed")

// rereadCopySource repeats a read that ends with errCopySourceChanged. A
// network mount can report a wrong change time for a moment, and chown or a
// backup can touch it, so one change does not mean the file is being replaced.
// A read that returns data must check the revision it used, if the source has
// one, so its result never mixes two files.
func rereadCopySource[T any](read func() (T, error)) (T, error) {
	for reads := 1; ; reads++ {
		result, err := read()
		if reads == maxCopySourceReads || !errors.Is(err, errCopySourceChanged) {
			return result, err
		}
	}
}

type copyObservation struct {
	revision string
	// file is the cache key from a successful recheck after a metadata change.
	file keyframes.Version
}

func trackCopySource(revision string) *atomic.Pointer[copyObservation] {
	p := new(atomic.Pointer[copyObservation])
	p.Store(&copyObservation{revision: revision})
	return p
}

// Local opens and reads can outlive cancellation on a stalled mount.
// Keep the recheck deadline and limit the number of blocked reads.
var copyIndexRechecks = make(chan struct{}, maxConcurrentCopySeekProbes)

func recheckCopyIndex(ctx context.Context, path string) (keyframes.Index, error) {
	// A path that now names a directory or pipe cannot supply this plan.
	info, err := fspath.StatContext(ctx, path)
	if err != nil {
		return keyframes.Index{}, err
	}
	if !info.Mode().IsRegular() {
		return keyframes.Index{}, keyframes.ErrNoIndex
	}
	select {
	case copyIndexRechecks <- struct{}{}:
	case <-ctx.Done():
		return keyframes.Index{}, ctx.Err()
	}
	read := loadKeyframeIndex
	var idx keyframes.Index
	done := make(chan struct{})
	go func() {
		idx, err = read(ctx, path)
		<-copyIndexRechecks
		close(done)
	}()
	select {
	case <-ctx.Done():
		return keyframes.Index{}, ctx.Err()
	case <-done:
		if ctx.Err() != nil {
			return keyframes.Index{}, ctx.Err()
		}
		return idx, err
	}
}

// Keep using the full revision for cache lookups. Before accepting a new
// revision for an active playlist, read the index and the input start again
// and compare every cut.
func (p *copySegmentPlan) checkSource(ctx context.Context, path string) error {
	_, err := p.checkedFile(ctx, path)
	return err
}

// Return the exact version checked by this run. A concurrent restart can
// verify a newer revision before this run needs to reject a bad index.
func (p *copySegmentPlan) checkedFile(ctx context.Context, path string) (keyframes.Version, error) {
	// The rechecks share the time one stat and one index read may take.
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return rereadCopySource(func() (keyframes.Version, error) { return p.checkFileOnce(ctx, path) })
}

func (p *copySegmentPlan) checkFileOnce(ctx context.Context, path string) (keyframes.Version, error) {
	if fspath.IsRelayed(path) {
		// A relay serves one granted size and modification time and has no
		// local revision to compare.
		return p.file, nil
	}
	if p.sourceIdentity == "" || p.observed == nil {
		return p.file, checkCopySource(ctx, path, p.sourceRevision)
	}
	previous := p.observed.Load()
	changed := checkCopySource(ctx, path, previous.revision)
	if !errors.Is(changed, ErrKeyframePlanChanged) {
		if previous.file.Revision != "" {
			return previous.file, changed
		}
		return p.file, changed
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	idx, err := recheckCopyIndex(ctx, path)
	// The read found another file, which a wrong change time can't cause. Don't
	// read again: the original may be back by then.
	replaced := fmt.Errorf("%w: its source no longer matches the plan", ErrKeyframePlanChanged)
	if errors.Is(err, keyframes.ErrNoIndex) {
		return keyframes.Version{}, replaced
	}
	if err != nil {
		return keyframes.Version{}, fmt.Errorf("%w: recheck copy index: %w", ErrKeyframePlanUnavailable, err)
	}
	now := &copyObservation{revision: copyRevision(idx.File.Revision), file: idx.File}
	if copySourceIdentity(idx) != p.sourceIdentity {
		return keyframes.Version{}, replaced
	}
	if !slices.Equal(idx.Keyframes, p.keyframes) {
		return keyframes.Version{}, replaced
	}
	last := len(p.durations) - 1
	if math.Abs(idx.VideoEnd-p.keyframes[p.firstKey[last]]-p.durations[last]) > 1e-6 {
		return keyframes.Version{}, replaced
	}
	start, err := plannedInputStart(ctx, TranscodeOpts{FFmpegPath: p.ffmpegPath, InputPath: path}, idx.File)
	if errors.Is(err, ErrKeyframePlanChanged) {
		return keyframes.Version{}, changed
	}
	if err != nil {
		return keyframes.Version{}, fmt.Errorf("%w: recheck copy start: %w", ErrKeyframePlanUnavailable, err)
	}
	if start != p.inputStart {
		return keyframes.Version{}, replaced
	}
	if !p.observed.CompareAndSwap(previous, now) && p.observed.Load().revision != now.revision {
		return keyframes.Version{}, changed
	}
	return idx.File, nil
}
