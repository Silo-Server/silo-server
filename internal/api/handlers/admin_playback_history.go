package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// AdminPlaybackHistoryFilter narrows the finalized playback log. Zero values
// mean "no filter".
type AdminPlaybackHistoryFilter struct {
	UserID      int
	ProfileID   string
	MediaItemID string
	// Completed is nil for every attempt, otherwise the exact flag.
	Completed *bool
	// EndedAfter keeps attempts that ended at or after the instant; nil
	// keeps every attempt.
	EndedAfter *time.Time
	// EndedBefore keeps attempts that ended strictly before the instant, so
	// adjacent windows sharing a bound never list an attempt twice; nil keeps
	// every attempt.
	EndedBefore *time.Time `json:",omitempty"`
	// StartedAfter / StartedBefore window attempts by started_at (inclusive
	// below, exclusive above) so Insights drill-downs match the exact Insights
	// time window.
	StartedAfter  *time.Time `json:",omitempty"`
	StartedBefore *time.Time `json:",omitempty"`
	// Rich analytics filters (all optional, additive).
	Search           string `json:",omitempty"`
	PlayMethod       string `json:",omitempty"`
	DevicePlatform   string `json:",omitempty"`
	ClientName       string `json:",omitempty"`
	SourceVideoCodec string `json:",omitempty"`
	SubtitleBurnIn   *bool  `json:",omitempty"`
	StreamLocation   string `json:",omitempty"`
	MediaTransport   string `json:",omitempty"`
	AdaptationReason string `json:",omitempty"`
	LibraryID        int    `json:",omitempty"`
	// SeriesID keeps attempts of any episode of one series: episode rows
	// store the episode id in media_item_id.
	SeriesID string `json:",omitempty"`
	// SeasonID keeps attempts of any episode of one season, stored or
	// synthetic (catalog.ParseSyntheticSeasonID).
	SeasonID string `json:",omitempty"`
	// SessionID limits the page to one session's row. Internal: a lifecycle
	// event reads the row its end recorded.
	SessionID string `json:",omitempty"`
}

// AdminPlaybackHistoryPageKey is the keyset position of the last row a page
// emitted: the log is ordered newest-ended first with the unique session id
// breaking ties, so the next page resumes strictly after it.
type AdminPlaybackHistoryPageKey struct {
	EndedAt   time.Time `json:"ended_at"`
	SessionID string    `json:"session_id"`
}

