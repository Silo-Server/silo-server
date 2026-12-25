package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/artworkurl"
	"github.com/Silo-Server/silo-server/internal/catalog"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// playbackSessionRow represents a live playback row from playback_sessions_sync
// enriched with user and media information. play_method is the current transport
// method for the active stream; component-level behavior is exposed separately
// via video_decision and audio_decision.
type playbackSessionRow struct {
	SessionID   string `json:"session_id"`
	UserID      int    `json:"user_id"`
	Username    string `json:"username"`
	ProfileID   string `json:"profile_id"`
	ProfileName string `json:"profile_name,omitempty"`
	// WatchPartyGuest: ProfileName is the name of a Watch Party guest without
	// an account, whom the account's party plays for.
	WatchPartyGuest      bool `json:"watch_party_guest,omitempty"`
	MediaFileID          int  `json:"media_file_id"`
	RequestedMediaFileID int  `json:"requested_media_file_id"`
	// MediaItemID, MediaTitle and MediaType describe what is playing as
	// admin playback history does: an episode is its own item, titled by the
	// episode, with its show in SeriesTitle.
	MediaItemID     string    `json:"media_item_id,omitempty"`
	MediaTitle      string    `json:"media_title"`
	MediaType       string    `json:"media_type"`
	SeriesTitle     string    `json:"series_title,omitempty"`
	SeasonNumber    *int      `json:"season_number,omitempty"`
	EpisodeNumber   *int      `json:"episode_number,omitempty"`
	PosterURL       string    `json:"poster_url,omitempty"`
	PlayMethod      string    `json:"play_method"`
	ReportingNode   string    `json:"reporting_node"`
	NodeDisplayName string    `json:"node_display_name,omitempty"`
	FileDuration    *int      `json:"file_duration"`
	StartedAt       time.Time `json:"started_at"`
	UpdatedAt       time.Time `json:"updated_at"`
	PositionSeconds float64   `json:"position_seconds"`
	// PositionUpdatedAt is when PositionSeconds was observed; nil when
	// unknown. Native-only: the frozen v1 projection does not carry it.
	PositionUpdatedAt  *time.Time `json:"-"`
	IsPaused           bool       `json:"is_paused"`
	HasPlaybackControl bool       `json:"has_playback_control"`
	ClientIP           string     `json:"client_ip,omitempty"`
	StreamLocation     string     `json:"-"`
	ClientName         string     `json:"client_name,omitempty"`
	ClientVersion      string     `json:"client_version,omitempty"`
	ClientBuild        string     `json:"client_build,omitempty"`
	ClientChannel      string     `json:"client_channel,omitempty"`
	ClientLabel        string     `json:"client_label,omitempty"`
	ClientLabelFull    string     `json:"client_label_full,omitempty"`
	ClientUserAgent    string     `json:"client_user_agent,omitempty"`
	// EpisodeFileItem preserves the owning catalog item for plugin events.
	EpisodeFileItem *evt.PlaybackFileItem `json:"-"`
	// DeviceID and DevicePlatform are native-only: the frozen v1 projection
	// does not carry them.
	DeviceID       string `json:"-"`
	DevicePlatform string `json:"-"`
	// LifecycleSeq is the sequence number of the session's last lifecycle
	// transition, in the native projection; nil before it had one.
	LifecycleSeq      *int64 `json:"-"`
	AudioTrackIndex   int    `json:"audio_track_index"`
	TranscodeAudio    bool   `json:"transcode_audio"`
	StreamBitrateKbps *int   `json:"stream_bitrate_kbps"`
	TranscodeNodeURL  string `json:"-"`
	TargetResolution  string `json:"target_resolution,omitempty"`
	TargetVideoCodec  string `json:"target_video_codec,omitempty"`
	// OutputContainer and OutputProtocol are the serving transport's reported
	// format. They are native-only: the frozen bridge payload omits them.
	OutputContainer  string `json:"-"`
	OutputProtocol   string `json:"-"`
	TargetAudioCodec string `json:"target_audio_codec,omitempty"`
	// TargetAudioChannels is the channel count the transcode actually encodes.
	// Absent when the reporting node did not know it — clients must then show
	// the target codec with no channel layout rather than reusing
	// SourceAudioChannels, which is what made a 7.1 source downmixed to AAC 5.1
	// read as "AAC 7.1".
	TargetAudioChannels      *int   `json:"target_audio_channels,omitempty"`
	TargetBitrateKbps        *int   `json:"target_bitrate_kbps"`
	TranscodeHWAccel         string `json:"transcode_hw_accel,omitempty"`
	ToneMapMode              string `json:"tone_map_mode,omitempty"`
	SourceContainer          string `json:"source_container,omitempty"`
	SourceBitrateKbps        *int   `json:"source_bitrate_kbps"`
	SourceVideoCodec         string `json:"source_video_codec,omitempty"`
	SourceVideoResolution    string `json:"source_video_resolution,omitempty"`
	SourceVideoHeight        int    `json:"-"`
	SourceAudioCodec         string `json:"source_audio_codec,omitempty"`
	SourceAudioChannels      *int   `json:"source_audio_channels"`
	SourceAudioLanguage      string `json:"source_audio_language,omitempty"`
	SourceAudioTitle         string `json:"source_audio_title,omitempty"`
	SourceAudioLayout        string `json:"source_audio_layout,omitempty"`
	RequestedVideoCodec      string `json:"requested_video_codec,omitempty"`
	RequestedVideoResolution string `json:"requested_video_resolution,omitempty"`
	VideoDecision            string `json:"video_decision,omitempty"`
	AudioDecision            string `json:"audio_decision,omitempty"`
	EffectivePlayMethod      string `json:"effective_play_method,omitempty"`
	// AdaptationReasons is native-only: the frozen v1 projection does not
	// carry it.
	AdaptationReasons []string `json:"-"`
	// Subtitle is native-only too: the subtitle the session's current plan
	// delivers, nil when it shows none.
	Subtitle               *playback.SessionSubtitle `json:"-"`
	IsJellyfinClient       bool                      `json:"is_jellyfin_client,omitempty"`
	RoutingNetworkProvider *string                   `json:"-"`
	// MediaTransport is native-only: regular or direct, empty when unknown.
	MediaTransport           string `json:"-"`
	RoutingWorkload          string `json:"routing_workload,omitempty"`
	RoutingExecution         string `json:"routing_execution,omitempty"`
	RoutingExecutionNodeID   *int   `json:"routing_execution_node_id,omitempty"`
	RoutingExecutionNodeName string `json:"routing_execution_node_name,omitempty"`
	RoutingEgress            string `json:"routing_egress,omitempty"`
	RoutingEgressNodeID      *int   `json:"routing_egress_node_id,omitempty"`
	RoutingEgressNodeName    string `json:"routing_egress_node_name,omitempty"`
	CompatOrigin             bool   `json:"-"`
	// TimelineDuration is the length the position is measured against when
	// that is more than the file, such as a whole multi-file audiobook. The
	// row's own file_duration stays the file's duration; v2 reads
	// MeasuredDuration.
	TimelineDuration *int `json:"-"`
}

