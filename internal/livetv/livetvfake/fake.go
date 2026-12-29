// Package livetvfake holds an in-memory fake of every interface in
// internal/livetv, for the tests of what uses them. Each fake is the
// simplest thing that keeps the interface's documented rules, so a part can
// be tested without the others' implementations. None opens a
// connection, starts a process or touches a disk.
package livetvfake

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/tv"
)

var (
	_ livetv.Adapter       = (*Adapter)(nil)
	_ livetv.Discoverer    = (*Adapter)(nil)
	_ livetv.Feeder        = (*Feeder)(nil)
	_ livetv.Ring          = (*Ring)(nil)
	_ livetv.Owners        = (*Owners)(nil)
	_ livetv.Hub           = (*Hub)(nil)
	_ livetv.Planner       = Planner{}
	_ livetv.Packager      = (*Packager)(nil)
	_ livetv.Rendition     = (*Rendition)(nil)
	_ livetv.SessionStore  = (*SessionStore)(nil)
	_ livetv.Sessions      = (*Sessions)(nil)
	_ livetv.Access        = Access{}
	_ livetv.AccountLimits = AccountLimits{}
	_ livetv.Grants        = Grants{}
	_ livetv.FetchGuard    = (*Sessions)(nil)
	_ livetv.Delivery      = (*Delivery)(nil)
)

// Packets returns n transport stream packets, each starting on the sync
// byte and carrying tag.
func Packets(n int, tag byte) []byte {
	out := make([]byte, n*livetv.TSPacketBytes)
	for i := range n {
		out[i*livetv.TSPacketBytes] = 0x47
		out[i*livetv.TSPacketBytes+1] = tag
	}
	return out
}

// Adapter is a source that lists Channels and serves each locator's bytes
// from Streams. Open fails with OpenErr when set, and with a source limit
// once Busy streams are open and Capacity is not zero.
type Adapter struct {
	SourceKind tv.SourceKind
	Channels   []livetv.LineupChannel
	Capacity   int
	Streams    map[string][]byte
	Info       livetv.StreamInfo
	OpenErr    error
	// LineupErr, when set, is what reading the lineup answers.
	LineupErr error
	Tuners    []livetv.DiscoveredTuner

	mu    sync.Mutex
	Opens int
	open  int
}

func (a *Adapter) Kind() tv.SourceKind { return a.SourceKind }

func (a *Adapter) Lineup(context.Context, livetv.SourceRef, livetv.SourceConfig) (livetv.Lineup, error) {
	if a.LineupErr != nil {
		return livetv.Lineup{}, a.LineupErr
	}
	return livetv.Lineup{Channels: slices.Clone(a.Channels), Capacity: a.Capacity}, nil
}

func (a *Adapter) Test(ctx context.Context, ref livetv.SourceRef, config livetv.SourceConfig) (livetv.TestResult, error) {
	lineup, _ := a.Lineup(ctx, ref, config)
	if len(lineup.Channels) == 0 {
		return livetv.TestResult{Failure: livetv.FailureNoChannels}, nil
	}
	return livetv.TestResult{OK: true, Channels: len(lineup.Channels), Capacity: lineup.Capacity}, nil
}

func (a *Adapter) Open(_ context.Context, _ livetv.SourceRef, _ livetv.SourceConfig, locator livetv.Secret) (livetv.Stream, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.Opens++
	if a.OpenErr != nil {
		return nil, a.OpenErr
	}
	if a.Capacity > 0 && a.open >= a.Capacity {
		return nil, &livetv.LimitError{Scope: livetv.LimitSource}
	}
	data, ok := a.Streams[locator.Reveal()]
	if !ok {
		return nil, livetv.ErrUpstreamUnavailable
	}
	a.open++
	return &stream{Reader: bytes.NewReader(data), info: a.Info, closed: func() { a.mu.Lock(); a.open--; a.mu.Unlock() }}, nil
}

func (a *Adapter) Forget(livetv.SourceRef) {}

func (a *Adapter) Discover(context.Context) ([]livetv.DiscoveredTuner, error) {
	return slices.Clone(a.Tuners), nil
}