// AdminPlaybackHistoryRow is one finalized playback attempt as an
// administrator sees it.
type AdminPlaybackHistoryRow struct {
	SessionID   string
	UserID      int
	Username    string
	ProfileID   string
	ProfileName string
	MediaItemID string
	MediaFileID int
	MediaTitle  string
	MediaType   string
	PlayMethod  string
	StartedAt   time.Time
	EndedAt     time.Time
	// EndPositionSeconds is where the play ended (the watched_seconds column).
	EndPositionSeconds float64
	DurationSeconds    *float64
	Completed          bool
	// PlayedSeconds is the measured watch time (see playback.WatchTime); nil
	// when the play has no measurement, which includes every row written
	// before it was recorded. StartPositionSeconds, PausedSeconds and the
	// measured window come from the same measurement and are nil with it.
	PlayedSeconds        *float64
	Measured             bool
	StartPositionSeconds *float64
	PausedSeconds        *float64
	MeasuredSince        *time.Time
	MeasuredUntil        *time.Time
	// ClientIP is the stored client address; nil when none was recorded.
	ClientIP *string
	// The play's device, client, stream decisions and end reason; nil when
	// unknown, which includes every row written before they were recorded.
	DeviceID, DevicePlatform *string
	// Origin is "tv" for a play started from a TV channel and empty for a
	// library play, which includes every row written before it was recorded.
	Origin                       string
	ClientName, ClientVersion    *string
	ClientBuild                  *string
	VideoDecision, AudioDecision *string
	EndReason                    *string
	// LifecycleSeq is the sequence number of the end the row records; nil
	// on rows recorded before lifecycle numbers existed.
	LifecycleSeq *int64
	// SeriesTitle, SeasonNumber and EpisodeNumber describe an episode's
	// place in its series; empty and nil for anything else.
	SeriesTitle   string
	SeasonNumber  *int
	EpisodeNumber *int
	// Subtitle is the subtitle the play ended on; nil when it showed none or
	// the row predates the record.
	Subtitle *playback.SessionSubtitle
	// Delivered route facts captured on finalization. Nil on pre-upgrade rows
	// or when the session did not use that component.
	TargetVideoCodec         *string
	TargetResolution         *string
	TargetAudioCodec         *string
	TargetAudioChannels      *int
	OutputContainer          *string
	OutputProtocol           *string
	TargetBitrateKbps        *int
	TranscodeHWAccel         *string
	ToneMapMode              *string
	AdaptationReasons        []string
	ReportingNode            *string
	StreamLocation           *string
	MediaTransport           *string
	CompatOrigin             *bool
	IsJellyfinClient         bool
	RoutingExecution         *string
	RoutingExecutionNodeID   *int
	RoutingExecutionNodeName *string
	RoutingEgress            *string
	RoutingEgressNodeID      *int
	RoutingEgressNodeName    *string
	RouteFactsRecorded       bool
	// Source file facts joined from media_files / media_folders (nil when the
	// file is no longer in the catalog or lacked probe metadata).
	SourceVideoCodec     *string
	SourceResolution     *string
	SourceAudioCodec     *string
	SourceAudioChannels  *int
	SourceContainer      *string
	SourceBitrateKbps    *int
	SourceHDR            *bool
	SourceVideoRangeType *string
	LibraryID            *int
	LibraryName          *string
}

// AdminPlaybackHistoryPage is one keyset page plus whether more rows follow.
type AdminPlaybackHistoryPage struct {
	Items   []AdminPlaybackHistoryRow
	HasMore bool
}

const (
	legacyPlayMethodDirect = "direct_play"
	legacyPlayMethodRemux  = "direct_stream"
	insightsUnknownKey     = "unknown"
)

func escapeHistoryLike(raw string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(raw)
}

// canonicalPlayMethod folds a recorded play method, including the legacy
// spellings older rows carry, to direct, remux or transcode; "" for others.
func canonicalPlayMethod(method string) string {
	switch strings.ToLower(strings.TrimSpace(method)) {
	case string(playback.PlayDirect), legacyPlayMethodDirect:
		return string(playback.PlayDirect)
	case string(playback.PlayRemux), legacyPlayMethodRemux:
		return string(playback.PlayRemux)
	case string(playback.PlayTranscode):
		return string(playback.PlayTranscode)
	default:
		return ""
	}
}

// playMethodConditionSQL matches h.play_method for a canonical play method
// and its legacy spelling.
func playMethodConditionSQL(method string) (string, bool) {
	switch canonicalPlayMethod(method) {
	case string(playback.PlayDirect):
		return insightsPlayDirectSQL, true
	case string(playback.PlayRemux):
		return insightsPlayRemuxSQL, true
	case string(playback.PlayTranscode):
		return insightsPlayTranscodeSQL, true
	default:
		return "", false
	}
}

