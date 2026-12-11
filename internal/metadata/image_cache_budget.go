package metadata

import (
	"bytes"
	"context"
	"io"
	"sync"
)

const (
	// artworkPipelineSmallReserve is the upfront reservation taken for each
	// prefetched artwork job. Typical posters and stills fit within 1 MiB, so
	// normal downloads never contend on the large-download gate.
	artworkPipelineSmallReserve int64 = 1 << 20
	// artworkPipelineMinBudget keeps enough headroom above all upfront fetch
	// reserves (at most 8 MiB for concurrency <= 2) for a single MaxArtworkSourceBytes
	// (25 MiB) download without deadlocking, while bounding sub-1 GiB containers.
	artworkPipelineMinBudget int64 = 40 << 20
	// artworkPipelinePerEncoderBudget scales buffered artwork bytes with worker
	// concurrency up to artworkPipelineMaxBudget.
	artworkPipelinePerEncoderBudget int64 = 16 << 20
	artworkPipelineMaxBudget        int64 = 96 << 20
)

type artworkByteReservationKey struct{}

// WithArtworkByteReservation attaches a streaming byte-budget callback to ctx
// so artwork downloaders reserve memory against the processor's pipeline budget
// as response bodies are read.
func WithArtworkByteReservation(ctx context.Context, reserve func(context.Context, int64) error) context.Context {
	if reserve == nil {
		return ctx
	}
	return context.WithValue(ctx, artworkByteReservationKey{}, reserve)
}

// ArtworkByteReservation returns the streaming byte-budget callback attached to
// ctx, or nil when none is configured.
func ArtworkByteReservation(ctx context.Context) func(context.Context, int64) error {
	if ctx == nil {
		return nil
	}
	reserve, _ := ctx.Value(artworkByteReservationKey{}).(func(context.Context, int64) error)
	return reserve
}

// artworkPipelineByteBudget bounds total buffered artwork bytes across
// in-flight downloads, queued decoded inputs, and queued encoded variants.
//
// Downloads up to artworkPipelineSmallReserve (1 MiB) run concurrently using
// their upfront reservation. Known-size fetches reserve their full byte count
// atomically against limit so concurrent multi-MiB transfers proceed whenever
// headroom allows. Unknown-size streams growing incrementally past the upfront
// reserve acquire largeFetch so at most one stream grows chunk-by-chunk while
// remaining headroom always exceeds MaxArtworkSourceBytes, preventing deadlock.
type artworkPipelineByteBudget struct {
	limit      int64
	largeFetch chan struct{}

	mu     sync.Mutex
	used   int64
	notify chan struct{}
}

func newArtworkPipelineByteBudget(concurrency int) *artworkPipelineByteBudget {
	if concurrency <= 0 {
		concurrency = 4
	}
	limit := min(artworkPipelineMaxBudget, max(artworkPipelineMinBudget, int64(concurrency)*artworkPipelinePerEncoderBudget))
	return &artworkPipelineByteBudget{
		limit:      limit,
		largeFetch: make(chan struct{}, 1),
		notify:     make(chan struct{}),
	}
}

