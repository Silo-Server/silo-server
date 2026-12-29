package embeddedsub

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

// VerifiedFile identifies a movie revision for subtitle staging. It either
// owns a dedicated open or checks the revision on each open by path.
type VerifiedFile struct {
	path     string
	file     *os.File
	revision string
	refs     atomic.Int32
}

// NewVerifiedFile takes ownership of the staging open. The caller releases
// its reference when staging ends. Never pass the encoder's open here:
// POSIX_FADV_RANDOM applies to the open file description.
func NewVerifiedFile(file *os.File, revision string) *VerifiedFile {
	adviseRandom(file)
	f := &VerifiedFile{path: file.Name(), file: file, revision: revision}
	f.refs.Store(1)
	return f
}

// NewVerifiedPath is for staging without an inherited file descriptor.
// It owns no open file, so shared reads can retain it without cleanup.
func NewVerifiedPath(path, revision string) *VerifiedFile {
	return &VerifiedFile{path: path, revision: revision}
}

// A nil source uses the ordinary path or relay.
func (f *VerifiedFile) File() *os.File {
	if f == nil {
		return nil
	}
	return f.file
}

func (f *VerifiedFile) Revision() string {
	if f == nil {
		return ""
	}
	return f.revision
}

// Retain must run while the caller still owns a reference, before it
// starts the goroutine that will release this one.
func (f *VerifiedFile) Retain() {
	if f.File() != nil {
		f.refs.Add(1)
	}
}

func (f *VerifiedFile) Release() {
	if f.File() != nil && f.refs.Add(-1) == 0 {
		_ = f.file.Close()
	}
}

// sourceOpens bounds open/fstat calls still blocked in the kernel after their
// caller gives up. Waiting for a slot observes the caller's cancellation too.
var sourceOpens = make(chan struct{}, 32)

var (
	sourceOpeningMu sync.Mutex
	sourceOpening   = map[string]chan struct{}{}
)

