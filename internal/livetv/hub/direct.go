package hub

import (
	"context"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/internal/mpegts"
)

// directBehind is how far back a direct player begins: what it has in hand from its
// first picture on.
const directBehind = 8 * time.Second

// fitsDirect reports whether a viewer is given the stream as it came. One
// that has changed since its source was dialed is packaged for everyone, until it
// is dialed again: the packager reads what it has become.
func fitsDirect(in *ingest, v *viewer) bool {
	_, ok := directRing(in, v)
	return ok
}

// directRing is the ring a viewer is given the stream from as it came.
func directRing(in *ingest, v *viewer) (*Ring, bool) {
	ring, ok := in.ring.(*Ring)
	return ring, ok && v.caps.TakesDirect(in.latest) && ring.fits(v.caps.Direct.Interlaced)
}

// allTakeDirect reports that everyone who waits for the stream is given it as it
// came: a packager would want to know more of its audio.
func (h *Hub) allTakeDirect(in *ingest, info livetv.StreamInfo) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, v := range in.viewers {
		if !v.caps.TakesDirect(info) {
			return false
		}
	}
	return len(in.viewers) > 0
}

// parting is what is kept of a viewer who leaves.
func (v *viewer) parting(id string, in *ingest, started bool) parting {
	left := parting{id: id, in: in, on: v.on, direct: v.direct, reading: v.reading, started: started}
	if v.direct {
		left.given = *v.given.Load()
	}
	return left
}

// SessionReader is livetv.Hub.SessionReader.
func (h *Hub) SessionReader(ctx context.Context, sessionID string, delay livetv.StartDelay, most time.Duration) (livetv.RingReader, error) {
	h.mu.Lock()
	in := h.sessions[sessionID]
	h.mu.Unlock()
	if in != nil {
		h.recallGaps(ctx, in.channelID)
	}
	h.mu.Lock()
	in = h.sessions[sessionID]
	if in == nil || in.ended {
		h.mu.Unlock()
		return nil, livetv.ErrIngestEnded
	}
	v := in.viewers[sessionID]
	if !v.direct {
		h.mu.Unlock()
		return nil, livetv.ErrInvalid
	}
	if ring, ok := directRing(in, v); ok {
		defer h.mu.Unlock()
		// Whatever the player asked for before, it reads this one now.
		v.stopReading()
		// The probe and the first map in the ring can already differ. A reader that
		// waits over a redial goes by what that one found.
		accepts := func(p mpegts.Program, picture pictureFormat) bool {
			latest := in.found.Load()
			fits := p.Video.Codec == latest.VideoCodec && p.Audio.Codec == latest.AudioCodec && !p.Others && !p.Encrypted && picture.is(*latest)
			if fits {
				v.given.Store(latest)
			}
			return fits
		}
		v.reading = ring.DirectReader(min(h.behindLocked(in, delay), most), most, v.caps.Direct.Interlaced, accepts)
		return v.reading, nil
	}
	h.detachLocked(sessionID)
	gone := h.partLocked([]parting{v.parting(sessionID, in, true)}, livetv.EndSourceChanged)
	h.mu.Unlock()
	h.capacity.Poke()
	h.tell(ctx, gone)
	return nil, livetv.ErrIngestEnded
}

func (v *viewer) stopReading() {
	if v.reading != nil {
		v.reading.Close()
	}
}

// behindLocked is how far back a direct player begins. An administrator's distance
// stands instead of what was measured, and the viewer's extra is on top of either.
func (h *Hub) behindLocked(in *ingest, delay livetv.StartDelay) time.Duration {
	base := delay.Fixed
	if base == 0 {
		base = h.gapLocked(in)
	}
	return max(directBehind, base) + delay.Extra
}

// gapLocked is the longest gap a copy of the channel was found to have, and two
// seconds more.
func (h *Hub) gapLocked(in *ingest) time.Duration {
	var longest time.Duration
	for _, kind := range []livetv.Output{livetv.OutputCommon, livetv.OutputHEVC} {
		if seen := h.gaps[restKey{in.channelID, kind}]; h.cfg.Now().Before(seen.Until) {
			longest = max(longest, seen.Gap+2*time.Second)
		}
	}
	return longest
}

// endMisfits ends the sessions that were given the stream as it came once it has
// become one their players do not take. They start again and are given another
// form: what a session is given never changes.
func (h *Hub) endMisfits(in *ingest) {
	h.mu.Lock()
	var left []parting
	if in.placed {
		for id, v := range in.viewers {
			if v.direct && !fitsDirect(in, v) {
				left = append(left, v.parting(id, in, v.answered))
			}
		}
	}
	for _, p := range left {
		h.detachLocked(p.id)
	}
	gone := h.partLocked(watching(left), livetv.EndSourceChanged)
	h.mu.Unlock()
	if len(left) > 0 {
		h.capacity.Poke()
		h.tell(context.Background(), gone)
	}
}

// directReportUnlock is the report of a session that is given the stream as it
// came. The caller holds h.mu, which it lets go.
func (h *Hub) directReportUnlock(in *ingest, info livetv.StreamInfo, reading livetv.RingReader) (livetv.PlaybackReport, bool) {
	now := time.Now()
	meter := in.health.meter
	health := livetv.IngestHealth{Redials: in.health.redials, OutageSeconds: in.health.outage.Seconds()}
	if !in.health.outageFrom.IsZero() {
		health.OutageSeconds += now.Sub(in.health.outageFrom).Seconds()
	}
	for _, v := range in.viewers {
		if v.direct {
			health.Viewers++
		}
	}
	h.mu.Unlock()
	if meter != nil {
		health.InputBitrate = meter.rate(now)
	}
	plan := livetv.RenditionPlan{VideoPID: info.VideoPID, AudioPID: info.AudioPID, VideoCopy: true, AudioCopy: true, VideoCodec: info.VideoCodec,
		Width: info.Width, Height: info.Height, FrameRate: info.FrameRate, AudioCodec: info.AudioCodec, AudioChannels: info.AudioChannels}
	var lead time.Duration
	if reader, ok := reading.(*directReader); ok {
		lead = reader.Lead()
	}
	return livetv.PlaybackReport{IngestID: in.id, Health: health, At: now, Lead: lead,
		Decision: livetv.Decision{Source: info, Plan: plan, InputBitrate: health.InputBitrate}}, true
}
