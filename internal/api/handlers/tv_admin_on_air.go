package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/errgroup"

	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/tv"
)

const (
	// tvEndViewersBudget is how long the plays of a replaced program are
	// waited for, and how long ending one may take;
	// tvEndViewersAtOnce is how many are ended at a time: one held by another
	// server waits for its answer.
	tvEndViewersBudget = 15 * time.Second
	tvEndViewersAtOnce = 8
	// tvAuditBudget bounds the audit row of a replaced program.
	tvAuditBudget = 5 * time.Second
	// tvLateViewersAfter gives a player that tuned just before a program was
	// replaced the time to start its play, and tvStartSkew is how far the
	// clocks of two servers may disagree about when a play started.
	tvLateViewersAfter = 5 * time.Second
	tvStartSkew        = 5 * time.Second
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
// which channel: it is one of this program when it started while the program
// was on and plays any version of its title, unless another channel has that title on nearer to where the play is.
// Every version ends with its slot, so one of another length than the slot's
// file is as much further in, or less, and not before its beginning. A play is
// where its last report put it, so it is compared with where each program was
// at that time. The program that replaced this one is another like any other,
// also on this channel: with the same title, whoever joined it is near its
// beginning.
func (h *TVAdminHandler) viewersOf(ctx context.Context, program tv.Program, now time.Time) ([]string, error) {
	rows, err := h.pool.Query(ctx, `
		WITH slot AS (
			SELECT COALESCE(episode_id, content_id) AS title, duration FROM media_files WHERE id = $1
		), elsewhere AS MATERIALIZED (
			-- The other programs of the title that were on while this one was,
			-- or came on as it ended.
			SELECT p.start_at, p.end_at, mf.duration, NULL::integer AS user_id, NULL::text AS profile_id
			FROM tv_channels c
			JOIN tv_epg_programs p ON p.channel_id = c.id AND p.start_at <= $6
			JOIN media_files mf ON mf.id = p.file_id
			JOIN slot ON slot.title = COALESCE(mf.episode_id, mf.content_id)
			WHERE c.enabled AND c.source_id = $7 AND p.end_at > $4 AND p.id <> $3
			UNION ALL
			-- Only its owner can be watching a personal channel.
			SELECT p.start_at, p.end_at, mf.duration, c.user_id, c.profile_id
			FROM slot
			JOIN media_files mf ON slot.title = COALESCE(mf.episode_id, mf.content_id)
			JOIN tv_personal_programs p ON p.file_id = mf.id AND p.start_at <= $6 AND p.end_at > $4
			JOIN tv_personal_channels c ON c.id = p.channel_id
		), playing AS (
			SELECT s.session_id, s.user_id, s.profile_id, COALESCE(s.position_seconds, 0) AS position, mf.duration,
				COALESCE(s.started_at, s.updated_at) AS started_at,
				-- A row that lifecycleOnlySessions made (it names no node) has the position of
				-- the player's last report, or where it started: a replan moves updated_at alone.
				CASE WHEN s.reporting_node = '' THEN COALESCE((a.last_sample->>'accepted_at')::timestamptz, s.started_at, s.updated_at)
				     ELSE COALESCE(s.position_updated_at, s.updated_at, $5::timestamptz) END AS reported_at
			FROM (SELECT * FROM playback_sessions_sync UNION ALL `+lifecycleOnlySessions+`) s
			JOIN media_files mf ON mf.id = s.media_file_id
			JOIN slot ON slot.title = COALESCE(mf.episode_id, mf.content_id)
			LEFT JOIN playback_session_lifecycle lc ON lc.session_id::text = s.session_id
			LEFT JOIN playback_v3_attempts a ON a.session_id = lc.session_id AND a.stopped_at IS NULL
			WHERE s.origin = $2 AND lc.state IS DISTINCT FROM 'stopped'
			  AND COALESCE(s.started_at, s.updated_at) BETWEEN $8 AND $6
		)
		SELECT s.session_id FROM playing s, slot
		WHERE NOT EXISTS (
			SELECT 1 FROM elsewhere e
			-- One the play could have been started for.
			WHERE (e.user_id IS NULL OR (e.user_id, e.profile_id) = (s.user_id, s.profile_id))
			  AND s.started_at BETWEEN e.start_at - make_interval(secs => $9) AND e.end_at + make_interval(secs => $9)
			  AND abs(s.position - GREATEST(0, extract(epoch FROM s.reported_at - e.start_at) + COALESCE(s.duration - e.duration, 0)))
			    < abs(s.position - GREATEST(0, extract(epoch FROM s.reported_at - $4::timestamptz) + COALESCE(s.duration - slot.duration, 0))))`,
		program.FileID, string(playback.PlayOriginTVV3), program.ID, program.StartAt, now, now.Add(tvStartSkew), tv.ScheduledSourceID,
		program.StartAt.Add(-tvStartSkew), tvStartSkew.Seconds())
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// endViewers ends the plays of a program that was taken off the air, once
// now and once more for a play that was about to start, and records it.
func (h *TVAdminHandler) endViewers(ctx context.Context, program tv.Program, actorID int) {
	ctx = context.WithoutCancel(ctx)
	at := h.now()
	ended := h.endPlaysOf(ctx, program, at, actorID)
	slog.InfoContext(ctx, "TV program on air replaced", "component", "tv", "tv_channel_id", program.ChannelID, "viewers", ended)
	if h.endPlay != nil {
		time.AfterFunc(h.lateViewersAfter, func() {
			if late := h.endPlaysOf(ctx, program, at, actorID); late > 0 {
				slog.InfoContext(ctx, "viewers of a replaced TV program ended in the second pass", "component", "tv", "tv_channel_id", program.ChannelID, "viewers", late)
			}
		})
	}
	auditCtx, cancel := context.WithTimeout(ctx, tvAuditBudget)
	defer cancel()
	if err := h.write(auditCtx, func(_ *tv.Repository, tx pgx.Tx) ([]*auditmutation.Entry, error) {
		return tvAuditEntries(auditmutation.RecordMutation(auditCtx, tx, auditmutation.ActionTVProgramReplaced, auditmutation.TargetTVChannel,
			program.ChannelID, http.StatusOK, auditmutation.Changes(nil, map[string]any{"replaced": true, "program_id": program.ID, "viewers": ended})))
	}); err != nil {
		slog.WarnContext(ctx, "replaced TV program not recorded in the audit log", "component", "tv", "tv_channel_id", program.ChannelID, "error", err)
	}
}

// endPlaysOf ends the plays of program, on air until at, and says how many.
// The write that replaced it is stored, so a play that cannot be ended is
// logged: it goes on to the end of its file or until its player tunes again.
// It waits tvEndViewersBudget at most.
func (h *TVAdminHandler) endPlaysOf(ctx context.Context, program tv.Program, at time.Time, actorID int) int {
	if h.endPlay == nil {
		return 0
	}
	wait, cancel := context.WithTimeout(ctx, tvEndViewersBudget)
	defer cancel()
	sessions, err := h.viewersOf(wait, program, at)
	if err != nil {
		slog.WarnContext(ctx, "viewers of a replaced TV program not read", "component", "tv", "tv_channel_id", program.ChannelID, "error", err)
		return 0
	}
	var (
		ending errgroup.Group
		ended  atomic.Int64
	)
	ending.SetLimit(tvEndViewersAtOnce)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, id := range sessions {
			ending.Go(func() error {
				one, cancel := context.WithTimeout(ctx, tvEndViewersBudget)
				defer cancel()
				err := h.endPlay(one, id, actorID)
				switch {
				case err == nil:
					ended.Add(1)
				case !errors.Is(err, playback.ErrSessionNotFound): // one that ended meanwhile
					slog.WarnContext(ctx, "play of a replaced TV program not ended", "component", "tv", "tv_channel_id", program.ChannelID,
						"playback_session_id", id, "error", err)
				}
				return nil
			})
		}
		_ = ending.Wait()
	}()
	select {
	case <-done:
	case <-wait.Done():
		// Each ending has its own limit, and goes on: a server that does not
		// answer holds up neither the save nor the other viewers.
		slog.WarnContext(ctx, "still ending the plays of a replaced TV program", "component", "tv", "tv_channel_id", program.ChannelID,
			"viewers", len(sessions), "ended", ended.Load())
	}
	return int(ended.Load())
}
