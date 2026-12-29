package hub

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// Attached lists the sessions attached to this server's ingests, sorted.
func (h *Hub) Attached() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Sorted(maps.Keys(h.sessions))
}

// IsAttached reports whether a session is attached to an ingest here.
func (h *Hub) IsAttached(sessionID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.sessions[sessionID]
	return ok
}

// Rendition is a rendition of an ingest this server runs: the common output's
// when it has one.
func (h *Hub) Rendition(ingestID string) (livetv.Rendition, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	in := h.byID[ingestID]
	if in == nil || in.ended {
		return nil, livetv.ErrIngestEnded
	}
	if o := in.mainLocked(); o != nil {
		return o.rendition, nil
	}
	return nil, livetv.ErrIngestEnded
}

// mainLocked is the output an ingest is described by: the common one, unless
// only the other has a rendition or still runs.
func (in *ingest) mainLocked() *output {
	var main *output
	for _, kind := range []livetv.Output{livetv.OutputCommon, livetv.OutputHEVC} {
		if o := in.outputs[kind]; o != nil && o.rendition != nil && (main == nil || (main.ended && !o.ended)) {
			main = o
		}
	}
	return main
}

// SessionRendition is livetv.Hub.SessionRendition.
func (h *Hub) SessionRendition(sessionID string) (livetv.Rendition, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	in := h.sessions[sessionID]
	if in == nil || in.ended {
		return nil, livetv.ErrIngestEnded
	}
	if o := in.viewers[sessionID].on; o != nil && o.rendition != nil {
		return o.rendition, nil
	}
	return nil, livetv.ErrOutputStarting
}

// SessionOutput is livetv.Hub.SessionOutput.
func (h *Hub) SessionOutput(sessionID string) (livetv.Output, string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if in := h.sessions[sessionID]; in != nil {
		v := in.viewers[sessionID]
		if v.on == nil {
			return livetv.OutputCommon, ""
		}
		_, why := h.wants(in.latest, v.caps, h.known[in.channelID].hevcBitrate)
		return v.on.kind, why
	}
	if on := h.notifying[sessionID].on; on != nil {
		return on.kind, ""
	}
	return livetv.OutputCommon, ""
}

// SessionState is livetv.Hub.SessionState.
func (h *Hub) SessionState(sessionID string) (livetv.IngestState, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	in := h.sessions[sessionID]
	if in == nil {
		return livetv.IngestEnded, false
	}
	return h.viewerStateLocked(in, in.viewers[sessionID]), true
}

// infoLocked is the stream as its outputs were planned from it, or as it was found
// where none was.
func (in *ingest) infoLocked() livetv.StreamInfo {
	if in.info == (livetv.StreamInfo{}) {
		return in.latest
	}
	return in.info
}

// Ingests lists what runs on this server, by ingest id.
func (h *Hub) Ingests() []livetv.IngestStatus {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]livetv.IngestStatus, 0, len(h.byID))
	for _, in := range h.byID {
		out = append(out, livetv.IngestStatus{IngestID: in.id, ChannelID: in.channelID, SourceID: in.sourceID, State: in.stateLocked(),
			StartedAt: in.claimedAt, Viewers: len(in.viewers), Info: in.infoLocked(), Transcoding: in.encoder != nil, OwnerID: h.cfg.Owners.OwnerID()})
	}
	slices.SortFunc(out, func(a, b livetv.IngestStatus) int { return strings.Compare(a.IngestID, b.IngestID) })
	return out
}

// Resting is livetv.Hub.Resting, by channel id. A rest whose source was
// refreshed, edited or removed since is over (restLifted), and is let go
// here as a start would let it go.
func (h *Hub) Resting(ctx context.Context) []livetv.RestingChannel {
	h.mu.Lock()
	sourceIDs := map[string]bool{}
	now := h.cfg.Now()
	for _, c := range h.cooldowns {
		if now.Before(c.until) {
			sourceIDs[c.sourceID] = true
		}
	}
	h.mu.Unlock()
	// The sources are read before the lock is taken, as a join reads them.
	sources := map[string]*livetv.Source{}
	if parts := h.cfg.Parts; parts != nil && parts.Sources != nil {
		for id := range sourceIDs {
			source, err := parts.Sources.GetPlaybackSource(ctx, id)
			switch {
			case err == nil:
				sources[id] = &source
			case errors.Is(err, livetv.ErrNotFound):
				sources[id] = nil
			}
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	now = h.cfg.Now()
	var out []livetv.RestingChannel
	for id, c := range h.cooldowns {
		if source, read := sources[c.sourceID]; read && (source == nil || restLifted(c, *source)) {
			delete(h.cooldowns, id)
			continue
		}
		if now.Before(c.until) {
			output := id.output
			if _, two := h.cfg.Parts.Planner.PlanHEVC(h.known[id.channelID].info); !two && output == livetv.OutputCommon {
				output = wholeChannel // it has no other
			}
			out = append(out, livetv.RestingChannel{ChannelID: id.channelID, Output: output, SourceID: c.sourceID, Reason: c.reason, Failures: c.failures,
				Since: c.last, Until: c.until})
		}
	}
	slices.SortFunc(out, func(a, b livetv.RestingChannel) int {
		return cmp.Or(strings.Compare(a.ChannelID, b.ChannelID), cmp.Compare(a.Output, b.Output))
	})
	return out
}
