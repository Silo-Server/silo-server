package abs

import (
	"context"
	"log/slog"
	"strconv"
	"time"

	"github.com/Silo-Server/silo-server/internal/events"
)

// Silo's own realtime notice of a progress change made through the ABS API.
//
// Silo's clients and the Jellyfin-compatible sockets follow a profile's
// progress and watched state through the user_state.changed events on the
// events hub, which /api/v2 and the Jellyfin-compatible API publish
// (internal/api/handlers/user_state_events.go). The ABS routes publish the
// same events once their writes have committed, at the cadence native
// playback keeps: a progress write, a finish or un-finish, a reset and a
// late offline sync each announce the book, and a play announces itself
// when it closes rather than on every sync.
//
// The events carry events.OriginAudiobookshelf. The ABS handlers send their
// own Socket.IO events, as Audiobookshelf does, so the ABS socket server does
// not turn these into user_updated a second time.

// UserStateEvents is the events hub the ABS routes announce progress changes
// on. *events.Hub satisfies it.
type UserStateEvents interface {
	PublishJSON(ctx context.Context, channel events.EventChannel, event string, data any, opts events.PublishOptions) error
}

const (
	userStateChangedEvent   = "user_state.changed"
	userStateChangeProgress = "progress"
	userStateChangeWatched  = "watched"
	// maxUserStateEventsPerRequest caps the events one request publishes,
	// as the Jellyfin-compatible batch marks cap theirs: a client refreshes
	// from any one of them, and a long batch must not flood subscribers.
	maxUserStateEventsPerRequest = 25
	userStatePublishTimeout      = 5 * time.Second
)

// userStateChange is the user_state.changed payload Silo's handlers publish.
type userStateChange struct {
	ProfileID       string `json:"profile_id"`
	ContentID       string `json:"content_id,omitempty"`
	Change          string `json:"change"`
	PlaybackStopped bool   `json:"playback_stopped,omitempty"`
	Played          *bool  `json:"played,omitempty"`
}

// bookStateChange is the change a write made to a book's progress. finished,
// when set, is the book's finished state after a write that set it: a
// watched change. Any other write moved the position.
func bookStateChange(contentID string, finished *bool) userStateChange {
	if finished != nil {
		return userStateChange{ContentID: contentID, Change: userStateChangeWatched, Played: new(*finished)}
	}
	return userStateChange{ContentID: contentID, Change: userStateChangeProgress}
}

// playStoppedChange is the change a closed play announces, as native
// playback announces a stopped session.
func playStoppedChange(contentID string) userStateChange {
	return userStateChange{ContentID: contentID, Change: userStateChangeProgress, PlaybackStopped: true}
}

// publishUserState announces the caller's changes, at most
// maxUserStateEventsPerRequest of them. v2Only keeps them from plugins and the
// Jellyfin-compatible sockets, as native playback keeps its stops. It never
// fails the request: the writes have already committed.
func (h *Handler) publishUserState(ctx context.Context, a ctxAuth, changes []userStateChange, v2Only bool) {
	if h.deps.UserStateEvents == nil || a.ProfileID == "" || len(changes) == 0 {
		return
	}
	userID, err := strconv.Atoi(a.UserID)
	if err != nil || userID <= 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), userStatePublishTimeout)
	defer cancel()
	for _, change := range changes[:min(len(changes), maxUserStateEventsPerRequest)] {
		change.ProfileID = a.ProfileID
		err := h.deps.UserStateEvents.PublishJSON(ctx, events.ChannelUserState, userStateChangedEvent, change, events.PublishOptions{
			UserID:    userID,
			ProfileID: a.ProfileID,
			V2Only:    v2Only,
			Origin:    events.OriginAudiobookshelf,
		})
		if err != nil {
			slog.WarnContext(ctx, "abs: publish user state change failed", "component", "audiobooks",
				"content_id", change.ContentID, "change", change.Change, "err", err)
			return
		}
	}
}
