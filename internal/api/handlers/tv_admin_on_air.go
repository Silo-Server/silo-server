package handlers

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/errgroup"

	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/tv"
)

const (
	// tvEndViewersBudget bounds ending the plays of a replaced program, and
	// tvEndViewersAtOnce how many are ended at a time: one held by another
	// server waits for its answer.
	tvEndViewersBudget = 15 * time.Second
	tvEndViewersAtOnce = 8
)

// SetPlaybackEnder sets what ends the plays of a program an administrator
// replaces. Without it they play on to their end.
func (h *TVAdminHandler) SetPlaybackEnder(control *AdminPlaybackControlHandler) {
	if !control.AdminTerminateAvailable() {
		return
	}
	h.endPlay = func(ctx context.Context, sessionID string, actorID int) error {
		_, err := control.Terminate(ctx, AdminTerminateInput{SessionID: sessionID, ActorID: actorID})
		return err
	}
}

// AdminTVChannelOnAir is what a scheduled channel has on now and how many are
// watching it.
func (h *TVAdminHandler) AdminTVChannelOnAir(ctx context.Context, channelID string) (tv.ChannelOnAir, error) {
	channel, err := h.repo.GetChannel(ctx, channelID)
	if err != nil {
		return tv.ChannelOnAir{}, err
	}
	if !channel.Enabled || channel.SourceID != tv.ScheduledSourceID {
		return tv.ChannelOnAir{}, nil
	}
	now := h.now()
	program, err := h.repo.ProgramOnAir(ctx, channelID, now)
	if errors.Is(err, tv.ErrNotFound) {
		return tv.ChannelOnAir{}, nil
	}
	if err != nil {
		return tv.ChannelOnAir{}, err
	}
	sessions, err := h.viewersOf(ctx, program, now)
	return tv.ChannelOnAir{Program: &program, Viewers: len(sessions)}, err
}

// viewersOf lists the sessions playing program, which was on air at now, on
// its channel. A play started from a channel says so (origin tv) and not
// which channel: it is one of this program when it plays any version of its
// title, unless another channel has that title on nearer to where the play is.
func (h *TVAdminHandler) viewersOf(ctx context.Context, program tv.Program, now time.Time) ([]string, error) {
	rows, err := h.pool.Query(ctx, `
		SELECT s.session_id
		FROM (SELECT * FROM playback_sessions_sync UNION ALL `+lifecycleOnlySessions+`) s
		JOIN media_files mf ON mf.id = s.media_file_id
		JOIN media_files slot ON slot.id = $1
		LEFT JOIN playback_session_lifecycle lc ON lc.session_id::text = s.session_id
		WHERE s.origin = $2 AND lc.state IS DISTINCT FROM 'stopped'
		  AND COALESCE(s.started_at, s.updated_at) <= $5
		  AND COALESCE(mf.episode_id, mf.content_id) = COALESCE(slot.episode_id, slot.content_id)
		  AND NOT EXISTS (
			SELECT 1 FROM tv_epg_programs p
			JOIN tv_channels c ON c.id = p.channel_id AND c.enabled
			JOIN media_files other ON other.id = p.file_id
			WHERE p.channel_id <> $3 AND p.origin = 'scheduled' AND p.start_at <= $5 AND p.end_at > $5
			  AND COALESCE(other.episode_id, other.content_id) = COALESCE(slot.episode_id, slot.content_id)
			  AND abs(COALESCE(s.position_seconds, 0) - extract(epoch FROM $5::timestamptz - p.start_at))
			    < abs(COALESCE(s.position_seconds, 0) - extract(epoch FROM $5::timestamptz - $4::timestamptz)))`,
		program.FileID, string(playback.PlayOriginTVV3), program.ChannelID, program.StartAt, now)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// endViewers ends the plays of a program that was taken off the air. The
// write that replaced it is stored, so a play that cannot be ended is logged:
// it goes on to the end of its file or until its player tunes again.
func (h *TVAdminHandler) endViewers(ctx context.Context, program tv.Program, actorID int) {
	if h.endPlay == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tvEndViewersBudget)
	defer cancel()
	sessions, err := h.viewersOf(ctx, program, h.now())
	if err != nil {
		slog.WarnContext(ctx, "viewers of a replaced TV program not read", "component", "tv", "tv_channel_id", program.ChannelID, "error", err)
		return
	}
	var ending errgroup.Group
	ending.SetLimit(tvEndViewersAtOnce)
	for _, id := range sessions {
		ending.Go(func() error {
			// One that ended meanwhile is no longer found.
			if err := h.endPlay(ctx, id, actorID); err != nil && !errors.Is(err, playback.ErrSessionNotFound) {
				slog.WarnContext(ctx, "play of a replaced TV program not ended", "component", "tv", "tv_channel_id", program.ChannelID,
					"playback_session_id", id, "error", err)
			}
			return nil
		})
	}
	_ = ending.Wait()
	slog.InfoContext(ctx, "TV program on air replaced", "component", "tv", "tv_channel_id", program.ChannelID, "viewers", len(sessions))
}