type playbackRoutingCapabilitiesResponse struct {
	Features             []string `json:"features"`
	Workloads            []string `json:"workloads"`
	ExecutionPreferences []string `json:"execution_preferences"`
	EgressPreferences    []string `json:"egress_preferences"`
}

func AdminPlaybackRoutingCapabilities() playbackRoutingCapabilitiesResponse {
	return playbackRoutingCapabilitiesResponse{
		Features:             []string{"playback_node_routing_v1"},
		Workloads:            []string{"direct_play", "remux", "video_transcode"},
		ExecutionPreferences: []string{"prefer_worker", "prefer_transcode", "worker_only", "prefer_api", "api_only"},
		EgressPreferences:    []string{"prefer_proxy", "proxy_only", "prefer_api", "api_only"},
	}
}

// PlaybackSessionsQuery scopes live session listing.
type PlaybackSessionsQuery struct {
	// UserID, when positive, limits results to sessions owned by that account.
	UserID int
	// Lifecycle projects the native read: each row's pause state and
	// lifecycle_seq come from the session's lifecycle row, sessions that row
	// says stopped are left out, and a native session no server holds in
	// memory is listed from its lifecycle row and attempt. The frozen v1
	// projection leaves it unset.
	Lifecycle bool
	// SessionID, when set, limits results to one session.
	SessionID string
	// LoginSessionID, when set, limits results to the sessions whose attempt
	// that login session started; one with no recorded login session (a
	// compatibility-surface play, an older attempt) is left out.
	LoginSessionID string
	// ExcludePartyGuests leaves out the streams of Watch Party guests, which
	// run under the host's account.
	ExcludePartyGuests bool
	// Detached reads one session from this playback_sessions_sync row,
	// rendered by worker.SessionSyncRowJSON, instead of the table.
	Detached json.RawMessage
}

// lifecycleIDParam is a session id as the lifecycle table keys it (a UUID),
// or nil for an id that is not one, which has no lifecycle row.
func lifecycleIDParam(sessionID string) any {
	if id, err := uuid.Parse(sessionID); err == nil {
		return id.String()
	}
	return nil
}

// lifecycleOnlySessions lists sessions with a live lifecycle row that no
// server has a live row for: a native session whose attempt is live (a node
// still serves it), and an Audiobookshelf play a client only reports. The row
// is the one recorded at start, at the attempt's or reported play's position and
// with the transport of the attempt's current plan, which a replan can change.
// Neither keeps a reliable time for that position, so position_updated_at is
// left unknown rather than taken from the start facts.
const lifecycleOnlySessions = `
	SELECT (jsonb_populate_record(NULL::playback_sessions_sync, lc.start_facts || jsonb_build_object(
		'reporting_node', '',
		'updated_at', COALESCE(a.updated_at, r.last_sync_at),
		'last_sync_at', COALESCE(a.updated_at, r.last_sync_at),
		'is_paused', lc.state = 'paused',
		'position_updated_at', NULL,
		'media_transport', COALESCE(a.current_plan->>'media_transport', lc.start_facts->>'media_transport'),
		'position_seconds', COALESCE((a.last_sample->>'position')::double precision, r.current_position_seconds,
			(lc.start_facts->>'position_seconds')::double precision, 0)))).*
	FROM playback_session_lifecycle lc
	LEFT JOIN playback_v3_attempts a ON a.session_id = lc.session_id AND a.stopped_at IS NULL AND a.expires_at > NOW()
	LEFT JOIN abs_playback_sessions r ON lc.frontend = 'abs' AND r.id = lc.session_id::text AND r.client_session_id IS NOT NULL AND r.closed_at IS NULL
	WHERE lc.state <> 'stopped' AND lc.start_facts <> '{}'::jsonb
	  AND (a.session_id IS NOT NULL OR r.id IS NOT NULL)
	  AND NOT EXISTS (SELECT 1 FROM playback_sessions_sync live WHERE live.session_id = lc.session_id::text)`

