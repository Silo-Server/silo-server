package jellycompat

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Silo-Server/silo-server/internal/playback"
)

type compatMasterStart struct {
	done     chan struct{}
	upstream atomic.Pointer[string] // known only after admission on a fresh play
	canceled bool                   // read only after done closes
}

// Serialize the first admission as well as the encoder start. The second
// reader may arrive after StartSession counts this play against a stream
// limit but before the store records its upstream ID.
func (h *PlaybackHandler) prepareCompatMaster(ctx context.Context, viewer *Session, play *PlaybackSession, source PlaybackMediaSource) (*PlaybackSession, func(), error) {
	ready := func() {}
	bound := upstreamReusable(play, source, "transcode")
	if bound && play.TranscodeStarted && play.RoutingAssignment != nil {
		current, err := h.ensureBoundUpstreamPlayback(ctx, viewer, play.ID, source, "transcode")
		return current, ready, err
	}

	// Different files and audio tracks can start independently.
	key := struct {
		playID, variant string
		file, audio     int
	}{play.ID, play.NegotiationVariant, source.FileID, compatAudioTrackIndexOrDefault(source)}
	start := &compatMasterStart{done: make(chan struct{})}
	var timeout <-chan time.Time
	for {
		if upstreamReusable(play, source, "transcode") {
			start.upstream.Store(new(play.UpstreamSessionID))
		}
		value, loaded := h.compatMasterStarts.LoadOrStore(key, start)
		if !loaded {
			break
		}
		pending, ok := value.(*compatMasterStart)
		if !ok {
			return nil, ready, playback.ErrManifestNotReady
		}
		if id := pending.upstream.Load(); id != nil && play.UpstreamSessionID != "" && *id != play.UpstreamSessionID {
			// A late reader must not evict the newer upstream's owner.
			current, ok := h.playbackStore.Get(play.ID)
			if !ok || current.CompatToken != viewer.Token || current.UpstreamSessionID != play.UpstreamSessionID {
				return nil, ready, playback.ErrManifestNotReady
			}
			if h.compatMasterStarts.CompareAndSwap(key, pending, start) {
				break
			}
			continue
		}
		if timeout == nil {
			timeout = time.After(compatManifestStartupTimeout)
		}
		play = h.waitForCompatMaster(ctx, pending, timeout, viewer, play, source)
		if play == nil {
			return nil, ready, playback.ErrManifestNotReady
		}
		if play.TranscodeStarted {
			return play, ready, nil
		}
		// The first reader canceled. Compete for its abandoned start.
	}

	current, release, err := h.admitCompatMaster(ctx, viewer, play, source, start)
	finish := sync.OnceFunc(func() {
		if release != nil {
			release()
		}
		h.compatMasterStarts.CompareAndDelete(key, start)
		start.canceled = ctx.Err() != nil
		close(start.done)
	})
	if err != nil {
		finish()
		return nil, ready, err
	}
	return current, finish, nil
}

func (h *PlaybackHandler) admitCompatMaster(ctx context.Context, viewer *Session, play *PlaybackSession, source PlaybackMediaSource, start *compatMasterStart) (*PlaybackSession, func(), error) {
	var release func()
	bound := upstreamReusable(play, source, string(playback.PlayTranscode))
	switching := play.UpstreamSessionID != "" && !bound
	// Claim a fresh negotiation before admission, or an existing upstream
	// before reconstruction. A waiting API reuses the admitted session.
	store, ok := h.playbackStore.(*DurableCompatPlaybackStore)
	durable := ok && store.pool != nil && h.NodePlanner != nil
	var err error
	if durable && !switching && !play.TranscodeStarted {
		play, release, err = store.claimMaster(ctx, play, source)
		if err != nil {
			return nil, nil, playback.ErrManifestNotReady
		}
		if play.MasterClaim != nil {
			ctx = context.WithValue(ctx, masterClaimKey{}, play.MasterClaim.ID)
		}
	}
	current, err := h.ensureUpstream(ctx, viewer, play.ID, source, "transcode", switching)
	if err != nil {
		return nil, release, err
	}
	// A waiting reader can inherit the admission on cancellation.
	start.upstream.Store(new(current.UpstreamSessionID))
	if ctx.Err() != nil {
		return nil, release, playback.ErrManifestNotReady
	}
	if durable && switching && !current.TranscodeStarted {
		current, release, err = store.claimMaster(ctx, current, source)
		if err != nil {
			return nil, nil, playback.ErrManifestNotReady
		}
	}
	return current, release, nil
}