func buildAdminPlaybackHistoryWhere(filter AdminPlaybackHistoryFilter, after *AdminPlaybackHistoryPageKey) ([]string, []any) {
	var conditions []string
	var args []any
	add := func(sql string, value any) {
		args = append(args, value)
		conditions = append(conditions, sql+"$"+strconv.Itoa(len(args)))
	}
	if filter.UserID != 0 {
		add("h.user_id = ", filter.UserID)
	}
	if filter.ProfileID != "" {
		add("h.profile_id = ", filter.ProfileID)
	}
	if filter.MediaItemID != "" {
		add("h.media_item_id = ", filter.MediaItemID)
	}
	if filter.SeriesID != "" {
		args = append(args, filter.SeriesID)
		conditions = append(conditions, fmt.Sprintf("h.media_item_id IN (SELECT content_id FROM episodes WHERE series_id = $%d)", len(args)))
	}
	if filter.SeasonID != "" {
		// Match episodes by series and number, as the season page lists them:
		// episodes.season_id can be empty or name an earlier season. A season
		// with no row goes by "<series>-S<number>"; a stored season with that
		// ID wins.
		args = append(args, filter.SeasonID)
		p := len(args)
		season := fmt.Sprintf("SELECT series_id, season_number FROM seasons WHERE content_id = $%d", p)
		if seriesID, number, ok := parseSyntheticSeasonID(filter.SeasonID); ok {
			args = append(args, seriesID, number)
			season += fmt.Sprintf(" UNION ALL SELECT $%d::text, $%d::integer WHERE NOT EXISTS (SELECT 1 FROM seasons WHERE content_id = $%d)", p+1, p+2, p)
		}
		// ARRAY reads the episodes first, so the plays come from the
		// (media_item_id, ended_at) index and not a scan of the whole history.
		conditions = append(conditions, "h.media_item_id = ANY(ARRAY(SELECT content_id FROM episodes WHERE (series_id, season_number) IN ("+season+")))")
	}
	if filter.Completed != nil {
		add("h.completed = ", *filter.Completed)
	}
	if filter.EndedAfter != nil {
		add("h.ended_at >= ", *filter.EndedAfter)
	}
	if filter.EndedBefore != nil {
		add("h.ended_at < ", *filter.EndedBefore)
	}
	if filter.StartedAfter != nil {
		add("h.started_at >= ", *filter.StartedAfter)
	}
	if filter.StartedBefore != nil {
		add("h.started_at < ", *filter.StartedBefore)
	}
	if filter.PlayMethod != "" {
		if cond, ok := playMethodConditionSQL(filter.PlayMethod); ok {
			conditions = append(conditions, cond)
		} else {
			add("h.play_method = ", filter.PlayMethod)
		}
	}
	appendOptionalTextFilter := func(val, col string) {
		if val == "" {
			return
		}
		if strings.EqualFold(val, insightsUnknownKey) {
			conditions = append(conditions, "NULLIF(BTRIM(COALESCE("+col+", '')), '') IS NULL")
			return
		}
		args = append(args, val)
		conditions = append(conditions, fmt.Sprintf("LOWER(BTRIM(COALESCE(%s, ''))) = LOWER(BTRIM($%d))", col, len(args)))
	}
	appendOptionalTextFilter(filter.DevicePlatform, "h.device_platform")
	appendOptionalTextFilter(filter.ClientName, "h.client_name")
	appendOptionalTextFilter(filter.SourceVideoCodec, "mf.codec_video")
	if filter.SubtitleBurnIn != nil {
		if *filter.SubtitleBurnIn {
			conditions = append(conditions, "h.subtitle->>'delivery' = 'burn_in'")
		} else {
			conditions = append(conditions, "COALESCE(h.subtitle->>'delivery', '') <> 'burn_in'")
		}
	}
	if filter.StreamLocation != "" {
		add("h.stream_location = ", strings.ToLower(strings.TrimSpace(filter.StreamLocation)))
	}
	if filter.MediaTransport != "" {
		add("h.media_transport = ", filter.MediaTransport)
	}
	if filter.AdaptationReason != "" {
		args = append(args, filter.AdaptationReason)
		conditions = append(conditions, fmt.Sprintf("$%d = ANY(h.adaptation_reasons)", len(args)))
	}
	if filter.LibraryID > 0 {
		args = append(args, filter.LibraryID)
		p := len(args)
		conditions = append(conditions, fmt.Sprintf(`(mf.media_folder_id = $%d OR (mf.id IS NULL AND EXISTS (SELECT 1 FROM media_item_libraries mil WHERE mil.content_id = COALESCE(ep.series_id, h.media_item_id) AND mil.media_folder_id = $%d)))`, p, p))
	}
	if search := strings.TrimSpace(filter.Search); search != "" {
		args = append(args, "%"+escapeHistoryLike(search)+"%")
		p := len(args)
		conditions = append(conditions, fmt.Sprintf(`(
			COALESCE(ep.title, mi.title, '') ILIKE $%d ESCAPE '\'
			OR COALESCE(sm.title, '') ILIKE $%d ESCAPE '\'
			OR COALESCE(u.username, '') ILIKE $%d ESCAPE '\'
			OR `+adminHistoryProfileNameSQL+` ILIKE $%d ESCAPE '\'
			OR h.profile_name ILIKE $%d ESCAPE '\'
			OR COALESCE(h.client_name, '') ILIKE $%d ESCAPE '\'
			OR COALESCE(h.device_platform, '') ILIKE $%d ESCAPE '\'
			OR COALESCE(host(h.client_ip), '') ILIKE $%d ESCAPE '\'
			OR h.session_id ILIKE $%d ESCAPE '\'
		)`, p, p, p, p, p, p, p, p, p))
	}
	if filter.SessionID != "" {
		add("h.session_id = ", filter.SessionID)
	}
	if after != nil {
		args = append(args, after.EndedAt, after.SessionID)
		conditions = append(conditions, fmt.Sprintf("(h.ended_at, h.session_id) < ($%d, $%d)", len(args)-1, len(args)))
	}
	return conditions, args
}

