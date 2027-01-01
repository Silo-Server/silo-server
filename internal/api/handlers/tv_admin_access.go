package handlers

import (
	"context"
	"log/slog"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// accessChanged tells the connections of the profiles a change of
// subject's allowances may change.
func (h *TVAdminHandler) accessChanged(ctx context.Context, subject tv.AccessSubject) {
	switch subject.Kind {
	case tv.AccessSubjectProfile:
		h.events.ProfileAccessChanged(ctx, subject.UserID, subject.ProfileID)
	case tv.AccessSubjectUser:
		profiles, err := h.repo.AccountProfiles(ctx, subject.UserID)
		if err != nil {
			// Its lineups are then as stale as the cache allows.
			slog.WarnContext(ctx, "Live access: listing the account's profiles failed", "component", "tv", "error", err)
			h.events.AccessChanged(ctx)
			return
		}
		h.events.ProfilesAccessChanged(ctx, profiles)
	default:
		h.events.AccessChanged(ctx)
	}
}

// AccountAccessChanged tells the profiles of an account that what they may
// reach changed for a reason of the account's: its access group or its
// administrator role. An account that does not exist is no error.
func (h *TVAdminHandler) AccountAccessChanged(ctx context.Context, userID int) {
	if h == nil {
		return
	}
	h.accessChanged(ctx, tv.AccessSubject{Kind: tv.AccessSubjectUser, UserID: userID})
}

// GroupAccessChanged tells every connection that an access group's
// members or channels changed (a group deleted, its members moved).
func (h *TVAdminHandler) GroupAccessChanged(ctx context.Context) {
	if h == nil {
		return
	}
	h.events.AccessChanged(ctx)
}