type stream struct {
	*bytes.Reader
	info   livetv.StreamInfo
	once   sync.Once
	closed func()
}

func (s *stream) Info() livetv.StreamInfo { return s.info }
func (s *stream) Close() error            { s.once.Do(s.closed); return nil }

// Feeder writes Blocks once, reports ready, and then waits for its context;
// with Err it reports ended and returns Err instead.
type Feeder struct {
	Blocks []byte
	Info   livetv.StreamInfo
	Err    error

	mu    sync.Mutex
	Feeds []livetv.FeedTarget
}

func (f *Feeder) Feed(ctx context.Context, target livetv.FeedTarget, w livetv.BlockWriter, notify func(livetv.FeedState, livetv.StreamInfo)) error {
	f.mu.Lock()
	f.Feeds = append(f.Feeds, target)
	f.mu.Unlock()
	notify(livetv.FeedStarting, livetv.StreamInfo{})
	if f.Err != nil {
		notify(livetv.FeedEnded, livetv.StreamInfo{})
		return f.Err
	}
	if err := w.WriteBlocks(f.Blocks); err != nil {
		return err
	}
	notify(livetv.FeedReady, f.Info)
	<-ctx.Done()
	notify(livetv.FeedEnded, f.Info)
	return nil
}

// Ring keeps every block written, so a reader never laps: it tests readers
// and writers, not the ring's bound.
type Ring struct {
	mu     sync.Mutex
	blocks [][]byte
	closed bool
	wake   chan struct{}
}

func NewRing() *Ring { return &Ring{wake: make(chan struct{})} }

func (r *Ring) WriteBlocks(p []byte) error {
	if len(p)%livetv.TSPacketBytes != 0 {
		return fmt.Errorf("%w: a block is %d bytes, not whole packets", livetv.ErrInvalid, len(p))
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return io.ErrClosedPipe
	}
	r.blocks = append(r.blocks, bytes.Clone(p))
	close(r.wake)
	r.wake = make(chan struct{})
	return nil
}

func (r *Ring) Reader() livetv.RingReader { return &ringReader{ring: r} }

func (r *Ring) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.closed {
		r.closed = true
		close(r.wake)
	}
}

type ringReader struct {
	ring *Ring
	next int
}

