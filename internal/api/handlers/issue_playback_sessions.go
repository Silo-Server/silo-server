package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/issues"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// IssuePlaybackSessions finds a playback session for an issue report: the
// live row (or its lifecycle start facts, so a fresh or failed-over session
// is found) through LiveSessionWithOrigin, else the ended session's history
// row. It copies only what those rows persist, never the client address,
// device id or node URLs.
type IssuePlaybackSessions struct {
	pool *pgxpool.Pool
	live *PGPlaybackAdminStore
}

// NewIssuePlaybackSessions creates the adapter.
func NewIssuePlaybackSessions(pool *pgxpool.Pool, live *PGPlaybackAdminStore) *IssuePlaybackSessions {
	return &IssuePlaybackSessions{pool: pool, live: live}
}

var _ issues.PlaybackSessions = (*IssuePlaybackSessions)(nil)

// SessionSnapshot implements issues.PlaybackSessions.
func (s *IssuePlaybackSessions) SessionSnapshot(ctx context.Context, sessionID string) (*issues.SessionSnapshot, error) {
	if s == nil || s.pool == nil {
		return nil, nil
	}
	live, fromLiveRow, err := s.liveSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if live != nil && fromLiveRow {
		return liveIssueSnapshot(live), nil
	}
	// With no live row left, the ended session's history row, once written,
	// says how it ended; until then (or for a session that hasn't synced a
	// live row yet) its start facts stand in.
	ended, err := s.endedSnapshot(ctx, sessionID)
	if err != nil || ended != nil || live == nil {
		return ended, err
	}
	return liveIssueSnapshot(live), nil
}

// liveSession reads the live row, or the start facts when none is left
// (fromLiveRow false); nil when there is neither.
func (s *IssuePlaybackSessions) liveSession(ctx context.Context, sessionID string) (*playback.Session, bool, error) {
	if s.live == nil {
		return nil, false, nil
	}
	session, fromLiveRow, err := s.live.LiveSessionWithOrigin(ctx, sessionID)
	if errors.Is(err, playback.ErrSessionNotFound) {
		return nil, false, nil
	}
	return session, fromLiveRow, err
}

func liveIssueSnapshot(session *playback.Session) *issues.SessionSnapshot {
	audio := session.AudioTrackIndex
	pc := issues.PlaybackContext{
		PlayMethod: string(session.PlayMethod), ClientName: session.ClientName, ClientVersion: session.ClientVersion, ClientBuild: session.ClientBuild,
		DevicePlatform: session.DevicePlatform, AdaptationReasons: append([]string(nil), session.AdaptationReasons...),
		AudioTrackIndex: &audio, TargetResolution: session.TargetResolution, TargetVideoCodec: session.TargetVideoCodec,
		TargetAudioCodec: session.TargetAudioCodec, TargetBitrateKbps: session.TargetBitrateKbps,
		OutputContainer: session.OutputContainer, OutputProtocol: session.OutputProtocol,
		HardwareAccel: session.TranscodeHWAccel, ToneMapMode: string(session.ToneMapMode), PlanID: session.PlanID,
	}
	if session.Subtitle != nil {
		subtitle := *session.Subtitle
		pc.Subtitle = &subtitle
	}
	return &issues.SessionSnapshot{UserID: session.UserID, ProfileID: session.ProfileID, MediaFileID: session.MediaFileID, Context: pc}
}

func (s *IssuePlaybackSessions) endedSnapshot(ctx context.Context, sessionID string) (*issues.SessionSnapshot, error) {
	var out issues.SessionSnapshot
	var subtitle []byte
	var audio *int
	pc := issues.PlaybackContext{Ended: true}
	err := s.pool.QueryRow(ctx, `
		SELECT user_id, COALESCE(profile_id, ''), COALESCE(effective_media_file_id, media_file_id, 0),
		       COALESCE(play_method, ''), COALESCE(client_name, ''), COALESCE(client_version, ''), COALESCE(client_build, ''), COALESCE(device_platform, ''),
		       COALESCE(adaptation_reasons, '{}'), audio_track_index, subtitle,
		       COALESCE(target_resolution, ''), COALESCE(target_video_codec, ''), COALESCE(target_audio_codec, ''),
		       COALESCE(target_bitrate_kbps, 0), COALESCE(output_container, ''), COALESCE(output_protocol, ''),
		       COALESCE(transcode_hw_accel, ''), COALESCE(tone_map_mode, ''),
		       COALESCE(video_decision, ''), COALESCE(audio_decision, ''), COALESCE(end_reason, '')
		FROM admin_playback_history WHERE session_id = $1
		ORDER BY started_at DESC LIMIT 1`, sessionID).
		Scan(&out.UserID, &out.ProfileID, &out.MediaFileID, &pc.PlayMethod, &pc.ClientName, &pc.ClientVersion, &pc.ClientBuild, &pc.DevicePlatform,
			&pc.AdaptationReasons, &audio, &subtitle, &pc.TargetResolution, &pc.TargetVideoCodec, &pc.TargetAudioCodec,
			&pc.TargetBitrateKbps, &pc.OutputContainer, &pc.OutputProtocol, &pc.HardwareAccel, &pc.ToneMapMode,
			&pc.VideoDecision, &pc.AudioDecision, &pc.EndReason)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading ended playback session: %w", err)
	}
	pc.AudioTrackIndex = audio
	if len(subtitle) > 0 {
		var s playback.SessionSubtitle
		if json.Unmarshal(subtitle, &s) == nil {
			pc.Subtitle = &s
		}
	}
	out.Context = pc
	return &out, nil
}