// adminPlaybackHistoryQuery reads up to rows plays, newest ended first.
//
// PostgreSQL doesn't apply a series filter before this many joins, so unless the
// newest plays fill the page it joins every play on the server. A series page
// instead reads the (media_item_id, ended_at) index: it picks the episodes played
// last, because any other has a page of newer plays ahead of it, merges their
// newest plays and joins only the page. Any filter that index can't answer keeps
// the plain query: it could reject every play of a much-watched episode before
// the page is full.
func adminPlaybackHistoryQuery(filter AdminPlaybackHistoryFilter, after *AdminPlaybackHistoryPageKey, rows int, outsidePostgres bool) (string, []any) {
	const newest = " ORDER BY h.ended_at DESC, h.session_id DESC LIMIT "
	seriesID := filter.SeriesID
	indexed := AdminPlaybackHistoryFilter{SeriesID: seriesID, EndedAfter: filter.EndedAfter, EndedBefore: filter.EndedBefore}
	if seriesID == "" || filter != indexed {
		conditions, args := buildAdminPlaybackHistoryWhere(filter, after)
		args = append(args, rows)
		query := adminPlaybackHistorySelectSQL("admin_playback_history", outsidePostgres)
		if len(conditions) > 0 {
			query += " WHERE " + strings.Join(conditions, " AND ")
		}
		return query + newest + "$" + strconv.Itoa(len(args)), args
	}

	filter.SeriesID = ""
	conditions, args := buildAdminPlaybackHistoryWhere(filter, after)
	// = ANY keeps the leading sort key, which only that index has in order. A plain
	// = would drop it, and in a history of few titles PostgreSQL would then walk
	// every play by date for each episode.
	conditions = append(conditions, "h.media_item_id = ANY(ARRAY[e.content_id])")
	args = append(args, rows, seriesID)
	limit, series := "$"+strconv.Itoa(len(args)-1), "$"+strconv.Itoa(len(args))
	plays := "FROM admin_playback_history h WHERE " + strings.Join(conditions, " AND ") + " ORDER BY h.media_item_id, h.ended_at DESC"
	// The last inner limit is a subquery to hide its value: a planner that
	// expects fewer plays per episode than that reads and sorts them all.
	history := `(
		SELECT h.*
		FROM (
			SELECT e.content_id
			FROM episodes e
			CROSS JOIN LATERAL (SELECT h.ended_at ` + plays + ` LIMIT 1) h
			WHERE e.series_id = ` + series + `
			ORDER BY h.ended_at DESC FETCH FIRST ` + limit + ` ROWS WITH TIES
		) e
		CROSS JOIN LATERAL (SELECT h.* ` + plays + `, h.session_id DESC LIMIT (SELECT ` + limit + `::bigint)) h` + newest + limit + `)`
	return adminPlaybackHistorySelectSQL(history, outsidePostgres) + newest + limit, args
}