func (r *ringReader) Next(ctx context.Context) ([]byte, error) {
	for {
		r.ring.mu.Lock()
		if r.next < len(r.ring.blocks) {
			block := r.ring.blocks[r.next]
			r.next++
			r.ring.mu.Unlock()
			return block, nil
		}
		closed, wake := r.ring.closed, r.ring.wake
		r.ring.mu.Unlock()
		if closed {
			return nil, io.EOF
		}
		select {
		case <-wake:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (r *ringReader) Close() {}

// Owners is the single-server Owners: this process owns every claim, and
// the limits are counted in memory.
type Owners struct {
	ID string

	mu     sync.Mutex
	claims map[string]claim
}

type claim struct {
	ingestID   string
	limits     livetv.ClaimLimits
	transcodes bool
}

func NewOwners() *Owners { return &Owners{ID: "owner-1", claims: map[string]claim{}} }

func (o *Owners) OwnerID() string { return o.ID }

func (o *Owners) Claim(_ context.Context, channelID, ingestID string, limits livetv.ClaimLimits) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, held := o.claims[channelID]; held {
		return livetv.ErrOwnerUnreachable
	}
	source := 0
	for _, held := range o.claims {
		if held.limits.SourceID == limits.SourceID {
			source++
		}
	}
	if limits.SourceLimit > 0 && source >= limits.SourceLimit {
		return &livetv.LimitError{Scope: livetv.LimitSource}
	}
	o.claims[channelID] = claim{ingestID: ingestID, limits: limits}
	return nil
}

// ClaimTranscode takes one of limit transcode slots for a claim, once.
func (o *Owners) ClaimTranscode(_ context.Context, channelID, ingestID string, limit int) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	held, ok := o.claims[channelID]
	if !ok || held.ingestID != ingestID {
		return livetv.ErrIngestEnded
	}
	if held.transcodes {
		return nil
	}
	taken := 0
	for _, other := range o.claims {
		if other.transcodes {
			taken++
		}
	}
	if taken >= limit {
		return &livetv.LimitError{Scope: livetv.LimitConversions}
	}
	held.transcodes = true
	o.claims[channelID] = held
	return nil
}

func (o *Owners) Release(_ context.Context, channelID, ingestID string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.claims[channelID].ingestID == ingestID {
		delete(o.claims, channelID)
	}
	return nil
}

// Hub shares an ingest per channel under SourceLimit (per source) and
// ServerLimit, with no feed and no grace period: an ingest ends when its
// last session leaves. It keeps Hub.Join's order, the release-first switch
// included, so a session service can be tested against the limits.
type Hub struct {
	SourceLimit, ServerLimit int
	// Transcodes lists the channels whose stream must be transcoded, and
	// TranscodeLimit is the server's limit of those at once.
	Transcodes     map[string]bool
	TranscodeLimit int
	// Tuners lists the sources that are tuners: a switch within one opens
	// the new channel first while a tuner is free. Every other source is a
	// playlist source.
	Tuners map[string]bool
	// JoinErr fails every join that would start an ingest.
	JoinErr error
	Owners  *Owners

	mu       sync.Mutex
	next     int
	ingests  map[string]*ingest // by channel id
	sessions map[string]string  // session id -> channel id
	// Ended lists the sessions the hub ended by a channel switch.
	Ended []string
}

type ingest struct {
	id, sourceID string
	sessions     map[string]bool
	rendition    *Rendition
}

func NewHub(sourceLimit, serverLimit int) *Hub {
	return &Hub{SourceLimit: sourceLimit, ServerLimit: serverLimit, Owners: NewOwners(),
		ingests: map[string]*ingest{}, sessions: map[string]string{}}
}

func (h *Hub) Join(ctx context.Context, req livetv.JoinRequest) (livetv.Attachment, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := livetv.Attachment{State: livetv.IngestReady}
	running, shared := h.ingests[req.ChannelID]
	if !shared {
		var err error
		if running, err = h.start(ctx, req, &out); err != nil {
			return livetv.Attachment{}, err
		}
	}
	running.sessions[req.SessionID] = true
	h.sessions[req.SessionID] = req.ChannelID
	out.IngestID, out.RenditionID, out.Shared = running.id, running.rendition.ID(), shared
	return out, nil
}

// start claims the channel and opens its ingest, releasing the replaced
// session's first on a switch within one playlist source, or when the
// claim needs its slot. The caller holds h.mu.
func (h *Hub) start(ctx context.Context, req livetv.JoinRequest, out *livetv.Attachment) (*ingest, error) {
	if old := h.ingests[h.sessions[req.ReplaceSessionID]]; old != nil && old.sourceID == req.SourceID && !h.Tuners[req.SourceID] &&
		h.onlyViewer(req.ReplaceSessionID) {
		// A switch within one playlist source releases first, whatever the
		// limit (livetv.Hub), before anything of the new channel can fail.
		h.leave(ctx, req.ReplaceSessionID)
		h.Ended = append(h.Ended, req.ReplaceSessionID)
		out.ReleasedFirst = true
	}
	if h.JoinErr != nil {
		return nil, h.JoinErr
	}
	h.next++
	id := fmt.Sprintf("ingest-%d", h.next)
	claim := func() error {
		if h.ServerLimit > 0 && len(h.ingests) >= h.ServerLimit {
			return &livetv.LimitError{Scope: livetv.LimitServer}
		}
		return h.Owners.Claim(ctx, req.ChannelID, id, livetv.ClaimLimits{SourceID: req.SourceID, SourceLimit: h.SourceLimit})
	}
	err := claim()
	if _, full := errors.AsType[*livetv.LimitError](err); full && !out.ReleasedFirst && h.onlyViewer(req.ReplaceSessionID) {
		// Release first: the replaced session's ingest goes, then the
		// claim is made again. There is no way back from here.
		h.leave(ctx, req.ReplaceSessionID)
		h.Ended = append(h.Ended, req.ReplaceSessionID)
		out.ReleasedFirst = true
		err = claim()
	}
	if err != nil {
		return nil, err
	}
	running := &ingest{id: id, sourceID: req.SourceID, sessions: map[string]bool{}, rendition: NewRendition("r1")}
	if h.Transcodes[req.ChannelID] {
		// Known only now, after the claim: the plan needs the stream.
		if err := h.Owners.ClaimTranscode(ctx, req.ChannelID, id, h.TranscodeLimit); err != nil {
			_ = h.Owners.Release(ctx, req.ChannelID, id)
			return nil, err
		}
		running.rendition.plan = livetv.RenditionPlan{VideoCodec: codecH264, AudioCodec: codecAAC, AudioChannels: 2}
		out.StartedTranscode = true
	}
	h.ingests[req.ChannelID] = running
	return running, nil
}

// onlyViewer reports that sessionID is the one session of its ingest.
func (h *Hub) onlyViewer(sessionID string) bool {
	running := h.ingests[h.sessions[sessionID]]
	return sessionID != "" && running != nil && len(running.sessions) == 1
}

func (h *Hub) leave(ctx context.Context, sessionID string) {
	channelID, ok := h.sessions[sessionID]
	if !ok {
		return
	}
	delete(h.sessions, sessionID)
	running := h.ingests[channelID]
	delete(running.sessions, sessionID)
	if len(running.sessions) == 0 {
		delete(h.ingests, channelID)
		_ = h.Owners.Release(ctx, channelID, running.id)
	}
}

func (h *Hub) Leave(ctx context.Context, sessionID string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.leave(ctx, sessionID)
	return nil
}

func (h *Hub) Attached() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := slices.Collect(maps.Keys(h.sessions))
	slices.Sort(out)
	return out
}

