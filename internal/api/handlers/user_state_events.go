package handlers

import (
	"context"

	evt "github.com/Silo-Server/silo-server/internal/events"
)

type userStateEventPayload struct {
	ProfileID       string `json:"profile_id"`
	ContentID       string `json:"content_id,omitempty"`
	SeriesID        string `json:"series_id,omitempty"`
	Change          string `json:"change"`
	PlaybackStopped bool   `json:"playback_stopped,omitempty"`
	Played          *bool  `json:"played,omitempty"`
	// Periodic marks a timer save of a play that ran on, see ProgressSyncUpdate.
	Periodic    bool  `json:"periodic,omitempty"`
	IsFavorite  *bool `json:"is_favorite,omitempty"`
	InWatchlist *bool `json:"in_watchlist,omitempty"`
	// NotInterested accompanies change "not_interested".
	NotInterested *bool `json:"not_interested,omitempty"`
}

type userStateEventState struct {
	Played        *bool
	Periodic      bool
	IsFavorite    *bool
	InWatchlist   *bool
	NotInterested *bool
}

const (
	userStateChangedEvent   = "user_state.changed"
	userStateChangeProgress = "progress"
)

func publishUserStateEvent(
	ctx context.Context,
	hub *evt.Hub,
	userID int,
	profileID, contentID, seriesID, change string,
	state userStateEventState,
) {
	if hub == nil || userID == 0 || profileID == "" || change == "" {
		return
	}
	_ = hub.PublishJSON(ctx, evt.ChannelUserState, userStateChangedEvent, userStateEventPayload{
		ProfileID:     profileID,
		ContentID:     contentID,
		SeriesID:      seriesID,
		Change:        change,
		Played:        state.Played,
		Periodic:      state.Periodic,
		IsFavorite:    state.IsFavorite,
		InWatchlist:   state.InWatchlist,
		NotInterested: state.NotInterested,
	}, evt.PublishOptions{
		UserID:    userID,
		ProfileID: profileID,
	})
}
