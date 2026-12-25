package handlers

import (
	"context"
	"log/slog"
	"strings"

	"github.com/Silo-Server/silo-server/internal/playback"
)

func (l *PlaybackSessionsLoader) populateProfileNames(ctx context.Context, sessions []playbackSessionRow) {
	if l == nil || l.storeProv == nil || len(sessions) == 0 {
		return
	}

	profileNamesByUser := make(map[int]map[string]string)
	for i := range sessions {
		if strings.TrimSpace(sessions[i].ProfileID) == "" {
			continue
		}
		if _, ok := profileNamesByUser[sessions[i].UserID]; ok {
			continue
		}
		store, err := l.storeProv.ForUser(ctx, sessions[i].UserID)
		if err != nil || store == nil {
			continue
		}
		profiles, err := store.ListProfiles(ctx)
		if err != nil {
			continue
		}
		names := make(map[string]string, len(profiles))
		for _, profile := range profiles {
			if trimmed := strings.TrimSpace(profile.Name); trimmed != "" {
				names[profile.ID] = trimmed
			}
		}
		profileNamesByUser[sessions[i].UserID] = names
	}

	for i := range sessions {
		names := profileNamesByUser[sessions[i].UserID]
		if names == nil {
			continue
		}
		sessions[i].ProfileName = names[sessions[i].ProfileID]
	}
}

// populatePartyGuests marks and names the sessions of Watch Party guests.
func (l *PlaybackSessionsLoader) populatePartyGuests(ctx context.Context, sessions []playbackSessionRow) {
	var ids []string
	for i := range sessions {
		if _, guest := playback.PartyGuestID(sessions[i].ProfileID); guest {
			sessions[i].WatchPartyGuest = true
			ids = append(ids, sessions[i].SessionID)
		}
	}
	if len(ids) == 0 || l.PartyGuestNames == nil {
		return
	}
	names, err := l.PartyGuestNames(ctx, ids)
	if err != nil {
		slog.WarnContext(ctx, "failed to load watch party guest names", "component", "api", "error", err)
		return
	}
	for i := range sessions {
		if sessions[i].WatchPartyGuest {
			sessions[i].ProfileName = names[sessions[i].SessionID]
		}
	}
}