// Abandon is Leave: the fake has no grace period.
func (h *Hub) Abandon(ctx context.Context, sessionID string) error { return h.Leave(ctx, sessionID) }

// EndIngestOf ends the ingest a session is on, for everybody on it.
func (h *Hub) EndIngestOf(ctx context.Context, sessionID string, _ livetv.EndReason) error {
	h.mu.Lock()
	channelID := h.sessions[sessionID]
	h.mu.Unlock()
	return h.EndChannel(ctx, channelID)
}

// PassCharge does nothing: the fake charges nobody.
func (h *Hub) PassCharge(context.Context, string) {}

func (h *Hub) IsAttached(sessionID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.sessions[sessionID]
	return ok
}

// EndReason is empty: a session the fake ends is only listed in Ended.
func (h *Hub) EndReason(string) livetv.EndReason { return "" }

// SessionReader has no stream to read here: every session has a rendition.
func (h *Hub) SessionReader(context.Context, string, livetv.StartDelay, time.Duration) (livetv.RingReader, error) {
	return nil, livetv.ErrInvalid
}

func (h *Hub) SessionRendition(sessionID string) (livetv.Rendition, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if running := h.ingests[h.sessions[sessionID]]; running != nil {
		return running.rendition, nil
	}
	return nil, livetv.ErrIngestEnded
}

func (h *Hub) SessionState(sessionID string) (livetv.IngestState, bool) {
	return livetv.IngestReady, h.IsAttached(sessionID)
}

// SessionOutput is the common one: the fake packages no other.
func (h *Hub) SessionOutput(string) (livetv.Output, string) { return livetv.OutputCommon, "" }

// The fake reports nothing of what it plays.

func (h *Hub) SessionReport(string) (livetv.PlaybackReport, bool) {
	return livetv.PlaybackReport{}, false
}

func (h *Hub) IngestReport(string) (livetv.PlaybackReport, bool) {
	return livetv.PlaybackReport{}, false
}
func (h *Hub) OutputReports(string) []livetv.PlaybackReport { return nil }

func (h *Hub) Rendition(ingestID string) (livetv.Rendition, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, running := range h.ingests {
		if running.id == ingestID {
			return running.rendition, nil
		}
	}
	return nil, livetv.ErrIngestEnded
}

func (h *Hub) Ingests() []livetv.IngestStatus {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []livetv.IngestStatus
	for channelID, running := range h.ingests {
		out = append(out, livetv.IngestStatus{IngestID: running.id, ChannelID: channelID, SourceID: running.sourceID,
			State: livetv.IngestReady, Viewers: len(running.sessions), Transcoding: h.Transcodes[channelID], OwnerID: h.Owners.OwnerID()})
	}
	slices.SortFunc(out, func(a, b livetv.IngestStatus) int { return strings.Compare(a.IngestID, b.IngestID) })
	return out
}