type playbackSessionsReader interface {
	Load(ctx context.Context, query PlaybackSessionsQuery) ([]playbackSessionRow, error)
}

func resolvePlaybackSessionsLoader(
	loader *PlaybackSessionsLoader,
	pool *pgxpool.Pool,
	storeProv userstore.UserStoreProvider,
	detailSvc *catalog.DetailService,
) (*PlaybackSessionsLoader, error) {
	if loader != nil {
		return loader, nil
	}
	if pool == nil {
		return nil, errors.New("database not configured")
	}
	return NewPlaybackSessionsLoader(pool, storeProv, detailSvc), nil
}

// PlaybackSessionsLoader reads enriched rows from playback_sessions_sync.
type PlaybackSessionsLoader struct {
	pool      *pgxpool.Pool
	storeProv userstore.UserStoreProvider
	DetailSvc *catalog.DetailService
	// Posters mints poster_url under the admin poster rule: always a URL
	// this server issued, empty only when the title has no poster.
	Posters *artworkurl.ItemPosters
	// ConnectedPlayers, if set, says whether the player of each session with a
	// recorded control connection takes commands.
	ConnectedPlayers func(ctx context.Context, sessionIDs []string) map[string]bool
	// PartyGuestNames names the sessions of Watch Party guests. Optional.
	PartyGuestNames func(ctx context.Context, sessionIDs []string) (map[string]string, error)
}

func NewPlaybackSessionsLoader(
	pool *pgxpool.Pool,
	storeProv userstore.UserStoreProvider,
	detailSvc *catalog.DetailService,
) *PlaybackSessionsLoader {
	return &PlaybackSessionsLoader{
		pool:      pool,
		storeProv: storeProv,
		DetailSvc: detailSvc,
	}
}

// Load returns the playback sessions visible to the current request.
func (l *PlaybackSessionsLoader) Load(
	ctx context.Context,
	query PlaybackSessionsQuery,
) ([]playbackSessionRow, error) {
	rows, _, err := l.load(ctx, query, "", 0, false)
	return rows, err
}

// MaxSessionPageLimit guards the bounded loaders against an unbounded page
// request. It matches both the API-wide maximum page size and the frozen
// bridge's newest-200 snapshot, so the largest page a caller may ask for never
// costs more observation work than Load already does on every v1 request.
const MaxSessionPageLimit = 200

// LoadPage bounds native observation work in SQL. The extra row identifies
// continuation; Load retains the frozen bridge's newest-200 behavior.
func (l *PlaybackSessionsLoader) LoadPage(ctx context.Context, query PlaybackSessionsQuery, after string, limit int) ([]AdminPlaybackSessionView, error) {
	if limit < 1 || limit > MaxSessionPageLimit {
		return nil, fmt.Errorf("session page limit must be between 1 and %d", MaxSessionPageLimit)
	}
	rows, _, err := l.load(ctx, query, after, limit, false)
	return rows, err
}

// LoadSummary counts the filtered observations in the same snapshot as its bounded sample.
func (l *PlaybackSessionsLoader) LoadSummary(ctx context.Context, query PlaybackSessionsQuery, limit int) ([]AdminPlaybackSessionView, int, error) {
	if limit < 1 || limit > MaxSessionPageLimit {
		return nil, 0, fmt.Errorf("session summary limit must be between 1 and %d", MaxSessionPageLimit)
	}
	return l.load(ctx, query, "", limit, true)
}