// openFile returns on cancellation and closes any descriptor that arrives
// after the caller has gone. path is a library path or a relayed input (a
// transcode node reading through the core), which fspath.OpenReader opens
// alike; ctx bounds a relayed reader's reads.
func openFile(ctx context.Context, path, revision string) (fspath.Reader, os.FileInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	// Wait for a prior open of this path before starting another. A stalled
	// mount then holds one kernel call even when requests repeatedly retry.
	var finished chan struct{}
	for {
		sourceOpeningMu.Lock()
		pending := sourceOpening[path]
		if pending == nil {
			finished = make(chan struct{})
			sourceOpening[path] = finished
		}
		sourceOpeningMu.Unlock()
		if pending == nil {
			break
		}
		select {
		case <-pending:
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
	finish := func() {
		sourceOpeningMu.Lock()
		delete(sourceOpening, path)
		close(finished)
		sourceOpeningMu.Unlock()
	}
	select {
	case sourceOpens <- struct{}{}:
	case <-ctx.Done():
		finish()
		return nil, nil, ctx.Err()
	}
	type opened struct {
		file fspath.Reader
		info os.FileInfo
		err  error
	}
	done := make(chan opened)
	go func() {
		defer finish()
		defer func() { <-sourceOpens }()
		f, info, err := openFileSync(ctx, path, revision)
		select {
		case done <- opened{f, info, err}:
		case <-ctx.Done():
			if f != nil {
				_ = f.Close()
			}
		}
	}()
	select {
	case result := <-done:
		if err := ctx.Err(); err != nil {
			if result.file != nil {
				_ = result.file.Close()
			}
			return nil, nil, err
		}
		return result.file, result.info, result.err
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
}

// openFileSync opens path for reading and advises the kernel that reads of
// a file are random, so it doesn't read ahead around each one: CephFS
// otherwise turns every small read into a fetch of the whole 4 MiB object.
func openFileSync(ctx context.Context, path, revision string) (fspath.Reader, os.FileInfo, error) {
	f, err := fspath.OpenReader(ctx, path)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	file, _ := f.(*os.File)
	if revision != "" {
		// Check the actual open before publishing a header or cues under
		// this revision. A separate stat of the path can see another file.
		if got, _, ok := fspath.FileRevision(file, info); !ok || got != revision {
			_ = f.Close()
			return nil, nil, ErrFileChanged
		}
	}
	if file != nil {
		adviseRandom(file)
	}
	return f, info, nil
}

// fileReader is an io.ReaderAt over a file that stops when its context ends,
// bounds the reads in flight and counts them.
type fileReader struct {
	r io.ReaderAt
	// done and ctxErr are the context's.
	done   <-chan struct{}
	ctxErr func() error
	// sem bounds concurrent reads; nil means unbounded.
	sem chan struct{}
	// bg bounds them further while prio is a background priority.
	bg    chan struct{}
	prio  *Priority
	reads atomic.Int64
	bytes atomic.Int64
	// slow, when set, refuses reads once recent ones were slow.
	slow *slowReads
	// read, when set, bounds total bytes read from r.
	read *readBudget
}

// limitRead bounds the total raw bytes fr may read from its underlying reader.
// Once exceeded, further reads fail with ErrTooLarge without reading more.
// Non-positive limits leave reads unbounded.
func (fr *fileReader) limitRead(limit int64) {
	if limit > 0 {
		fr.read = &readBudget{limit: limit}
	}
}

// readBudget bounds the cumulative raw bytes a fileReader reads from storage.
// Bytes are reserved before each ReadAt so concurrent workers cannot overshoot
// together; unused bytes from short or EOF reads are returned.
type readBudget struct {
	limit    int64
	mu       sync.Mutex
	reserved int64
	exceeded bool
}

func (b *readBudget) err() error {
	return fmt.Errorf("%w: read exceeded %d source bytes", ErrTooLarge, b.limit)
}

func (b *readBudget) refused() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.exceeded {
		return b.err()
	}
	return nil
}

// reserve claims up to want bytes for an upcoming ReadAt. When fewer than want
// bytes remain, it caps the read at left+1 bytes (probe=true) so an EOF read
// that fits within left still succeeds while more data trips the limit without
// pulling a full want from storage.
func (b *readBudget) reserve(want int) (claimed int, probe bool, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.exceeded {
		return 0, false, b.err()
	}
	left := b.limit - b.reserved
	if left <= 0 {
		b.exceeded = true
		return 0, false, b.err()
	}
	if int64(want) <= left {
		b.reserved += int64(want)
		return want, false, nil
	}
	b.reserved += left + 1
	return int(left) + 1, true, nil
}

// finish reconciles the bytes actually read against claimed and trips the limit
// if a probe read reached the sentinel byte past the remaining budget.
func (b *readBudget) finish(claimed, got int, probe bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reserved -= int64(claimed - got)
	if probe && got == claimed {
		b.exceeded = true
		return b.err()
	}
	return nil
}

// background bounds the reads to n in flight while prio isn't raised.
func (fr *fileReader) background(prio *Priority, n int) {
	fr.prio, fr.bg = prio, make(chan struct{}, n)
}

// giveWayWhenSlow refuses reads, with ErrSlowReads, once the last
// slowReadSample of them took longer than limit on average
// (ReadOptions.SlowRead). Zero never refuses.
func (fr *fileReader) giveWayWhenSlow(limit time.Duration) {
	if limit > 0 {
		fr.slow = &slowReads{limit: limit}
	}
}

// slowReads keeps the latency of a read's latest reads.
type slowReads struct {
	limit  time.Duration
	mu     sync.Mutex
	recent [slowReadSample]time.Duration
	n      int
	sum    time.Duration
	// err is set once the reads were slow.
	err error
}

// record adds a read that started at start and just ended.
func (s *slowReads) record(start time.Time) {
	d := time.Since(start)
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.n % len(s.recent)
	s.sum += d - s.recent[i]
	s.recent[i] = d
	s.n++
	if s.err != nil || s.n < len(s.recent) {
		return
	}
	if mean := s.sum / time.Duration(len(s.recent)); mean > s.limit {
		s.err = fmt.Errorf("%w: the last %d took %v on average", ErrSlowReads, len(s.recent), mean.Round(time.Millisecond))
	}
}

// refused is the error a read starting now gets, if any.
func (s *slowReads) refused() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

func newFileReader(ctx context.Context, r io.ReaderAt, concurrency int) *fileReader {
	fr := &fileReader{r: r, done: ctx.Done(), ctxErr: ctx.Err}
	if concurrency > 0 {
		fr.sem = make(chan struct{}, concurrency)
	}
	return fr
}

func (fr *fileReader) ReadAt(p []byte, off int64) (int, error) {
	if err := fr.ctxErr(); err != nil {
		return 0, err
	}
	if fr.read != nil {
		if err := fr.read.refused(); err != nil {
			return 0, err
		}
	}
	if fr.prio.background() {
		select {
		case fr.bg <- struct{}{}:
			defer func() { <-fr.bg }()
		case <-fr.prio.up:
		case <-fr.done:
			return 0, fr.ctxErr()
		}
	}
	if fr.sem != nil {
		select {
		case fr.sem <- struct{}{}:
		case <-fr.done:
			return 0, fr.ctxErr()
		}
		defer func() { <-fr.sem }()
	}
	if fr.slow != nil {
		if err := fr.slow.refused(); err != nil {
			return 0, err
		}
		defer fr.slow.record(time.Now())
	}
	buf := p
	var (
		claimed int
		probe   bool
	)
	if fr.read != nil && len(p) > 0 {
		var err error
		claimed, probe, err = fr.read.reserve(len(p))
		if err != nil {
			return 0, err
		}
		buf = p[:claimed]
	}
	n, err := fr.r.ReadAt(buf, off)
	fr.reads.Add(1)
	fr.bytes.Add(int64(n))
	if fr.read != nil && claimed > 0 {
		if limitErr := fr.read.finish(claimed, n, probe); limitErr != nil && (err == nil || errors.Is(err, io.EOF)) {
			return 0, limitErr
		}
	}
	return n, err
}

// readUpTo reads up to n bytes at off; fewer at the end of the file. Only a
// failed read is an error.
func readUpTo(r io.ReaderAt, off int64, n int) ([]byte, error) {
	if n <= 0 || off < 0 {
		return nil, nil
	}
	buf := make([]byte, n)
	got, err := r.ReadAt(buf, off)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return buf[:got], nil
}

// stats returns the reads made so far.
func (fr *fileReader) stats() ReadStats {
	return ReadStats{Reads: fr.reads.Load(), Bytes: fr.bytes.Load()}
}