func (h *Hub) EndChannel(ctx context.Context, channelID string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if running, ok := h.ingests[channelID]; ok {
		for sessionID := range maps.Clone(running.sessions) {
			h.leave(ctx, sessionID)
			h.Ended = append(h.Ended, sessionID)
		}
	}
	return nil
}

// StopIngest is livetv.Hub.StopIngest: the ingest ends at once and its
// sessions are listed in Ended.
func (h *Hub) StopIngest(ctx context.Context, ingestID string) (livetv.IngestStatus, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for channelID, running := range h.ingests {
		if running.id != ingestID {
			continue
		}
		status := livetv.IngestStatus{IngestID: running.id, ChannelID: channelID, SourceID: running.sourceID,
			State: livetv.IngestReady, Viewers: len(running.sessions), Transcoding: h.Transcodes[channelID], OwnerID: h.Owners.OwnerID()}
		for sessionID := range maps.Clone(running.sessions) {
			h.leave(ctx, sessionID)
			h.Ended = append(h.Ended, sessionID)
		}
		return status, nil
	}
	return livetv.IngestStatus{}, livetv.ErrNotFound
}

// Resting is livetv.Hub.Resting: the fake's channels never rest.
func (h *Hub) Standings(context.Context) livetv.Standings { return livetv.Standings{} }

func (h *Hub) Resting(context.Context) []livetv.RestingChannel { return nil }

func (h *Hub) Close(ctx context.Context) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	for sessionID := range maps.Clone(h.sessions) {
		h.leave(ctx, sessionID)
	}
	return nil
}

const (
	codecH264 = "h264"
	codecAAC  = "aac"
)

// Planner keeps the rule every plan follows: progressive H.264 is passed
// through, other video it accepts is transcoded, and audio is always made AAC-LC
// stereo. H.265 has a copy too.
type Planner struct{}

func (Planner) Plan(info livetv.StreamInfo) (livetv.RenditionPlan, error) {
	plan := livetv.RenditionPlan{VideoCodec: codecH264, AudioCodec: codecAAC, AudioChannels: 2}
	switch {
	case info.VideoCodec == codecH264 && !info.Interlaced && info.BitDepth == 8 && info.Chroma == livetv.Chroma420:
		plan.VideoCopy = true
	case info.VideoCodec == codecH264, info.VideoCodec == "mpeg2video", info.VideoCodec == livetv.VideoHEVC:
		plan.Deinterlace, plan.ToneMap = info.Interlaced, info.DynamicRange
	default:
		return livetv.RenditionPlan{}, livetv.ErrUnsupportedSource
	}
	return plan, nil
}

// PlanHEVC is the copy of any H.265 stream, in its size.
func (Planner) PlanHEVC(info livetv.StreamInfo) (livetv.RenditionPlan, bool) {
	if info.VideoCodec != livetv.VideoHEVC {
		return livetv.RenditionPlan{}, false
	}
	return livetv.RenditionPlan{VideoCodec: livetv.VideoHEVC, VideoCopy: true, Width: info.Width, Height: info.Height,
		AudioCodec: codecAAC, AudioChannels: 2}, true
}

// CopyUnsafeReason is empty: every copy the fake plans is safe.
func (Planner) CopyUnsafeReason(livetv.StreamInfo) string { return "" }

// TooSlow has nothing smaller to offer.
func (Planner) TooSlow(livetv.StreamInfo, livetv.RenditionPlan) bool { return false }

// Packager starts a Rendition without a process.
type Packager struct {
	mu      sync.Mutex
	Started []livetv.PackageRequest
}

func (p *Packager) Start(_ context.Context, req livetv.PackageRequest) (livetv.Rendition, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.Started = append(p.Started, req)
	r := NewRendition(fmt.Sprintf("r%d", len(p.Started)))
	r.plan = req.Plan
	return r, nil
}

