package handlers

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// tvDeleteChunk is how many channels one transaction of a delete by filter
// removes: each takes its programs and favorites with it.
const tvDeleteChunk = 200

// DeleteAdminTVChannels deletes every channel the filter keeps, as
// DeleteAdminTVChannel deletes one, when there are expected of them
// (tv.ErrSwitchCountChanged otherwise, and nothing is deleted). It holds the
// lock a switch by filter holds, so neither runs into the other, runs on to
// the same time limit whatever becomes of its request, and is written to the
// audit log as one row. It is not one write: a batch that fails leaves its
// channels and the rest goes on. A channel changed meanwhile so that the
// filter no longer keeps it stays, and counts as failed.
func (h *TVAdminHandler) DeleteAdminTVChannels(ctx context.Context, filter tv.AdminChannelFilter, expected int) (tv.ChannelsDeleteResult, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), h.switchBudget)
	defer cancel()
	release, err := h.lockSwitch(ctx)
	if err != nil {
		return tv.ChannelsDeleteResult{}, err
	}
	defer release()
	ids, err := h.channels.MatchingNow(ctx, filter)
	if err != nil {
		return tv.ChannelsDeleteResult{}, err
	}
	if len(ids) != expected {
		return tv.ChannelsDeleteResult{}, tv.ErrSwitchCountChanged
	}
	result := tv.ChannelsDeleteResult{Matched: len(ids)}
	slices.Sort(ids)
	var gone, withLogo []string
	for batch := range slices.Chunk(ids, tvDeleteChunk) {
		if ctx.Err() != nil {
			break
		}
		deleted, logos, err := h.repo.DeleteChannels(ctx, batch, func(tx *tv.Repository, held []string) ([]string, error) {
			return h.channels.StillKept(ctx, tx, filter, held)
		})
		if err != nil {
			slog.WarnContext(ctx, "TV channel delete by filter left channels", "component", "tv", "channels", len(batch), "error", err)
			continue
		}
		gone, withLogo = append(gone, deleted...), append(withLogo, logos...)
	}
	result.Deleted = len(gone)
	result.Failed = result.Matched - result.Deleted
	// The run's time may be spent; what it did is told all the same.
	after, done := context.WithTimeout(context.WithoutCancel(ctx), collectionImageCleanupTimeout)
	defer done()
	h.recordDelete(after, filter, result)
	h.events.ChannelsChanged(after, gone...)
	if h.artwork != nil {
		for _, id := range withLogo {
			dir := tvChannelImagePrefix + "/" + id
			if _, err := h.artwork.DeletePrefix(after, dir+"/"); err != nil {
				slog.WarnContext(after, "TV logo cleanup failed", "component", "tv", "tv_channel_id", id, "error", err)
			}
		}
	}
	return result, nil
}

// recordDelete writes what a delete by filter did to the audit log.
func (h *TVAdminHandler) recordDelete(ctx context.Context, filter tv.AdminChannelFilter, result tv.ChannelsDeleteResult) {
	slog.InfoContext(ctx, "TV channel delete by filter finished", "component", "tv",
		tvSwitchAuditMatched, result.Matched, "deleted", result.Deleted, tvSwitchAuditFailed, result.Failed)
	asked, err := json.Marshal(tvFilterAudit(filter))
	if err != nil {
		asked = []byte("{}")
	}
	outcome := map[string]any{"filter": string(asked), tvSwitchAuditMatched: result.Matched, "deleted": result.Deleted, tvSwitchAuditFailed: result.Failed}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	err = h.write(ctx, func(_ *tv.Repository, tx pgx.Tx) ([]*auditmutation.Entry, error) {
		return tvAuditEntries(auditmutation.RecordMutation(ctx, tx, auditmutation.ActionTVChannelDeleted, auditmutation.TargetTVChannel,
			tvSwitchAuditTarget, http.StatusOK, auditmutation.Changes(outcome, nil)))
	})
	if err != nil {
		slog.ErrorContext(ctx, "TV channel delete by filter could not be written to the audit log", "component", "tv", "error", err)
	}
}
