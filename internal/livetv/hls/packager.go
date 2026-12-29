package hls

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"runtime"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// Config is what a Packager needs from the server.
type Config struct {
	// FFmpegPath is the FFmpeg binary, read when an epoch starts.
	FFmpegPath func() string
	// Encoder picks the video encoder of a transcoding rendition and
	// returns a release for the device it took. Nil encodes in software.
	Encoder func(ctx context.Context) (Encoder, func())
	// ToneMap finds the filter that brings a dynamic range down to SDR
	// (ResolveToneMap). Nil, or "", converts HDR without one: the picture is
	// pale, and there is one.
	ToneMap func(ctx context.Context, dynamicRange string) string
	Scratch *Scratch
	// Planner is told when a copy proves unsafe, so that the plan made
	// again for the stream is a transcode. Nil tells no one.
	Planner *Planner
	Logger  *slog.Logger
}

// Packager is livetv.Packager: one FFmpeg process per running epoch.
type Packager struct {
	cfg Config

	mu         sync.Mutex
	closed     bool
	renditions map[*rendition]struct{}
	// started counts the renditions, and gives each its number.
	started int64
	// hardware is what is known of each hardware encoder (backend and device)
	// that failed. A wedged GPU would otherwise cost firstSegmentTimeout on
	// every start.
	hardware map[Encoder]*hwRecord
	// epochs is the last epoch each output of an ingest served, so a
	// rendition planned again on the same ingest numbers on from it: a
	// player holding an older epoch's address is told it is retired, never
	// given another timeline under the same number.
	epochs map[servedOutput]servedEpoch
	// unmended leaves losses to a new run. Tests of those do.
	unmended bool
}

// servedOutput is one output of an ingest.
type servedOutput struct {
	ingestID string
	output   livetv.Output
}

func outputOf(req livetv.PackageRequest) servedOutput {
	return servedOutput{ingestID: req.IngestID, output: req.Plan.Output()}
}

// servedEpoch is an output's last served epoch, and when it was noted.
type servedEpoch struct {
	n  int64
	at time.Time
}

// epochMemory is how long an ingest's last epoch is kept after its last
// rendition ended: a rendition planned again starts at once.
const epochMemory = time.Hour

// hwFailureMemory is how long a hardware encoder that failed is passed over.
const hwFailureMemory = 10 * time.Minute

// hwRecord is what is known of a hardware encoder: when it last made a segment,
// and when it made nothing, by channel.
type hwRecord struct {
	worked time.Time
	failed map[string]time.Time
}

// hardwareFailed records that enc made nothing of a channel that has pictures.
func (p *Packager) hardwareFailed(enc Encoder, channel string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	record := p.hardware[enc]
	if record == nil {
		record = &hwRecord{failed: map[string]time.Time{}}
		p.hardware[enc] = record
	}
	now := time.Now()
	for other, at := range record.failed {
		switch {
		case now.Sub(at) > hwFailureMemory:
			delete(record.failed, other)
		case at.After(record.worked):
			// Together they are held against the encoder from now.
			record.failed[other] = now
		}
	}
	record.failed[channel] = now
}

// hardwareWorked records that enc made a segment.
func (p *Packager) hardwareWorked(enc Encoder) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if record := p.hardware[enc]; record != nil {
		record.worked = time.Now()
	}
}

// hardwareCleared takes back that enc failed on a channel: the CPU makes nothing
// of it either.
func (p *Packager) hardwareCleared(enc Encoder, channel string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if record := p.hardware[enc]; record != nil {
		delete(record.failed, channel)
	}
}

// passesOver reports whether a channel is to be encoded on the CPU though enc is
// there: enc failed on that channel lately, or on two others and has made nothing
// since. After one failure the fault may be the channel's, so the next channel
// finds out.
func (p *Packager) passesOver(enc Encoder, channel string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	record := p.hardware[enc]
	if record == nil {
		return false
	}
	against := 0
	for other, at := range record.failed {
		switch {
		case time.Since(at) > hwFailureMemory:
		case other == channel:
			return true
		case at.After(record.worked):
			against++
		}
	}
	return against >= 2
}

var _ livetv.Packager = (*Packager)(nil)

// NewPackager makes a packager. It starts nothing.
func NewPackager(cfg Config) *Packager {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return &Packager{cfg: cfg, renditions: map[*rendition]struct{}{}, hardware: map[Encoder]*hwRecord{}, epochs: map[servedOutput]servedEpoch{}}
}