func (l *PlaybackSessionsLoader) load(ctx context.Context, query PlaybackSessionsQuery, after string, limit int, summary bool) ([]playbackSessionRow, int, error) {
	if l == nil || l.pool == nil {
		return nil, 0, errors.New("database not configured")
	}

	totalColumn := "0"
	if summary {
		totalColumn = "count(*) OVER ()"
	}
	var args []any
	source := "playback_sessions_sync"
	switch {
	case len(query.Detached) > 0:
		args = append(args, string(query.Detached))
		source = "jsonb_populate_record(NULL::playback_sessions_sync, $1::jsonb)"
	case query.Lifecycle && query.SessionID != "":
		// One session: filter both branches before the fallback renders its
		// record, so neither scans other sessions.
		args = append(args, query.SessionID)
		source = "(SELECT * FROM playback_sessions_sync WHERE session_id = $1 UNION ALL " + lifecycleOnlySessions + " AND lc.session_id = $2::uuid)"
	case query.Lifecycle:
		source = "(SELECT * FROM playback_sessions_sync UNION ALL " + lifecycleOnlySessions + ")"
	}
	projection := liveSessionProjection(query.Lifecycle)
	if query.Lifecycle && query.SessionID != "" {
		// The first parameter holds the detached row or the sync table's text
		// ID. Constrain the outer join by UUID as well so a single event can
		// use the lifecycle primary key without scanning retained stops.
		args = append(args, lifecycleIDParam(query.SessionID))
		projection.join += " AND lc.session_id = $2::uuid"
	}
	sql := `
		SELECT ` + totalColumn + `,
			s.session_id,
			s.user_id,
			COALESCE(u.username, ''),
			COALESCE(s.profile_id, ''),
			s.media_file_id,
			COALESCE(s.requested_media_file_id, s.media_file_id, 0),
			COALESCE(mf.episode_id, mf.content_id, ''),
			COALESCE(mi.title, ''),
			COALESCE(mi.type, ''),
			CASE WHEN e.content_id IS NOT NULL THEN COALESCE(e.title, '') END,
			COALESCE(series_mi.title, ''),
			e.season_number,
			e.episode_number,
			COALESCE(CASE WHEN e.series_id IS NOT NULL THEN series_mi.poster_path ELSE mi.poster_path END, ''),
			COALESCE(CASE WHEN e.series_id IS NOT NULL THEN e.series_id ELSE mi.content_id END, ''),
			s.play_method,
			s.reporting_node,
			COALESCE(remote_node.name, ''),
			mf.duration,
			ROUND(s.timeline_duration_seconds)::bigint,
			s.started_at,
			s.updated_at,
			COALESCE(s.position_seconds, 0),
			` + projection.paused + `,
			COALESCE(s.has_websocket, FALSE),
			COALESCE(HOST(s.client_ip), ''),
			COALESCE(s.client_name, ''),
			COALESCE(s.client_version, ''),
			COALESCE(s.client_build, ''),
			COALESCE(s.client_channel, ''),
			COALESCE(s.client_user_agent, ''),
			COALESCE(s.audio_track_index, 0),
			COALESCE(s.transcode_audio, FALSE),
			s.stream_bitrate_kbps,
			COALESCE(s.transcode_node_url, ''),
			COALESCE(s.target_resolution, ''),
			COALESCE(s.target_video_codec, ''),
			COALESCE(s.target_audio_codec, ''),
			s.target_audio_channels,
			s.target_bitrate_kbps,
			COALESCE(s.transcode_hw_accel, ''),
			COALESCE(s.tone_map_mode, ''),
			COALESCE(mf.container, ''),
			mf.bitrate,
			COALESCE(mf.codec_video, ''),
			COALESCE(mf.resolution, ''),
			CASE WHEN mf.video_tracks->0->>'height' ~ '^[0-9]{1,5}$' THEN (mf.video_tracks->0->>'height')::int ELSE 0 END,
			COALESCE(mf.codec_audio, ''),
			mf.audio_channels,
			COALESCE(mf.audio_tracks::text, '[]'),
			COALESCE(requested_mf.codec_video, ''),
			COALESCE(requested_mf.resolution, ''),
			COALESCE(s.compat_origin, FALSE),
			COALESCE(s.routing_workload, ''),
			COALESCE(s.routing_execution, ''),
			s.routing_execution_node_id,
			COALESCE(execution_node.name, ''),
			COALESCE(s.routing_egress, ''),
			s.routing_egress_node_id,
			COALESCE(egress_node.name, ''),
			s.routing_network_provider,
			COALESCE(s.media_transport, ''),
			COALESCE(s.output_container, ''),
			COALESCE(s.output_protocol, ''),
			COALESCE(s.stream_location, ''),
			COALESCE(s.device_id, ''),
			COALESCE(s.device_platform, ''),
			COALESCE(s.adaptation_reasons, '{}'),
			s.subtitle,
			` + projection.positionUpdatedAt + `,
			` + projection.seq + `
		 FROM ` + source + ` s
		 LEFT JOIN users u ON u.id = s.user_id
		 LEFT JOIN media_files mf ON mf.id = s.media_file_id
		 LEFT JOIN media_files requested_mf ON requested_mf.id = COALESCE(s.requested_media_file_id, s.media_file_id)
		 LEFT JOIN media_items mi ON mi.content_id = mf.content_id
		 LEFT JOIN episodes e ON e.content_id = mf.episode_id
		 LEFT JOIN media_items series_mi ON series_mi.content_id = e.series_id
		 LEFT JOIN stream_nodes remote_node ON remote_node.url = s.transcode_node_url
		 LEFT JOIN stream_nodes execution_node ON execution_node.id = s.routing_execution_node_id
		 LEFT JOIN stream_nodes egress_node ON egress_node.id = s.routing_egress_node_id` + projection.join

	var predicates []string
	if query.UserID > 0 {
		args = append(args, query.UserID)
		predicates = append(predicates, fmt.Sprintf("s.user_id = $%d", len(args)))
	}
	if query.SessionID != "" {
		args = append(args, query.SessionID)
		predicates = append(predicates, fmt.Sprintf("s.session_id = $%d", len(args)))
	}
	if query.LoginSessionID != "" {
		args = append(args, query.LoginSessionID)
		predicates = append(predicates, fmt.Sprintf(`EXISTS (SELECT 1 FROM playback_v3_attempts a
			WHERE a.user_id = s.user_id AND a.session_id::text = s.session_id AND a.login_session_id = $%d)`, len(args)))
	}
	if query.ExcludePartyGuests {
		predicates = append(predicates, notPartyGuestSQL("s.profile_id"))
	}
	if query.Lifecycle {
		predicates = append(predicates, "lc.state IS DISTINCT FROM 'stopped'")
	}
	if limit > 0 && !summary {
		args = append(args, after)
		predicates = append(predicates, fmt.Sprintf("s.session_id > $%d", len(args)))
	}
	if len(predicates) > 0 {
		sql += " WHERE " + strings.Join(predicates, " AND ")
	}
	if limit > 0 {
		if summary {
			sql += " ORDER BY s.started_at DESC, s.session_id ASC"
			args = append(args, limit)
		} else {
			// Immutable identity keeps pagination stable while observations update.
			sql += " ORDER BY s.session_id ASC"
			args = append(args, limit+1)
		}
		sql += fmt.Sprintf(" LIMIT $%d", len(args))
	} else {
		sql += " ORDER BY COALESCE(s.started_at, s.updated_at) DESC LIMIT 200"
	}

	rows, err := l.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("querying playback sessions: %w", err)
	}
	defer rows.Close()

	sessions := make([]playbackSessionRow, 0)
	var total int
	for rows.Next() {
		var s playbackSessionRow
		var posterPath, posterOwnerID string
		var episodeTitle *string
		var streamBitrateKbps *int
		var targetAudioChannels *int
		var targetBitrateKbps *int
		var sourceBitrateKbps *int
		var sourceAudioChannels *int
		var audioTracksJSON []byte
		if err := rows.Scan(
			&total,
			&s.SessionID, &s.UserID, &s.Username, &s.ProfileID, &s.MediaFileID, &s.RequestedMediaFileID, &s.MediaItemID,
			&s.MediaTitle, &s.MediaType, &episodeTitle, &s.SeriesTitle, &s.SeasonNumber, &s.EpisodeNumber,
			&posterPath, &posterOwnerID,
			&s.PlayMethod, &s.ReportingNode, &s.NodeDisplayName, &s.FileDuration, &s.TimelineDuration, &s.StartedAt, &s.UpdatedAt,
			&s.PositionSeconds, &s.IsPaused, &s.HasPlaybackControl, &s.ClientIP, &s.ClientName, &s.ClientVersion,
			&s.ClientBuild, &s.ClientChannel,
			&s.ClientUserAgent, &s.AudioTrackIndex, &s.TranscodeAudio, &streamBitrateKbps,
			&s.TranscodeNodeURL, &s.TargetResolution, &s.TargetVideoCodec, &s.TargetAudioCodec,
			&targetAudioChannels, &targetBitrateKbps,
			&s.TranscodeHWAccel, &s.ToneMapMode, &s.SourceContainer, &sourceBitrateKbps, &s.SourceVideoCodec, &s.SourceVideoResolution,
			&s.SourceVideoHeight, &s.SourceAudioCodec, &sourceAudioChannels, &audioTracksJSON, &s.RequestedVideoCodec, &s.RequestedVideoResolution,
			&s.CompatOrigin, &s.RoutingWorkload, &s.RoutingExecution, &s.RoutingExecutionNodeID,
			&s.RoutingExecutionNodeName, &s.RoutingEgress, &s.RoutingEgressNodeID, &s.RoutingEgressNodeName, &s.RoutingNetworkProvider,
			&s.MediaTransport,
			&s.OutputContainer, &s.OutputProtocol, &s.StreamLocation,
			&s.DeviceID, &s.DevicePlatform, &s.AdaptationReasons, &s.Subtitle, &s.PositionUpdatedAt, &s.LifecycleSeq,
		); err != nil {
			return nil, 0, fmt.Errorf("scanning playback session: %w", err)
		}
		if episodeTitle != nil {
			s.EpisodeFileItem = &evt.PlaybackFileItem{Title: s.MediaTitle, Type: s.MediaType}
			s.MediaTitle, s.MediaType = *episodeTitle, itemTypeEpisode
		}
		if !summary {
			s.PosterURL = l.posterURL(ctx, posterOwnerID, posterPath)
		}
		s.StreamBitrateKbps = streamBitrateKbps
		s.TargetAudioChannels = targetAudioChannels
		s.TargetBitrateKbps = targetBitrateKbps
		s.SourceBitrateKbps = sourceBitrateKbps
		s.SourceAudioChannels = sourceAudioChannels
		s.ClientLabel = playbackClientDisplayName(s.ClientName, s.ClientVersion, s.ClientUserAgent)
		// Only worth the bytes when it says more than the compact label — which
		// it does not for any client without a build or a non-release channel,
		// i.e. most of a 200-row page. Clients read client_label when
		// client_label_full is absent, so omitting the duplicate costs nothing.
		if full := playbackClientFullDisplayName(s.ClientName, s.ClientVersion, s.ClientBuild, s.ClientChannel, s.ClientUserAgent); full != s.ClientLabel {
			s.ClientLabelFull = full
		}
		enrichPlaybackSessionRow(&s, audioTracksJSON)
		sessions = append(sessions, s)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	l.fillPlaybackControl(ctx, sessions)
	if !summary {
		l.populateProfileNames(ctx, sessions)
		l.populatePartyGuests(ctx, sessions)
	}

	return sessions, total, nil
}