// adminPlaybackHistorySelectSQL projects the rows of history, which is
// admin_playback_history or a subquery of it.
func adminPlaybackHistorySelectSQL(history string, outsidePostgres bool) string {
	return `
	SELECT
		h.session_id,
		h.user_id,
		COALESCE(u.username, ''),
		h.profile_id,
		` + adminHistoryProfileNameSQL + `,
		h.media_item_id,
		h.media_file_id,
		COALESCE(ep.title, mi.title, ''),
		COALESCE(CASE WHEN ep.content_id IS NOT NULL THEN 'episode' ELSE mi.type END, ''),
		h.play_method,
		h.started_at,
		h.ended_at,
		h.watched_seconds,
		h.duration_seconds,
		h.completed,
		CASE WHEN h.measured THEN h.played_seconds END,
		h.measured,
		CASE WHEN h.measured THEN h.start_position_seconds END,
		CASE WHEN h.measured THEN h.paused_seconds END,
		CASE WHEN h.measured THEN h.measured_since END,
		CASE WHEN h.measured THEN h.measured_until END,
		host(h.client_ip),
		h.device_id,
		h.device_platform,
		COALESCE(h.origin, ''),
		h.client_name,
		h.client_version,
		h.client_build,
		h.video_decision,
		h.audio_decision,
		h.end_reason,
		h.lifecycle_seq,
		COALESCE(sm.title, ''),
		ep.season_number,
		ep.episode_number,
		h.subtitle,
		h.target_video_codec,
		h.target_resolution,
		h.target_audio_codec,
		h.target_audio_channels,
		h.output_container,
		h.output_protocol,
		h.target_bitrate_kbps,
		h.transcode_hw_accel,
		h.tone_map_mode,
		h.adaptation_reasons,
		h.reporting_node,
		h.stream_location,
		h.media_transport,
		h.compat_origin,
		h.routing_execution,
		h.routing_execution_node_id,
		COALESCE(NULLIF(BTRIM(exec_node.name), ''), NULLIF(BTRIM(h.routing_execution_node_name), '')),
		h.routing_egress,
		h.routing_egress_node_id,
		COALESCE(NULLIF(BTRIM(egress_node.name), ''), NULLIF(BTRIM(h.routing_egress_node_name), '')),
		h.route_facts_recorded,
		NULLIF(BTRIM(COALESCE(mf.codec_video, '')), ''),
		NULLIF(BTRIM(COALESCE(mf.resolution, '')), ''),
		NULLIF(BTRIM(COALESCE(mf.codec_audio, '')), ''),
		mf.audio_channels,
		h.audio_track_index,
		COALESCE(mf.audio_tracks::text, '[]'),
		NULLIF(BTRIM(COALESCE(mf.container, '')), ''),
		mf.bitrate,
		mf.hdr,
		NULLIF(BTRIM(COALESCE(mf.video_tracks->0->>'video_range_type', '')), ''),
		mf.media_folder_id::integer,
		NULLIF(BTRIM(COALESCE(lib.name, '')), '')
	FROM ` + history + ` h
	LEFT JOIN users u ON u.id = h.user_id
	` + adminProfileJoinSQL("h", outsidePostgres) + `
	LEFT JOIN media_items mi ON mi.content_id = h.media_item_id
	LEFT JOIN episodes ep ON ep.content_id = h.media_item_id
	LEFT JOIN media_items sm ON sm.content_id = ep.series_id
	LEFT JOIN media_files mf ON mf.id = COALESCE(h.effective_media_file_id, h.media_file_id)
	LEFT JOIN media_folders lib ON lib.id = mf.media_folder_id
	LEFT JOIN stream_nodes exec_node ON exec_node.id = h.routing_execution_node_id
	LEFT JOIN stream_nodes egress_node ON egress_node.id = h.routing_egress_node_id`
}