// Start is livetv.Packager.Start. The rendition runs until Stop, until ctx
// ends, or until the packager is closed, whichever is first: ctx is the
// rendition's life, as a feed's context is the feed's, so the caller passes
// the ingest's context and not a request's. Start returns once the first
// epoch's directory exists; Ready says when it can be watched. A 4K picture on
// a server too small to convert it is livetv.ErrTooLargeToConvert.
func (p *Packager) Start(ctx context.Context, req livetv.PackageRequest) (livetv.Rendition, error) {
	if err := checkID("ingest", req.IngestID); err != nil {
		return nil, err
	}
	if req.Input == nil {
		return nil, fmt.Errorf("%w: a package request needs an input", livetv.ErrInvalid)
	}
	if req.Plan.VideoCodec != codecH264 && (req.Plan.VideoCodec != codecHEVC || !req.Plan.VideoCopy) {
		return nil, fmt.Errorf("%w: a rendition is H.264, or a copy of H.265", livetv.ErrInvalid)
	}
	if p.cfg.Scratch == nil || p.cfg.FFmpegPath == nil {
		return nil, livetv.ErrNotAvailable
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, livetv.ErrNotAvailable
	}
	// The rendition is whole (its context, its done channel) before Close
	// can see it, and every way out of here ends in finish, so a Close that
	// comes while the encoder is being resolved stops it like any other.
	r := newRendition(ctx, p, req)
	if last, ok := p.epochs[outputOf(req)]; ok && time.Since(last.at) < epochMemory {
		r.firstEpoch = last.n + 1
	}
	r.firstEpoch = max(r.firstEpoch, req.Plan.Output().EpochsAfter(req.AfterEpoch)+1)
	p.started++
	r.number = p.started
	p.renditions[r] = struct{}{}
	p.mu.Unlock()

	if !req.Plan.VideoCopy && p.cfg.Encoder != nil {
		encoder, release := p.cfg.Encoder(r.ctx)
		r.mu.Lock()
		r.encoder, r.releaseEncoder = encoder, release
		r.mu.Unlock()
		if encoder.hardware() && p.passesOver(encoder, req.Info.ChannelID) {
			// It failed lately: the CPU from the start, and the device back.
			r.software.Store(true)
			r.releaseEncoderOnce()
		}
	}
	if req.Plan.Light && !r.currentEncoder().hardware() && runtime.GOMAXPROCS(0) < lightProcessors {
		r.finish(livetv.ErrTooLargeToConvert)
		return nil, livetv.ErrTooLargeToConvert
	}
	if from := req.Plan.ToneMap; from != "" {
		if p.cfg.ToneMap != nil {
			r.toneMap = p.cfg.ToneMap(r.ctx, from)
		}
		if r.toneMap == "" {
			r.logger.WarnContext(r.ctx, "live HDR video is converted without tone mapping: this FFmpeg has no filter for it", "dynamic_range", from)
		}
	}
	if err := r.begin(); err != nil {
		return nil, err
	}
	return r, nil
}

func (p *Packager) forget(r *rendition) {
	served := r.Epoch()
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.renditions, r)
	now := time.Now()
	for id, e := range p.epochs {
		if now.Sub(e.at) > epochMemory {
			delete(p.epochs, id)
		}
	}
	if last := p.epochs[outputOf(r.req)]; served > 0 && served >= last.n {
		p.epochs[outputOf(r.req)] = servedEpoch{n: served, at: now}
	}
}

// crowded reports a conversion that began after r and has yet to show that it
// keeps up. If the server has no room for both, that one is to go.
func (p *Packager) crowded(r *rendition) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for other := range p.renditions {
		if other.number > r.number && !other.pace.copies && !other.pace.kept.Load() {
			return true
		}
	}
	return false
}

// makeRoom ends the newest conversion that began since r kept up, now that r is
// too slow: whoever was there first keeps their channel. It reports whether there
// was one, and r is then measured as at first. It does so once, until r has kept
// up again, for r can be slow for a reason of its own.
func (p *Packager) makeRoom(r *rendition) bool {
	since := r.pace.proved
	r.pace.proved = time.Time{}
	if since.IsZero() {
		return false
	}
	var newest *rendition
	p.mu.Lock()
	for other := range p.renditions {
		if !other.pace.copies && other.began.After(since) && (newest == nil || other.number > newest.number) {
			newest = other
		}
	}
	p.mu.Unlock()
	if newest == nil {
		return false
	}
	newest.logger.WarnContext(newest.ctx, "this server cannot convert so many live channels at once; ending the one that began last")
	newest.evict(livetv.ErrConversionMadeRoom)
	r.pace.fell = 0
	r.pace.again()
	return true
}

// Close stops every rendition and refuses new ones: the server is shutting
// down. Every rendition is stopped at once, so one whose process is slow to
// die does not hold up the others, and a closed packager starts no epoch
// again. It returns when every process has ended and its files are gone, or
// when ctx ends.
func (p *Packager) Close(ctx context.Context) error {
	p.mu.Lock()
	p.closed = true
	running := make([]*rendition, 0, len(p.renditions))
	for r := range p.renditions {
		running = append(running, r)
	}
	p.mu.Unlock()
	for _, r := range running {
		r.cancel(errStopRequested)
	}
	for _, r := range running {
		select {
		case <-r.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func newRenditionID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return "r" + hex.EncodeToString(b[:])
}

// Times of an epoch's life.
var (
	// firstSegmentTimeout is how long an epoch may run on flowing input
	// without finishing a segment, the first or any later one.
	firstSegmentTimeout = 20 * time.Second
	// cutEvery is the shortest a cutter makes a segment, in seconds.
	cutEvery = float64(copyCut)
	// pollInterval is how often a run is looked at, whether it makes something
	// and keeps up.
	pollInterval = 200 * time.Millisecond
	// playlistInterval is how often that is where FFmpeg makes the segments,
	// and its playlist is read for them: a small read, and the delay between a
	// segment and a viewer seeing it.
	playlistInterval = 50 * time.Millisecond
	// idleInput is how long the ring may send nothing before the stall
	// clock stops: an upstream being redialed is the feed's to time out.
	idleInput = 2 * time.Second
	// leavingGrace is how long a segment that left the playlist stays
	// fetchable, in target durations: a player may hold a playlist that
	// still lists it.
	leavingGrace = 3
	// restartWindow and restartBudget bound restarts of every kind: an
	// epoch that failed, and one that ended for a discontinuity, a program
	// change, a lap or a segment longer than its target. A stream that does
	// any of those over and over ends with ErrPackagerFailed instead of
	// spinning up FFmpeg for ever.
	restartWindow = 2 * time.Minute
	restartBudget = 8
	// restartBackoff is the wait before each restart, by how many restarts
	// are in the window: the first two are free, as a redial needs.
	restartBackoff = []time.Duration{0, 0, 250 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second}
	// killGrace is how long Stop waits for the process to end once killed.
	killGrace = 10 * time.Second
)