// Rendition is ready at once, in epoch 1, with Segments segments of four
// bytes each. Restart retires the epoch and starts the next. Start is how far
// from its end the playlist says to begin.
type Rendition struct {
	id       string
	plan     livetv.RenditionPlan
	Segments int
	// MP4 names the segments as those of an H.265 copy, and gives them the
	// init file init_000001.mp4. Each has its sound beside it.
	MP4   bool
	Start time.Duration

	mu    sync.Mutex
	epoch int64
	ready chan struct{}
	done  chan struct{}
	err   error
}

func NewRendition(id string) *Rendition {
	r := &Rendition{id: id, Segments: 8, epoch: 1, ready: make(chan struct{}), done: make(chan struct{})}
	close(r.ready)
	return r
}

func (r *Rendition) ID() string                 { return r.id }
func (r *Rendition) Plan() livetv.RenditionPlan { return r.plan }
func (r *Rendition) Inventory() livetv.Inventory {
	return livetv.Inventory{Captions: []string{"CC1"}}
}
func (r *Rendition) Ready() <-chan struct{} { return r.ready }
func (r *Rendition) Done() <-chan struct{}  { return r.done }
func (r *Rendition) Err() error             { return r.err }

// RepeatingClip is false: the fake's clock never jumps.
func (r *Rendition) RepeatingClip() bool { return false }

func (r *Rendition) Epoch() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.epoch
}

// Restart starts a new epoch, as a packager restart does.
func (r *Rendition) Restart() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.epoch++
}

func (r *Rendition) Master() []byte {
	sound := ""
	if r.MP4 {
		sound = `#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="sound",URI="` + livetv.SoundPath(r.Epoch()) + "\"\n"
	}
	return []byte("#EXTM3U\n" + sound + "#EXT-X-STREAM-INF:BANDWIDTH=8000000\n" + livetv.MediaPath(r.Epoch()) + "\n")
}

const initFile = "init_000001.mp4"

func (r *Rendition) segmentName(n int) string {
	if r.MP4 {
		return fmt.Sprintf("seg_%06d.m4s", n)
	}
	return fmt.Sprintf("seg_%06d.ts", n)
}

func (r *Rendition) Playlist(_ context.Context, epoch int64, window time.Duration) (livetv.Playlist, error) {
	if epoch != r.Epoch() {
		return livetv.Playlist{}, livetv.ErrEpochRetired
	}
	count := livetv.LiveEdgeSegments
	if window > 0 {
		count = int(window / (livetv.SegmentSeconds * time.Second))
	}
	count = min(count, r.Segments)
	var b strings.Builder
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:%d\n", livetv.SegmentSeconds, r.Segments-count+1)
	if r.Start > 0 {
		fmt.Fprintf(&b, "#EXT-X-START:TIME-OFFSET=-%.1f\n", r.Start.Seconds())
	}
	for n := r.Segments - count + 1; n <= r.Segments; n++ {
		fmt.Fprintf(&b, "#EXTINF:%d.0,\n%s\n", livetv.SegmentSeconds, r.segmentName(n))
	}
	return livetv.Playlist{Body: []byte(b.String()), StartOffset: r.Start}, nil
}

type segmentBody struct{ *bytes.Reader }

func (segmentBody) Close() error { return nil }

func (r *Rendition) OpenSegment(_ context.Context, epoch int64, name string) (livetv.Segment, error) {
	if epoch != r.Epoch() {
		return livetv.Segment{}, livetv.ErrEpochRetired
	}
	picture, sound := livetv.SoundOf(name)
	if sound && !r.MP4 {
		return livetv.Segment{}, livetv.ErrNotFound
	}
	known := r.MP4 && picture == initFile
	for n := 1; n <= r.Segments; n++ {
		known = known || picture == r.segmentName(n)
	}
	if known {
		return livetv.Segment{ReadSeekCloser: segmentBody{bytes.NewReader([]byte("data"))}, Size: 4, ContentType: livetv.SegmentContentType(name)}, nil
	}
	return livetv.Segment{}, livetv.ErrNotFound
}

func (r *Rendition) Stop(context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	select {
	case <-r.done:
	default:
		close(r.done)
	}
	return nil
}