// An audio switch, a new negotiation or a stop can overtake the wait.
func (h *PlaybackHandler) waitForCompatMaster(ctx context.Context, start *compatMasterStart, timeout <-chan time.Time, viewer *Session, play *PlaybackSession, source PlaybackMediaSource) *PlaybackSession {
	select {
	case <-ctx.Done():
		return nil
	case <-timeout:
		return nil
	case <-start.done:
	}
	expected := play.UpstreamSessionID
	if id := start.upstream.Load(); id != nil {
		expected = *id
	}
	current, ok := h.playbackStore.Get(play.ID)
	if !ok || ctx.Err() != nil || current.CompatToken != viewer.Token ||
		current.UpstreamSessionID != expected ||
		upstreamReusable(play, source, "transcode") && play.UpstreamSessionID != current.UpstreamSessionID ||
		current.InitialSeekSeconds != play.InitialSeekSeconds || current.NegotiationVariant != play.NegotiationVariant {
		return nil
	}
	selected := findMediaSource(current, source.ID)
	if selected == nil {
		return nil
	}
	if !current.TranscodeStarted && current.Recipe == nil && start.canceled && reflect.DeepEqual(*selected, source) {
		return current
	}
	if !upstreamReusable(current, source, "transcode") || !current.TranscodeStarted ||
		!compatRecipeMatchesSource(current.Recipe, source) ||
		current.Recipe.SessionID != current.UpstreamSessionID ||
		current.Recipe.UserID != viewer.StreamAppUserID || current.Recipe.ProfileID != viewer.ProfileID {
		return nil
	}
	if selected.TargetBitrateKbps != source.TargetBitrateKbps ||
		!compatRecipeMatchesSource(current.Recipe, *selected) {
		return nil
	}
	return current
}

type masterClaimKey struct{}

// Only an unpublished master needs coordination across API servers. A
// crashed process leaves an expiring claim in the existing JSON document.
// No database connection is held while the worker starts.
type compatMasterClaim struct {
	ID    string
	Until time.Time
}

const compatMasterLease = time.Minute

var errMasterClaimed = errors.New("another API server is starting this transcode")
var errMasterPublished = errors.New("another API server published this transcode")

func (d *DurableCompatPlaybackStore) claimMaster(ctx context.Context, play *PlaybackSession, source PlaybackMediaSource) (*PlaybackSession, func(), error) {
	ctx, cancel := context.WithTimeout(ctx, compatManifestStartupTimeout)
	defer cancel()
	id := uuidNewString()
	for delay := 20 * time.Millisecond; ; delay = min(delay*2, 250*time.Millisecond) {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		var now time.Time
		err := d.update(ctx, play.ID, func(p *PlaybackSession) error {
			// A fresh negotiation has no upstream. Let the caller wait
			// for its first attachment, never for a different binding.
			if p.Terminal || play.UpstreamSessionID != "" && p.UpstreamSessionID != play.UpstreamSessionID || p.CompatToken != play.CompatToken ||
				p.InitialSeekSeconds != play.InitialSeekSeconds || p.NegotiationVariant != play.NegotiationVariant ||
				p.UpstreamSessionID != "" && !upstreamReusable(p, source, string(playback.PlayTranscode)) {
				return errUpstreamReplaced
			}
			selected := findMediaSource(p, source.ID)
			if selected == nil || selected.FileID != source.FileID || !compatOptionalIntEqual(selected.SelectedAudioStreamIndex, source.SelectedAudioStreamIndex) ||
				selected.TargetBitrateKbps != source.TargetBitrateKbps {
				return errUpstreamReplaced
			}
			if p.TranscodeStarted {
				if p.UpstreamSessionID == "" {
					return errUpstreamReplaced
				}
				return errMasterPublished
			}
			if p.MasterClaim != nil && p.MasterClaim.Until.After(now) {
				return errMasterClaimed
			}
			p.MasterClaim = &compatMasterClaim{ID: id, Until: now.Add(compatMasterLease)}
			return nil
		}, true, &now)
		if errors.Is(err, errMasterClaimed) {
			select {
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			case <-time.After(delay):
				continue
			}
		}
		p, ok := d.mem.Get(play.ID)
		if !ok {
			return nil, nil, ErrSessionNotFound
		}
		if errors.Is(err, errMasterPublished) {
			return p, nil, nil
		}
		if err != nil {
			return nil, nil, err
		}
		return p, d.keepMasterClaim(play.ID, id), nil
	}
}