func applySelectedHistoryAudioTrack(row *AdminPlaybackHistoryRow, audioTrackIndex *int, audioTracksJSON string) {
	if audioTrackIndex == nil || audioTracksJSON == "" || audioTracksJSON == "[]" {
		return
	}
	var audioTracks []models.AudioTrack
	if json.Unmarshal([]byte(audioTracksJSON), &audioTracks) != nil {
		return
	}
	track := pickAdminAudioTrack(audioTracks, *audioTrackIndex)
	if track == nil {
		return
	}
	if codec := strings.TrimSpace(track.Codec); codec != "" {
		row.SourceAudioCodec = &codec
	}
	if track.Channels > 0 {
		ch := track.Channels
		row.SourceAudioChannels = &ch
	}
}

func scanAdminPlaybackHistoryRow(rows pgx.Rows) (AdminPlaybackHistoryRow, error) {
	var row AdminPlaybackHistoryRow
	var audioTrackIndex *int
	var audioTracksJSON string
	if err := rows.Scan(
		&row.SessionID, &row.UserID, &row.Username, &row.ProfileID, &row.ProfileName,
		&row.MediaItemID, &row.MediaFileID, &row.MediaTitle, &row.MediaType, &row.PlayMethod,
		&row.StartedAt, &row.EndedAt, &row.EndPositionSeconds, &row.DurationSeconds, &row.Completed,
		&row.PlayedSeconds, &row.Measured, &row.StartPositionSeconds, &row.PausedSeconds,
		&row.MeasuredSince, &row.MeasuredUntil, &row.ClientIP,
		&row.DeviceID, &row.DevicePlatform, &row.Origin, &row.ClientName, &row.ClientVersion, &row.ClientBuild,
		&row.VideoDecision, &row.AudioDecision, &row.EndReason, &row.LifecycleSeq,
		&row.SeriesTitle, &row.SeasonNumber, &row.EpisodeNumber, &row.Subtitle,
		&row.TargetVideoCodec, &row.TargetResolution, &row.TargetAudioCodec,
		&row.TargetAudioChannels, &row.OutputContainer, &row.OutputProtocol,
		&row.TargetBitrateKbps, &row.TranscodeHWAccel, &row.ToneMapMode,
		&row.AdaptationReasons, &row.ReportingNode, &row.StreamLocation, &row.MediaTransport,
		&row.CompatOrigin, &row.RoutingExecution, &row.RoutingExecutionNodeID,
		&row.RoutingExecutionNodeName, &row.RoutingEgress, &row.RoutingEgressNodeID,
		&row.RoutingEgressNodeName, &row.RouteFactsRecorded,
		&row.SourceVideoCodec, &row.SourceResolution, &row.SourceAudioCodec,
		&row.SourceAudioChannels, &audioTrackIndex, &audioTracksJSON, &row.SourceContainer, &row.SourceBitrateKbps,
		&row.SourceHDR, &row.SourceVideoRangeType, &row.LibraryID, &row.LibraryName,
	); err != nil {
		return row, err
	}
	applySelectedHistoryAudioTrack(&row, audioTrackIndex, audioTracksJSON)
	if row.SourceBitrateKbps != nil {
		if norm := playback.NormalizeBitrateKbps(*row.SourceBitrateKbps); norm > 0 {
			row.SourceBitrateKbps = &norm
		} else {
			row.SourceBitrateKbps = nil
		}
	}
	if row.PlayMethod == string(playback.PlayDirect) || row.PlayMethod == legacyPlayMethodDirect {
		row.AdaptationReasons = nil
	} else {
		row.AdaptationReasons = playback.NormalizeAdaptationReasons(row.AdaptationReasons)
	}
	clientName := ""
	if row.ClientName != nil {
		clientName = *row.ClientName
	}
	row.IsJellyfinClient = (row.CompatOrigin != nil && *row.CompatOrigin) || isJellyfinEcosystemClient(clientName, "")
	return row, nil
}

