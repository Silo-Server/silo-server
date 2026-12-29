package handlers

import (
	"context"
	"log/slog"
	"net/http"
	"slices"

	"github.com/Silo-Server/silo-server/internal/logredact"
)

// moveDeniedV3 reports whether the deny marker ended the playback session or
// the transport a move rebuilds. The relay checked both before it found the
// node dead, but a move can run for many seconds, and the relays, not the
// nodes, are where the marker is enforced. It waits for a slow answer, unlike
// a segment's check: a move that commits past a stop leaves a job only the
// node's idle limit ends. The ids are read one by one, so a failed read of one
// does not hide a stop of the other. If neither is denied, a read that fails
// lets the move go on.
func (h *PlaybackHandler) moveDeniedV3(ctx context.Context, sessionID, transportID string) bool {
	for _, id := range slices.Compact([]string{sessionID, transportID}) {
		denied, err := h.StreamDeny.Lookup(ctx, id)
		if denied {
			return true
		}
		if err != nil {
			slog.WarnContext(ctx, "could not read the playback stop marker for a transcode move",
				"component", "api", "playback_session_id", sessionID, "error", logredact.SanitizeText(err.Error()))
		}
	}
	return false
}

// writeMoveDenied answers a move the deny marker stopped: as a denied session
// when the playback session's own marker is set, and with transportDenied's
// 410 when only the transport it rebuilds is denied.
func (h *PlaybackHandler) writeMoveDenied(w http.ResponseWriter, r *http.Request, sessionID string) {
	if h.StreamDeny.Denied(r.Context(), sessionID) {
		writeDeniedPlaybackSession(w, r, h.PlanStoreV3, sessionID)
		return
	}
	writePlaybackSessionEnded(w)
}
