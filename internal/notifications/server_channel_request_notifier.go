package notifications

import (
	"context"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

// Bound the detached fan-out, including approval on an automatic submission.
const serverChannelRequestPostTimeout = 60 * time.Second

// PostRequestChange broadcasts changes after the host commits. Personal
// notifications still come from the plugin and follow profile preferences.
func (s *System) PostRequestChange(ctx context.Context, before, after *pluginv1.RequestRecord) {
	if s == nil || s.serverChannelWorker == nil {
		return
	}
	events := requestChannelEvents(before, after)
	if len(events) == 0 {
		return
	}
	id := after.GetId()
	postCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), serverChannelRequestPostTimeout)
	go func() {
		defer cancel()
		s.serverChannelWorker.postRequestEvents(postCtx, events, id)
	}()
}

func requestChannelEvents(before, after *pluginv1.RequestRecord) []string {
	var events []string
	if before == nil {
		events = append(events, ServerChannelEventRequestSubmitted)
	}
	if before.GetApproval() != after.GetApproval() {
		switch after.GetApproval() {
		case pluginv1.RequestApproval_REQUEST_APPROVAL_GRANTED:
			events = append(events, ServerChannelEventRequestApproved)
		case pluginv1.RequestApproval_REQUEST_APPROVAL_NOT_NEEDED:
			// A title that arrives while waiting bypasses approval.
			if before == nil {
				events = append(events, ServerChannelEventRequestApproved)
			}
		case pluginv1.RequestApproval_REQUEST_APPROVAL_DECLINED:
			events = append(events, ServerChannelEventRequestDeclined)
		}
	}
	if after.GetPhase() == pluginv1.RequestPhase_REQUEST_PHASE_DONE &&
		before.GetPhase() != after.GetPhase() && before.GetPhase() != pluginv1.RequestPhase_REQUEST_PHASE_REMOVED {
		events = append(events, ServerChannelEventRequestFulfilled)
	}
	return events
}

// requesterDiscordID resolves a requester's OAuth-linked Discord user id for
// @mentions in server-channel request posts. Empty when the admin has not
// enabled requester mentions, the account never linked Discord, or the lookup
// fails — the post then falls back to the plain username. Wired into the
// sweep worker, which calls it only when a Discord channel is about to
// receive the event.
func (s *System) requesterDiscordID(ctx context.Context, userID int) string {
	if userID <= 0 || s.DiscordPrefs == nil || !s.Settings.ServerChannelMentionRequesters(ctx) {
		return ""
	}
	prefs, err := s.DiscordPrefs.Get(ctx, userID)
	if err != nil {
		s.logger.WarnContext(ctx, "server channel request post: discord identity lookup failed",
			"user_id", userID, "error", err)
		return ""
	}
	return prefs.DiscordUserID
}
