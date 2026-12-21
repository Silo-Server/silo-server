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

// The cache key includes ctime. This second fingerprint uses only the
// stable parts of the key and the bytes read while planning the cuts.
// Never accept it alone as proof that the rest of a file is unchanged.
func copySourceIdentity(idx keyframes.Index) string {
	file := idx.File
	if file.Revision == "" || file.Stamp.ID == 0 || len(idx.Sample) == 0 {
		return ""
	}
	return copyRevision(fmt.Sprintf("%x:%x:%x:%x:%x", file.Stamp.Device, file.Stamp.ID, file.ModTime.UnixNano(), file.Size, idx.Sample))
}

type copyObservation struct {
	revision, attributes string
	// file is the cache key from a successful recheck after a metadata change.
	file keyframes.Version
}

func copyAttributes(file keyframes.Version) string {
	if file.Stamp.ID == 0 || file.Revision == "" {
		return ""
	}
	st := file.Stamp
	return copyRevision(fmt.Sprintf("%x:%x:%x:%x", st.Links, st.Mode, st.UID, st.GID))
}

func trackCopySource(revision, attrs string) *atomic.Pointer[copyObservation] {
	p := new(atomic.Pointer[copyObservation])
	p.Store(&copyObservation{revision: revision, attributes: attrs})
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

// chmod and hard links change ctime. Keep using the full revision for
// cache lookups. Before accepting a new revision for an active playlist,
// read the index and the input start again and compare every cut.
func (p *copySegmentPlan) checkSource(ctx context.Context, path string) error {
	_, err := p.checkedFile(ctx, path)
	return err
}

// Return the exact version checked by this run. A concurrent restart can
// verify a newer revision before this run needs to reject a bad index.
func (p *copySegmentPlan) checkedFile(ctx context.Context, path string) (keyframes.Version, error) {
	if p.sourceIdentity == "" || p.observed == nil || fspath.IsRelayed(path) {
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
	if errors.Is(err, keyframes.ErrNoIndex) {
		return keyframes.Version{}, changed
	}
	if err != nil {
		return keyframes.Version{}, fmt.Errorf("%w: recheck copy index: %w", ErrKeyframePlanUnavailable, err)
	}
	now := &copyObservation{revision: copyRevision(idx.File.Revision), attributes: copyAttributes(idx.File), file: idx.File}
	// A changed ctime alone can mean an in-place write that restored the
	// mtime. Only allow a visible metadata change on this same file.
	if previous.attributes == "" || now.attributes == previous.attributes || copySourceIdentity(idx) != p.sourceIdentity {
		return keyframes.Version{}, changed
	}
	if !slices.Equal(idx.Keyframes, p.keyframes) {
		return keyframes.Version{}, changed
	}
	last := len(p.durations) - 1
	if math.Abs(idx.VideoEnd-p.keyframes[p.firstKey[last]]-p.durations[last]) > 1e-6 {
		return keyframes.Version{}, changed
	}
	start, err := plannedInputStart(ctx, TranscodeOpts{FFmpegPath: p.ffmpegPath, InputPath: path}, idx.File)
	if errors.Is(err, ErrKeyframePlanChanged) {
		return keyframes.Version{}, changed
	}
	if err != nil {
		return keyframes.Version{}, fmt.Errorf("%w: recheck copy start: %w", ErrKeyframePlanUnavailable, err)
	}
	if start != p.inputStart {
		return keyframes.Version{}, changed
	}
	if !p.observed.CompareAndSwap(previous, now) && p.observed.Load().revision != now.revision {
		return keyframes.Version{}, changed
	}
	return idx.File, nil
}