// Only a launch that has never served a route can be discarded on a
// playlist error. Clear its recipe and claim the retry in one transaction.
func (h *PlaybackHandler) claimFailedMaster(ctx context.Context, play *PlaybackSession, worker *compatWorkerRoute) (func(), error) {
	if play.RoutingAssignment != nil {
		return nil, errUpstreamReplaced
	}
	store, ok := h.playbackStore.(*DurableCompatPlaybackStore)
	durable := ok && store.pool != nil
	var now time.Time
	id := uuidNewString()
	unpublish := func(p *PlaybackSession) error {
		if p.RoutingAssignment != nil || !worker.matches(p, play) {
			return errUpstreamReplaced
		}
		p.TranscodeStarted, p.Recipe = false, nil
		if durable {
			p.MasterClaim = &compatMasterClaim{ID: id, Until: now.Add(compatMasterLease)}
		}
		return nil
	}
	release := func() {}
	if durable {
		if err := store.update(ctx, play.ID, unpublish, true, &now); err != nil {
			return nil, err
		}
		release = store.keepMasterClaim(play.ID, id)
		play.MasterClaim = &compatMasterClaim{ID: id}
	} else if err := h.playbackStore.Update(play.ID, unpublish); err != nil {
		return nil, err
	}
	play.TranscodeStarted, play.Recipe = false, nil
	return release, nil
}

// A slow capability probe or encoder fallback can outlive one lease.
// Renew while the owner is active. A successful recipe write clears the claim.
func (d *DurableCompatPlaybackStore) keepMasterClaim(playID, id string) func() {
	done := make(chan struct{})
	update := func(release bool) error {
		var now time.Time
		return d.update(context.Background(), playID, func(p *PlaybackSession) error {
			if p.Terminal || p.MasterClaim == nil || p.MasterClaim.ID != id {
				return errUpstreamReplaced
			}
			if release {
				p.MasterClaim = nil
			} else {
				p.MasterClaim = &compatMasterClaim{ID: id, Until: now.Add(compatMasterLease)}
			}
			return nil
		}, true, &now)
	}
	go func() {
		tick := time.NewTicker(compatMasterLease / 3)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-tick.C:
				if errors.Is(update(false), errUpstreamReplaced) {
					return
				}
			}
		}
	}()
	return func() {
		close(done)
		if p, ok := d.mem.Get(playID); ok && p.MasterClaim != nil && p.MasterClaim.ID == id {
			_ = update(true)
		}
	}
}

// Cache-only success after another server removed this play would let a
// late worker response resurrect a stopped route. Publish only a live row.
func (h *PlaybackHandler) publishMaster(playID string, fn func(*PlaybackSession) error) error {
	if d, ok := h.playbackStore.(*DurableCompatPlaybackStore); ok && d.pool != nil {
		return d.update(context.Background(), playID, fn, true, nil)
	}
	return h.playbackStore.Update(playID, fn)
}

// The native copy on a waiting replica was reconstructed before the first
// recipe existed. Adopt only the validated winner, without starting a job.
func (h *PlaybackHandler) adoptMaster(play *PlaybackSession, source PlaybackMediaSource, upstream *playback.Session) bool {
	if play.Recipe == nil || !play.TranscodeStarted || play.Recipe.TranscodeNodeURL == "" ||
		upstream.TranscodeNodeURL != "" || h.tm.GetTranscodeSession(upstream.ID) != nil {
		return true
	}
	candidate := *upstream
	candidate.TranscodeNodeURL = play.Recipe.TranscodeNodeURL
	if !publishedCompatWorker(play, &candidate, source) ||
		h.sessionMgr.SetTranscodeNodeURL(upstream.ID, candidate.TranscodeNodeURL) != nil {
		return false
	}
	upstream.TranscodeNodeURL = candidate.TranscodeNodeURL
	return true
}