func (b *artworkPipelineByteBudget) acquire(ctx context.Context, n int64) error {
	if b == nil || n <= 0 {
		return nil
	}
	for {
		b.mu.Lock()
		if b.used+n <= b.limit || (b.used == 0 && n > b.limit) {
			b.used += n
			b.mu.Unlock()
			return nil
		}
		waitCh := b.notify
		b.mu.Unlock()

		select {
		case <-waitCh:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (b *artworkPipelineByteBudget) adjust(delta int64) {
	if b == nil || delta == 0 {
		return
	}
	b.mu.Lock()
	b.used += delta
	if b.used < 0 {
		b.used = 0
	}
	if delta < 0 {
		close(b.notify)
		b.notify = make(chan struct{})
	}
	b.mu.Unlock()
}

func (b *artworkPipelineByteBudget) acquireLease(ctx context.Context) (*artworkByteLease, error) {
	if b == nil {
		return nil, nil
	}
	reserve := min(artworkPipelineSmallReserve, b.limit)
	if err := b.acquire(ctx, reserve); err != nil {
		return nil, err
	}
	return &artworkByteLease{budget: b, held: reserve}, nil
}

// artworkByteLease tracks one job's byte reservation across fetch, encode, and
// store. A lease is owned by one pipeline stage at a time.
type artworkByteLease struct {
	budget     *artworkPipelineByteBudget
	held       int64
	holdsLarge bool
}

// ensureCapacity grows the lease to cover needed bytes during a download or
// local read. Normal images within the upfront 1 MiB reserve return at once.
// A first atomic reservation (for example HTTP Content-Length or local
// stat.Size()) acquires straight from budget without taking largeFetch so
// concurrent multi-MiB fetches overlap when budget headroom allows; any
// further incremental growth acquires largeFetch to prevent deadlock.
func (l *artworkByteLease) ensureCapacity(ctx context.Context, needed int64) error {
	if l == nil || l.budget == nil || needed <= l.held {
		return nil
	}
	if !l.holdsLarge && l.held > artworkPipelineSmallReserve {
		select {
		case l.budget.largeFetch <- struct{}{}:
			l.holdsLarge = true
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	target := min(needed, MaxArtworkSourceBytes+1)
	if target <= l.held {
		return nil
	}
	delta := target - l.held
	if err := l.budget.acquire(ctx, delta); err != nil {
		return err
	}
	l.held += delta
	return nil
}

// finishFetch releases the large-download gate and adjusts the lease to the
// actual buffered source size once reading finishes.
func (l *artworkByteLease) finishFetch(actualBytes int64) {
	if l == nil || l.budget == nil {
		return
	}
	if l.holdsLarge {
		<-l.budget.largeFetch
		l.holdsLarge = false
	}
	l.adjustNonBlocking(actualBytes)
}

// tryAdjustWithinLimit updates the lease to newBytes when doing so shrinks the
// reservation or stays within budget.limit. It returns false without modifying
// the lease when growing would exceed budget.limit.
func (l *artworkByteLease) tryAdjustWithinLimit(newBytes int64) bool {
	if l == nil || l.budget == nil {
		return true
	}
	if newBytes < 0 {
		newBytes = 0
	}
	delta := newBytes - l.held
	if delta <= 0 {
		l.held = newBytes
		l.budget.adjust(delta)
		return true
	}
	l.budget.mu.Lock()
	defer l.budget.mu.Unlock()
	if l.budget.used+delta > l.budget.limit {
		return false
	}
	l.budget.used += delta
	l.held = newBytes
	return true
}

// adjustNonBlocking updates the lease to newBytes without blocking. Encoders
// call this when swapping raw source bytes for encoded WebP variants so
// downstream stages always make forward progress.
func (l *artworkByteLease) adjustNonBlocking(newBytes int64) {
	if l == nil || l.budget == nil {
		return
	}
	if newBytes < 0 {
		newBytes = 0
	}
	delta := newBytes - l.held
	l.held = newBytes
	l.budget.adjust(delta)
}

// release returns any remaining reserved bytes and the large-download gate.
func (l *artworkByteLease) release() {
	if l == nil || l.budget == nil {
		return
	}
	if l.holdsLarge {
		<-l.budget.largeFetch
		l.holdsLarge = false
	}
	if l.held > 0 {
		held := l.held
		l.held = 0
		l.budget.adjust(-held)
	}
}

func encodedImageBytes(encoded *EncodedImage) int64 {
	if encoded == nil || encoded.Variants == nil {
		return 0
	}
	var total int64
	for _, v := range encoded.Variants.Variants {
		total += int64(len(v.Data))
	}
	return total
}

// ReadBoundedSize reads at most expected bytes from r into a single
// pre-allocated slice (avoiding io.ReadAll's doubling copies) and probes one
// extra byte to report whether r held more than expected bytes.
func ReadBoundedSize(r io.Reader, expected int64) (data []byte, exceeded bool, err error) {
	if expected < 0 {
		expected = 0
	}
	buf := make([]byte, expected+1)
	n := 0
	for n < len(buf) {
		m, rerr := r.Read(buf[n:])
		n += m
		if int64(n) > expected {
			return nil, true, nil
		}
		if rerr == io.EOF {
			if n < len(buf)-1 {
				return bytes.Clone(buf[:n]), false, nil
			}
			return buf[:n], false, nil
		}
		if rerr != nil {
			return nil, false, rerr
		}
	}
	return nil, true, nil
}

// NewArtworkBudgetedReader wraps r so bytes beyond alreadyReserved are reserved
// in bounded chunks through reserve before reading, preventing unknown-length
// streams from exceeding the artwork pipeline budget.
func NewArtworkBudgetedReader(
	ctx context.Context,
	r io.Reader,
	maxBytes, alreadyReserved int64,
	reserve func(context.Context, int64) error,
) io.Reader {
	if reserve == nil {
		return r
	}
	return &artworkBudgetedReader{
		r:        r,
		reserve:  func(n int64) error { return reserve(ctx, n) },
		maxBytes: maxBytes,
		reserved: alreadyReserved,
	}
}

type artworkBudgetedReader struct {
	r        io.Reader
	reserve  func(int64) error
	maxBytes int64
	read     int64
	reserved int64
}

func (b *artworkBudgetedReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	const maxChunk = 256 << 10
	if len(p) > maxChunk {
		p = p[:maxChunk]
	}
	want := min(b.read+int64(len(p)), b.maxBytes+1)
	if want > b.reserved {
		if err := b.reserve(want); err != nil {
			return 0, err
		}
		b.reserved = want
	}
	n, err := b.r.Read(p)
	b.read += int64(n)
	return n, err
}