// posterURL applies the admin poster rule. A loader built without the rule
// (one a handler makes for itself, with no signing secret) still names cached
// art when its stored URL stays on this server, and names nothing otherwise: it
// never hands out a provider's or off-server object store's URL.
func (l *PlaybackSessionsLoader) posterURL(ctx context.Context, ownerID, path string) string {
	if l.Posters != nil {
		return l.Posters.URL(ctx, ownerID, path)
	}
	if l.DetailSvc != nil && artworkurl.IsStoredArtworkPath(path) {
		if url := l.DetailSvc.PresignURL(ctx, artworkurl.StoredPosterVariant(path), "card"); artworkurl.IsSameServerPath(url) {
			return url
		}
	}
	return ""
}

func enrichPlaybackSessionRow(row *playbackSessionRow, audioTracksJSON []byte) {
	if row == nil {
		return
	}

	row.VideoDecision, row.AudioDecision = sessionComponentDecision(row.PlayMethod, row.TranscodeAudio, row.TargetVideoCodec)
	row.EffectivePlayMethod = effectivePlayMethod(row.VideoDecision, row.AudioDecision)
	// Direct play changes nothing; a stored value a newer server wrote is
	// dropped rather than shown raw.
	if row.PlayMethod == string(playback.PlayDirect) {
		row.AdaptationReasons = nil
	} else {
		row.AdaptationReasons = playback.NormalizeAdaptationReasons(row.AdaptationReasons)
	}
	if row.PlayMethod == string(playback.PlayDirect) {
		row.OutputContainer = row.SourceContainer
		row.OutputProtocol = playback.OutputProtocolHTTP
	}
	row.IsJellyfinClient = row.CompatOrigin || isJellyfinEcosystemClient(row.ClientName, row.ClientUserAgent)

	var audioTracks []models.AudioTrack
	if len(audioTracksJSON) > 0 {
		_ = json.Unmarshal(audioTracksJSON, &audioTracks)
	}
	if track := pickAdminAudioTrack(audioTracks, row.AudioTrackIndex); track != nil {
		if codec := strings.TrimSpace(track.Codec); codec != "" {
			row.SourceAudioCodec = codec
		}
		if track.Channels > 0 {
			channels := track.Channels
			row.SourceAudioChannels = &channels
		}
		row.SourceAudioLanguage = strings.TrimSpace(track.Language)
		row.SourceAudioTitle = firstNonEmptyValue(track.Title, track.EmbeddedTitle)
		row.SourceAudioLayout = strings.TrimSpace(track.Layout)
	}

	if row.StreamBitrateKbps == nil {
		switch {
		case row.TargetBitrateKbps != nil:
			row.StreamBitrateKbps = row.TargetBitrateKbps
		case row.SourceBitrateKbps != nil:
			row.StreamBitrateKbps = row.SourceBitrateKbps
		}
	}

	if row.AudioDecision == "transcode" && strings.TrimSpace(row.TargetAudioCodec) == "" {
		row.TargetAudioCodec = "aac"
	}
	if row.VideoDecision == "transcode" && strings.TrimSpace(row.TargetVideoCodec) == "" {
		row.TargetVideoCodec = "h264"
	}
	if row.VideoDecision == "transcode" && strings.TrimSpace(row.TargetResolution) == "" {
		row.TargetResolution = row.SourceVideoResolution
	}
	if strings.TrimSpace(row.NodeDisplayName) == "" {
		if strings.TrimSpace(row.TranscodeNodeURL) != "" {
			row.NodeDisplayName = "Remote transcode"
		} else {
			row.NodeDisplayName = "Local server"
		}
	}
}