// ListAdminPlaybackHistoryPage reads one consistent page of the finalized
// playback log, newest ended first. It is the seam v2 listAdminPlaybackHistory
// uses; v1 keeps its offset projection over the same table. A search or a
// rare filter can scan the whole history before it finds a page, so pages go
// through the same gate and deadline as Insights reads.
func (h *AdminHandler) ListAdminPlaybackHistoryPage(ctx context.Context, filter AdminPlaybackHistoryFilter, after *AdminPlaybackHistoryPageKey, limit int) (AdminPlaybackHistoryPage, error) {
	if h.pool == nil {
		return AdminPlaybackHistoryPage{}, errors.New("playback history database unavailable")
	}
	if limit < 1 || limit > 200 {
		return AdminPlaybackHistoryPage{}, errors.New("invalid playback history page limit")
	}
	ctx, tx, done, err := beginAdminHistoryRead(ctx, h.pool, "")
	if err != nil {
		return AdminPlaybackHistoryPage{}, err
	}
	defer done()
	return h.readAdminPlaybackHistoryPage(ctx, tx, filter, after, limit)
}

// ReadAdminPlaybackHistoryEntry reads one session's admin history row as the
// history list projects it; nil when the session has none. A session lookup
// is an index read, and the playback stop path's lifecycle event makes it, so
// it stays off the read gate where Insights reads could hold it up.
func (h *AdminHandler) ReadAdminPlaybackHistoryEntry(ctx context.Context, sessionID string) (*AdminPlaybackHistoryRow, error) {
	if h.pool == nil {
		return nil, errors.New("playback history database unavailable")
	}
	tx, err := h.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer func() {
		rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), adminHistoryRollbackTimeout)
		defer cancel()
		_ = tx.Rollback(rollbackCtx)
	}()
	page, err := h.readAdminPlaybackHistoryPage(ctx, tx, AdminPlaybackHistoryFilter{SessionID: sessionID}, nil, 1)
	if err != nil || len(page.Items) == 0 {
		return nil, err
	}
	return &page.Items[0], nil
}

// readAdminPlaybackHistoryPage runs a history page query in tx and commits it.
func (h *AdminHandler) readAdminPlaybackHistoryPage(ctx context.Context, tx pgx.Tx, filter AdminPlaybackHistoryFilter, after *AdminPlaybackHistoryPageKey, limit int) (AdminPlaybackHistoryPage, error) {
	var out AdminPlaybackHistoryPage
	query, args := adminPlaybackHistoryQuery(filter, after, limit+1, h.profilesOutsidePostgres())
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return out, err
	}
	out.Items = make([]AdminPlaybackHistoryRow, 0)
	for rows.Next() {
		row, scanErr := scanAdminPlaybackHistoryRow(rows)
		if scanErr != nil {
			rows.Close()
			return out, scanErr
		}
		out.Items = append(out.Items, row)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return out, err
	}
	if len(out.Items) > limit {
		out.HasMore = true
		out.Items = out.Items[:limit]
	}
	if err = tx.Commit(ctx); err != nil {
		return AdminPlaybackHistoryPage{}, err
	}
	return out, nil
}
