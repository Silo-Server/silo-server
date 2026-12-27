package hub

import (
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// freeSlotLocked frees a stream of the source that refused a claim, if one can
// be: it waits for an ingest that is giving one back, ends one in its grace
// period, or, on a switch, ends the replaced session's ingest (release
// first). It answers what to wait for, nil when nothing can be freed.
func (h *Hub) freeSlotLocked(req livetv.JoinRequest, out *livetv.Attachment) <-chan struct{} {
	if closing := h.endingVictimLocked(req.SourceID); closing != nil {
		return closing.done
	}
	freed := h.graceVictimLocked(req.SourceID)
	if freed == nil && !out.ReleasedFirst {
		if freed = h.releasableLocked(req.ReplaceSessionID, req.SourceID); freed != nil {
			// Release first: the replaced session leaves, its ingest ends,
			// and only then is the claim made again. There is no way back
			// from here.
			h.released = append(h.released, h.endViewersLocked(freed, livetv.EndReplaced))
			out.ReleasedFirst = true
			return freed.done
		}
	}
	if freed == nil {
		return nil
	}
	h.endLocked(freed, nil)
	return freed.done
}

// graceVictimLocked is an ingest of the source that nobody watches. One in its
// grace period counts, and so does one still starting that every waiting viewer
// gave up on. The one unwatched longest goes first.
func (h *Hub) graceVictimLocked(sourceID string) *ingest {
	return h.unwatchedLocked(func(in *ingest) bool { return in.sourceID == sourceID })
}

func (h *Hub) unwatchedLocked(frees func(*ingest) bool) *ingest {
	var victim *ingest
	for _, in := range h.byChannel {
		if in.ended || len(in.viewers) > 0 || !frees(in) {
			continue
		}
		if victim == nil || in.unwatchedSince().Before(victim.unwatchedSince()) {
			victim = in
		}
	}
	return victim
}

// unwatchedSince is when the ingest lost its last viewer: the start of its
// grace period, or its claim for one whose start nobody waits for.
func (in *ingest) unwatchedSince() time.Time {
	if !in.openLocked() {
		return in.claimedAt
	}
	return in.graceSince
}

// freeTranscodeLocked makes room for an output's conversion when the packager
// has no place for one, as freeSlotLocked frees a stream of a source: it waits
// for one that is stopping, ends one nobody watches, with its ingest unless
// somebody watches the other output, or, when the start is a switch from the
// only viewer of a conversion, ends that first. It ends none whose place would be
// of no use (frees), except one that has not started yet. It answers what to wait
// for, nil when nothing can be freed.
func (h *Hub) freeTranscodeLocked(in *ingest, o *output, frees func(livetv.Rendition) bool) <-chan struct{} {
	makesRoom := func(encoder *output) bool { return encoder.rendition == nil || frees(encoder.rendition) }
	for _, closing := range h.ending {
		if closing.encoder != nil {
			return closing.done
		}
	}
	var idle *output
	var of *ingest
	for _, other := range h.byID {
		switch encoder := other.encoder; {
		case encoder == nil || encoder == o:
		case encoder.ended:
			return encoder.done
		case len(encoder.viewers) == 0 && len(other.viewers) > 0 && makesRoom(encoder):
			idle, of = encoder, other
		}
	}
	if freed := h.unwatchedLocked(func(other *ingest) bool { return other != in && other.encoder != nil && makesRoom(other.encoder) }); freed != nil {
		h.endLocked(freed, nil)
		return freed.done
	}
	if idle != nil {
		h.endOutputLocked(of, idle, nil)
		return idle.done
	}
	starter := in.viewers[o.starter]
	if starter == nil || o.releasedFirst {
		return nil
	}
	old := h.sessions[starter.replace]
	if old == nil || old == in || old.encoder == nil || old.encoder != old.viewers[starter.replace].on || len(old.encoder.viewers) != 1 ||
		!makesRoom(old.encoder) {
		return nil
	}
	// Release first, as for a claim: the replaced session leaves and its
	// conversion ends before the packager is asked again.
	encoder, gone := old.encoder, old.done
	if len(old.viewers) > 1 {
		gone = encoder.done
	}
	h.released = append(h.released, h.endOutputViewersLocked(old, encoder, livetv.EndReplaced))
	o.releasedFirst = true
	return gone
}

// endingChannelLocked is an ingest of channelID that ended and still holds
// its claim.
func (h *Hub) endingChannelLocked(channelID string) *ingest {
	for _, in := range h.ending {
		if in.channelID == channelID {
			return in
		}
	}
	return nil
}

// closingConnLocked is an ingest of the source that ended and whose
// upstream connection is not closed yet.
func (h *Hub) closingConnLocked(sourceID string) *ingest {
	for _, in := range h.ending {
		if in.sourceID == sourceID && !in.connClosed {
			return in
		}
	}
	return nil
}

// endingVictimLocked is an ingest that ended and still holds a stream of the
// source.
func (h *Hub) endingVictimLocked(sourceID string) *ingest {
	for _, in := range h.ending {
		if in.sourceID == sourceID {
			return in
		}
	}
	return nil
}

// switchWithinSourceLocked is the replaced session's ingest on a switch to
// another channel of the same source, when the switching session is its
// only viewer: the ingest a switch gives up before it claims.
func (h *Hub) switchWithinSourceLocked(req livetv.JoinRequest) *ingest {
	old := h.releasableLocked(req.ReplaceSessionID, req.SourceID)
	if old == nil || old.channelID == req.ChannelID {
		return nil
	}
	return old
}

// releasableLocked is the ingest a channel switch may end before it claims:
// the replaced session's, when that session is its last viewer and it is of the
// source the switch needs a stream of.
func (h *Hub) releasableLocked(replaced, sourceID string) *ingest {
	if replaced == "" {
		return nil
	}
	in := h.sessions[replaced]
	if in == nil || in.ended || len(in.viewers) != 1 || in.sourceID != sourceID {
		return nil
	}
	return in
}

// takeReleasedLocked answers the sessions ended to make room since the last
// call, for the caller to tell once it has let go of h.mu: they stay ended,
// whatever then happens to the start they made room for.
func (h *Hub) takeReleasedLocked() []*farewell {
	released := h.released
	h.released = nil
	return released
}