func pickAdminAudioTrack(tracks []models.AudioTrack, index int) *models.AudioTrack {
	if len(tracks) == 0 {
		return nil
	}
	if index >= 0 && index < len(tracks) {
		track := tracks[index]
		return &track
	}
	for _, track := range tracks {
		if track.Default {
			cp := track
			return &cp
		}
	}
	track := tracks[0]
	return &track
}

func sessionComponentDecision(playMethod string, transcodeAudio bool, targetVideoCodec string) (string, string) {
	switch strings.TrimSpace(playMethod) {
	case "direct":
		return "direct", "direct"
	case "remux":
		if transcodeAudio {
			return "remux", "transcode"
		}
		return "remux", "remux"
	case "transcode":
		videoDec := "transcode"
		if strings.EqualFold(strings.TrimSpace(targetVideoCodec), "copy") {
			videoDec = "remux"
		}
		audioDec := "transcode"
		if !transcodeAudio {
			audioDec = "remux"
		}
		return videoDec, audioDec
	default:
		return "", ""
	}
}

// effectivePlayMethod reduces the per-stream decisions to the single bucket
// the admin activity views aggregate on. Raw play_method is misleading there:
// an older server's HLS repackage can report play_method "transcode" with a
// copied video stream, and an audio-only re-encode reports "remux" — the
// decisions carry what actually costs CPU.
//   - video re-encoded        -> "transcode"
//   - only audio re-encoded   -> "audio" (the native API reports "direct_stream")
//   - streams only repackaged -> "remux"
//   - nothing touched         -> "direct"
//
// Returns "" when the decisions are unknown (empty or unrecognized
// play_method, e.g. a stale row from an older node), so consumers can
// distinguish "unknown" from a definite bucket instead of inventing one.
func effectivePlayMethod(videoDecision, audioDecision string) string {
	switch {
	case videoDecision == "" && audioDecision == "":
		return ""
	case videoDecision == "transcode":
		return effectivePlayMethodTranscode
	case audioDecision == "transcode":
		return effectivePlayMethodAudio
	case videoDecision == "direct" && audioDecision == "direct":
		return effectivePlayMethodDirect
	default:
		return effectivePlayMethodRemux
	}
}

// jellyfinClientTokens identifies Jellyfin-ecosystem clients — sessions served
// through the Jellyfin compatibility surface — by client name (parsed from the
// MediaBrowser auth header) or user agent. This is the single source of truth
// behind is_jellyfin_client, which the admin UIs surface as the "JF" pill;
// keep it in step with the display-labeling rules in
// playbackClientDisplayName so a client that gets a label also gets the flag.
// Kodi and mpv reach Silo only through the Jellyfin compat surface today
// (jellyfin-kodi/JellyCon, jellyfin-mpv-shim). Generic browser tokens are
// deliberately excluded: the native web player shares those user agents.
var jellyfinClientTokens = []string{
	"jellyfin",
	"findroid",
	"streamyfin",
	"swiftfin",
	"jellycon",
	"wholphin",
	"fladder",
	"vidhub",
	"senplayer",
	"infuse",
	"delfin",
	"finamp",
	"kodi",
	"mpv",
}

func firstNonEmptyValue(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// playbackClientFullDisplayName renders the client's exact identity — version,
// opaque build, and non-default channel — for surfaces that can afford the
// width (expanded session details, tooltips). The name-and-version half is
// whatever the compact label resolved, so a client identified only by its user
// agent still gets its build named: a client that bothered to report a build
// has earned having it displayed, whether or not it also named itself.
func playbackClientFullDisplayName(name, version, build, channel, userAgent string) string {
	label := playbackClientDisplayName(name, version, userAgent)
	if label == "" {
		return ""
	}

	build = strings.TrimSpace(build)
	channel = strings.TrimSpace(channel)
	// "release" is the assumed channel, so naming it adds width without adding
	// information; every other channel is worth calling out.
	if strings.EqualFold(channel, "release") {
		channel = ""
	}
	var qualifiers []string
	if build != "" {
		qualifiers = append(qualifiers, "build "+build)
	}
	if channel != "" {
		qualifiers = append(qualifiers, channel)
	}
	if len(qualifiers) > 0 {
		label += " (" + strings.Join(qualifiers, ", ") + ")"
	}
	return label
}

// playbackClientDisplayName renders the compact label the session lists show.
// A client that reports its own name keeps its version verbatim — truncating
// "1.0.0" to "1" hid the only field that identifies the running build. Labels
// derived from a user agent stay shortened, where a full browser version
// ("120.0.6099.109") is noise.
func playbackClientDisplayName(name, version, userAgent string) string {
	name = strings.TrimSpace(name)
	if name != "" {
		if version = strings.TrimSpace(version); version != "" {
			return name + " " + version
		}
		return name
	}

	userAgent = strings.TrimSpace(userAgent)
	if userAgent == "" {
		return ""
	}

	rules := []struct {
		label         string
		tokens        []string
		versionTokens []string
	}{
		{label: "Infuse", tokens: []string{"infuse"}, versionTokens: []string{"infuse-direct", "infuse"}},
		{label: "Findroid", tokens: []string{"findroid"}, versionTokens: []string{"findroid"}},
		{label: "Streamyfin", tokens: []string{"streamyfin"}, versionTokens: []string{"streamyfin"}},
		{label: "Swiftfin", tokens: []string{"swiftfin"}, versionTokens: []string{"swiftfin"}},
		{label: "Jellyfin", tokens: []string{"jellyfin"}, versionTokens: []string{"jellyfin"}},
		{label: "JellyCon", tokens: []string{"jellycon"}, versionTokens: []string{"jellycon"}},
		{label: "Wholphin", tokens: []string{"wholphin"}, versionTokens: []string{"wholphin"}},
		{label: "Fladder", tokens: []string{"fladder"}, versionTokens: []string{"fladder"}},
		{label: "VidHub", tokens: []string{"vidhub"}, versionTokens: []string{"vidhub"}},
		{label: "SenPlayer", tokens: []string{"senplayer"}, versionTokens: []string{"senplayer"}},
		{label: "Kodi", tokens: []string{"kodi"}, versionTokens: []string{"kodi"}},
		{label: "MPV", tokens: []string{"mpv"}, versionTokens: []string{"mpv"}},
		{label: "Edge", tokens: []string{"edg/"}, versionTokens: []string{"edg"}},
		{label: "Opera", tokens: []string{"opr/", "opera"}, versionTokens: []string{"opr", "opera"}},
		{label: "Firefox", tokens: []string{"firefox/", "fxios/"}, versionTokens: []string{"firefox", "fxios"}},
		{label: "Chrome", tokens: []string{"chrome/", "crios/"}, versionTokens: []string{"chrome", "crios"}},
		{label: "Safari", tokens: []string{"safari/"}, versionTokens: []string{"version"}},
	}
	lower := strings.ToLower(userAgent)
	for _, rule := range rules {
		if !containsAny(lower, rule.tokens) {
			continue
		}
		if version := firstProductVersion(userAgent, rule.versionTokens); version != "" {
			return rule.label + " " + version
		}
		return rule.label
	}

	switch {
	case strings.Contains(lower, "applecoremedia"):
		return "Apple player"
	case strings.Contains(lower, "okhttp"):
		return "Android client"
	case strings.Contains(lower, "dart/"):
		return "Flutter client"
	case strings.Contains(lower, "go-http-client"):
		return "Go client"
	case strings.Contains(lower, "curl/"):
		return "curl"
	case strings.Contains(lower, "python-requests"):
		return "Python requests"
	default:
		if label := androidDeviceLabel(userAgent); label != "" {
			return label
		}
		return firstUserAgentProduct(userAgent)
	}
}

// knownAndroidDeviceLabels maps Android / Fire OS build model codes to friendly
// product names for the admin session view. Keys are uppercased so the lookup is
// case-insensitive. This only affects the displayed label — the session still
// stores the raw model code in its user agent.
var knownAndroidDeviceLabels = map[string]string{
	"AFTKRT":            "Fire TV Stick 4K Max",
	"AFTMM":             "Fire TV Stick 4K",
	"AFTKM":             "Fire TV Stick 4K (2nd Gen)",
	"AFTKA":             "Fire TV Stick 4K Max (1st Gen)",
	"AFTSSS":            "Fire TV Stick (3rd Gen)",
	"AFTSS":             "Fire TV Stick Lite (1st Gen)",
	"AFTT":              "Fire TV Stick (2nd Gen)",
	"AFTB":              "Fire TV (1st Gen)",
	"AFTS":              "Fire TV (2nd Gen)",
	"AFTN":              "Fire TV (3rd Gen)",
	"AFTR":              "Fire TV Cube (2nd Gen)",
	"AFTA":              "Fire TV Cube (1st Gen)",
	"SHIELD ANDROID TV": "NVIDIA Shield",
}

// androidDeviceLabel derives a friendly device label from a bare Android / Fire OS
// user agent of the form "... (Linux; U; Android <ver>; <MODEL> Build/<build>)".
// The model is the whole segment between the last ';' and 'Build/', so multi-word
// models ("Pixel 7", "SHIELD Android TV") survive intact. Known model codes map to
// a product name; anything else falls back to "Android · <MODEL>" rather than the
// uninformative "Dalvik". Returns "" when no model can be parsed.
func androidDeviceLabel(userAgent string) string {
	buildIndex := strings.Index(userAgent, "Build/")
	if buildIndex < 0 {
		return ""
	}

	prefix := userAgent[:buildIndex]
	separator := strings.LastIndex(prefix, ";")
	if separator < 0 {
		return ""
	}
	hasAndroidPlatform := false
	for _, segment := range strings.Split(prefix[:separator], ";") {
		segment = strings.TrimSpace(strings.Trim(segment, "()"))
		if strings.HasPrefix(strings.ToLower(segment), "android ") {
			hasAndroidPlatform = true
			break
		}
	}
	if !hasAndroidPlatform {
		return ""
	}

	model := prefix[separator+1:]
	model = strings.TrimSpace(strings.Trim(strings.TrimSpace(model), "();"))
	if model == "" {
		return ""
	}
	if label, ok := knownAndroidDeviceLabels[strings.ToUpper(model)]; ok {
		return label
	}
	return "Android · " + model
}

func containsAny(value string, needles []string) bool {
	for _, needle := range needles {
		if strings.Contains(value, needle) {
			return true
		}
	}
	return false
}

func firstProductVersion(userAgent string, tokens []string) string {
	for _, field := range strings.Fields(userAgent) {
		name, version, ok := strings.Cut(field, "/")
		if !ok {
			continue
		}
		name = strings.TrimSpace(strings.ToLower(name))
		for _, token := range tokens {
			if name == strings.TrimSpace(strings.ToLower(token)) {
				return shortPlaybackClientVersion(version)
			}
		}
	}
	return ""
}

func shortPlaybackClientVersion(version string) string {
	version = strings.Trim(strings.TrimSpace(version), `";),`)
	if version == "" {
		return ""
	}
	version = strings.Map(func(r rune) rune {
		if (r >= '0' && r <= '9') || r == '.' {
			return r
		}
		return -1
	}, version)
	parts := strings.Split(version, ".")
	filtered := parts[:0]
	for _, part := range parts {
		if part != "" {
			filtered = append(filtered, part)
		}
	}
	if len(filtered) == 0 {
		return ""
	}
	if len(filtered) > 2 {
		filtered = filtered[:2]
	}
	if len(filtered) == 2 && filtered[1] == "0" {
		filtered = filtered[:1]
	}
	return strings.Join(filtered, ".")
}

func firstUserAgentProduct(userAgent string) string {
	for _, field := range strings.Fields(userAgent) {
		name, _, ok := strings.Cut(field, "/")
		if ok {
			name = strings.Trim(name, `";(),`)
			if name != "" && !strings.EqualFold(name, "Mozilla") {
				return name
			}
		}
	}
	return "Unknown client"
}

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

// MeasuredDuration is the length in seconds the session's position is
// measured against: the whole timeline when the session has one, else the
// file's duration.
func (s playbackSessionRow) MeasuredDuration() *int {
	if s.TimelineDuration != nil {
		return s.TimelineDuration
	}
	return s.FileDuration
}

// AdminPlaybackSessionView is the shared enriched diagnostic read model. It does
// not grant authority to control or terminate the observed session.
type AdminPlaybackSessionView = playbackSessionRow

func (h *AdminHandler) AdminPlaybackSessionsAvailable() bool {
	return h != nil && (h.SessionsLoader != nil || h.pool != nil)
}

func (h *AdminHandler) ReadAdminPlaybackSessions(ctx context.Context, query PlaybackSessionsQuery, after string, limit int) ([]AdminPlaybackSessionView, error) {
	loader, err := resolvePlaybackSessionsLoader(h.SessionsLoader, h.pool, h.storeProv, h.DetailSvc)
	if err != nil {
		return nil, err
	}
	query.Lifecycle = true
	return loader.LoadPage(ctx, query, after, limit)
}

func (h *AdminHandler) ReadAdminPlaybackSummary(ctx context.Context, query PlaybackSessionsQuery, limit int) ([]AdminPlaybackSessionView, int, error) {
	loader, err := resolvePlaybackSessionsLoader(h.SessionsLoader, h.pool, h.storeProv, h.DetailSvc)
	if err != nil {
		return nil, 0, err
	}
	query.Lifecycle = true
	return loader.LoadSummary(ctx, query, limit)
}
