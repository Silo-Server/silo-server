package apiv2

import (
	"context"
	"slices"
	"strconv"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamlocation"
	"github.com/Silo-Server/silo-server/internal/streamtelemetry"
)

type AdminPlaybackSessionService interface {
	AdminPlaybackSessionsAvailable() bool
	ReadAdminPlaybackSessions(context.Context, handlers.PlaybackSessionsQuery, string, int) ([]handlers.AdminPlaybackSessionView, error)
	ReadAdminPlaybackSummary(context.Context, handlers.PlaybackSessionsQuery, int) ([]handlers.AdminPlaybackSessionView, int, error)
}

// AdminSessionEgressService is the merged stream-telemetry view's per-session
// egress projection (*streamtelemetry.ViewCache), wired only while stream
// telemetry is enabled.
type AdminSessionEgressService interface {
	SessionEgress(context.Context) (streamtelemetry.EgressView, streamtelemetry.ViewCacheStatus)
}

// AdminPlaybackSessionEgress is a playback session's cumulative viewer egress.
type AdminPlaybackSessionEgress struct {
	Bytes      int64   `json:"bytes" minimum:"0" doc:"Bytes Silo has sent to the viewer for this playback session so far, summed across every API server and proxy node; hops between Silo's own nodes are not counted"`
	MeasuredAt Instant `json:"measured_at" doc:"When the newest of the counting servers took its count, on that server's clock; the same on every API server for the same reports. Servers report about once a second and their clocks can differ slightly, so rates over short intervals jitter. Divide a change in bytes by the change in this, not by the time between polls"`
	Series     string  `json:"series" doc:"Opaque token naming the set of servers that make up bytes. Ignore an observation whose measured_at is not newer than the baseline's, whatever its series. Otherwise start a new baseline when series differs from the baseline's or bytes fell, and compare bytes only within one series"`
}

// AdminPlaybackSession is an observation, not a sequenced control receipt.
type AdminPlaybackSession struct {
	SessionID                string                                  `json:"session_id"`
	UserID                   ID                                      `json:"user_id"`
	Username                 string                                  `json:"username"`
	ProfileID                string                                  `json:"profile_id"`
	ProfileName              string                                  `json:"profile_name,omitempty" doc:"Display name of the profile, or of the Watch Party guest when watch_party_guest is set"`
	WatchPartyGuest          bool                                    `json:"watch_party_guest,omitempty" doc:"True for the stream of a Watch Party guest without an account. user_id and username are the party host's, whose stream limit it counts against; profile_id names no profile. Absent otherwise"`
	MediaFileID              ID                                      `json:"media_file_id"`
	RequestedMediaFileID     ID                                      `json:"requested_media_file_id"`
	MediaItemID              string                                  `json:"media_item_id,omitempty" doc:"Catalog content id of what is playing: the episode for an episode, as admin playback history's media_item_id. Absent when unknown"`
	MediaTitle               string                                  `json:"media_title" doc:"Episode or item title, as admin playback history names it; empty when the item is no longer in the catalog"`
	MediaType                string                                  `json:"media_type" doc:"episode, or the catalog item type; empty when unknown"`
	SeriesTitle              string                                  `json:"series_title,omitempty" doc:"Series title for an episode; absent otherwise"`
	SeasonNumber             *int                                    `json:"season_number,omitempty" doc:"Episode season; absent when not an episode"`
	EpisodeNumber            *int                                    `json:"episode_number,omitempty" doc:"Episode number; absent when not an episode"`
	PosterURL                string                                  `json:"poster_url,omitempty" format:"uri-reference" doc:"Card-size poster of the title (an episode's series poster) as a path on this server: a signed getArtwork path when the art is cached, on any storage backend, or a signed getItemPoster link while it is not cached yet. Never a metadata provider's or off-server object store's URL. Absent when there is no poster, and on a server that cannot issue poster links (the catalog capabilities then report item_posters false)"`
	PlayMethod               string                                  `json:"play_method"`
	ReportingNode            string                                  `json:"reporting_node"`
	NodeDisplayName          string                                  `json:"node_display_name,omitempty"`
	FileDuration             *int                                    `json:"file_duration" doc:"Length in seconds of what position_seconds is measured against: the file, or the whole book for a multi-file audiobook; null when unknown"`
	StartedAt                Instant                                 `json:"started_at"`
	UpdatedAt                Instant                                 `json:"updated_at"`
	PositionSeconds          float64                                 `json:"position_seconds"`
	PositionUpdatedAt        *Instant                                `json:"position_updated_at,omitempty" doc:"When position_seconds was observed or the pause state last changed. While the session plays, the player is near position_seconds plus the time since this instant, so a client can advance the position between reads. Absent when the server does not know; a client must then show position_seconds as is."`
	IsPaused                 bool                                    `json:"is_paused"`
	HasPlaybackControl       bool                                    `json:"has_playback_control"`
	ClientIP                 string                                  `json:"client_ip,omitempty"`
	StreamLocation           string                                  `json:"stream_location" enum:"local,remote" doc:"Local or remote classification used by the server bitrate policy."`
	ClientName               string                                  `json:"client_name,omitempty"`
	ClientVersion            string                                  `json:"client_version,omitempty"`
	ClientBuild              string                                  `json:"client_build,omitempty"`
	ClientChannel            string                                  `json:"client_channel,omitempty"`
	ClientLabel              string                                  `json:"client_label,omitempty"`
	ClientLabelFull          string                                  `json:"client_label_full,omitempty"`
	ClientUserAgent          string                                  `json:"client_user_agent,omitempty"`
	DeviceID                 string                                  `json:"device_id,omitempty" doc:"Device the client declared in X-Silo-Device-Id when playback started, the profile device registry's identity; a Jellyfin play carries the DeviceId of its MediaBrowser authorization. Absent when none was declared."`
	DevicePlatform           string                                  `json:"device_platform,omitempty" doc:"Platform the client declared in X-Silo-Device-Platform when playback started; never derived from the user agent. Absent when none was declared, and always for a Jellyfin play."`
	Origin                   string                                  `json:"origin" enum:"library,tv" doc:"What the client said the play came from when it started: tv for a play started from a TV channel, library otherwise, which includes a start that did not say and every Jellyfin-protocol and Audiobookshelf session. A label the client declares, not something the server checked."`
	AudioTrackIndex          int                                     `json:"audio_track_index"`
	TranscodeAudio           bool                                    `json:"transcode_audio"`
	StreamBitrateKbps        *int                                    `json:"stream_bitrate_kbps"`
	TargetResolution         string                                  `json:"target_resolution,omitempty"`
	TargetVideoCodec         string                                  `json:"target_video_codec,omitempty"`
	TargetAudioCodec         string                                  `json:"target_audio_codec,omitempty"`
	TargetAudioChannels      *int                                    `json:"target_audio_channels,omitempty"`
	TargetBitrateKbps        *int                                    `json:"target_bitrate_kbps"`
	TranscodeHWAccel         string                                  `json:"transcode_hw_accel,omitempty"`
	ToneMapMode              string                                  `json:"tone_map_mode,omitempty"`
	OutputContainer          string                                  `json:"output_container,omitempty" doc:"Container the serving transport produces: fmp4, mpegts, or the source container for direct play. Absent when the node did not report it; clients must not infer it from play_method or the source."`
	OutputProtocol           string                                  `json:"output_protocol,omitempty" doc:"Delivery protocol, hls or http, independent of the container. Absent when the node did not report it."`
	SourceContainer          string                                  `json:"source_container,omitempty"`
	SourceBitrateKbps        *int                                    `json:"source_bitrate_kbps"`
	SourceVideoCodec         string                                  `json:"source_video_codec,omitempty"`
	SourceVideoResolution    string                                  `json:"source_video_resolution,omitempty"`
	SourceVideoHeight        int                                     `json:"source_video_height,omitempty" doc:"Pixel height of the source's primary video track, so a client can tell a full-resolution transcode from a downscale even when source_video_resolution names a size class (a 3840x1600 file is 2160p). Absent when unknown."`
	SourceAudioCodec         string                                  `json:"source_audio_codec,omitempty"`
	SourceAudioChannels      *int                                    `json:"source_audio_channels"`
	SourceAudioLanguage      string                                  `json:"source_audio_language,omitempty" doc:"Language of the source audio track as the file tags it (BCP 47; older scans may carry an ISO 639-2 code or the raw tag); empty when unknown"`
	SourceAudioTitle         string                                  `json:"source_audio_title,omitempty"`
	SourceAudioLayout        string                                  `json:"source_audio_layout,omitempty"`
	RequestedVideoCodec      string                                  `json:"requested_video_codec,omitempty"`
	RequestedVideoResolution string                                  `json:"requested_video_resolution,omitempty"`
	VideoDecision            string                                  `json:"video_decision,omitempty"`
	AudioDecision            string                                  `json:"audio_decision,omitempty"`
	EffectivePlayMethod      string                                  `json:"effective_play_method,omitempty" doc:"Whole-session method: direct, remux, direct_stream (copied video, converted audio) or transcode; absent when unknown"`
	AdaptationReasons        []string                                `json:"adaptation_reasons,omitempty" doc:"Why the route changes the file instead of playing it as it is, video causes first, from the vocabulary in the capabilities' adaptation_reason_values. Absent for direct play, for a session planned before the server recorded reasons, and for Jellyfin-protocol sessions. Clients ignore values they do not know."`
	IsJellyfinClient         bool                                    `json:"is_jellyfin_client,omitzero"`
	RoutingNetworkProvider   *string                                 `json:"routing_network_provider,omitempty" doc:"Access network selected for playback: empty means default; absent means unknown; otherwise the validated provider identifier."`
	MediaTransport           string                                  `json:"media_transport,omitempty" enum:"regular,direct" doc:"Path the media of the session's current plan uses: direct is a direct connection between the device and the API host (Silo Direct), regular is every other path. Set when playback is planned and updated by each replan; not a live check of the connection. Absent when unknown, which includes Jellyfin-protocol and Audiobookshelf sessions."`
	RoutingWorkload          string                                  `json:"routing_workload,omitempty"`
	RoutingExecution         string                                  `json:"routing_execution,omitempty"`
	RoutingExecutionNodeID   *ID                                     `json:"routing_execution_node_id,omitempty"`
	RoutingExecutionNodeName string                                  `json:"routing_execution_node_name,omitempty"`
	RoutingEgress            string                                  `json:"routing_egress,omitempty"`
	RoutingEgressNodeID      *ID                                     `json:"routing_egress_node_id,omitempty"`
	RoutingEgressNodeName    string                                  `json:"routing_egress_node_name,omitempty"`
	Subtitle                 NullableObject[PlaybackSessionSubtitle] `json:"subtitle" doc:"The subtitle the session's current plan delivers, following each replan (a subtitle switch the client reports, a recovery); null when it shows none, for a session planned before the server recorded it, and for Jellyfin-protocol and Audiobookshelf sessions. A client that turns an already delivered sidecar on or off without a replan is not seen."`
	LifecycleSeq             *int64                                  `json:"lifecycle_seq,omitempty" doc:"Sequence number of the session's last lifecycle transition (start, pause, resume) on the sessions channel. A row and a session.* event with the same number carry the same is_paused; the higher number is the newer. Absent for a session that started before the server recorded lifecycle transitions."`
	Egress                   *AdminPlaybackSessionEgress             `json:"egress,omitempty" doc:"Viewer egress of the session, only when the list was read with include_egress=true. Absent when it is unknown: stream telemetry is off, its merged view is not built, its last refresh failed, the session's routes exceeded the telemetry route cap, a counting server's clock runs ahead of this server's beyond the telemetry tolerance, telemetry has no record of the session, or a proxy node served the session while telemetry is not shared between servers. Never present in session.* events."`
}

// directStreamPlayMethod is the native bucket for copied video with converted
// audio. The frozen bridge's shared read model calls it "audio".
const directStreamPlayMethod = "direct_stream"

func nativeEffectivePlayMethod(bridge string) string {
	if bridge == "audio" {
		return directStreamPlayMethod
	}
	return bridge
}

func adminSessionNodeID(id *int) *ID {
	if id == nil {
		return nil
	}
	return new(IDFromInt(int64(*id)))
}
func adminPlaybackSessionOf(v handlers.AdminPlaybackSessionView) AdminPlaybackSession {
	provider := ""
	if v.RoutingNetworkProvider != nil {
		provider = *v.RoutingNetworkProvider
	}
	location := v.StreamLocation
	if location != string(streamlocation.Local) && location != string(streamlocation.Remote) {
		location = string(streamlocation.FromMetadata(v.ClientIP, provider))
	}
	return AdminPlaybackSession{
		SessionID:                v.SessionID,
		UserID:                   IDFromInt(int64(v.UserID)),
		Username:                 v.Username,
		ProfileID:                v.ProfileID,
		ProfileName:              v.ProfileName,
		WatchPartyGuest:          v.WatchPartyGuest,
		MediaFileID:              IDFromInt(int64(v.MediaFileID)),
		RequestedMediaFileID:     IDFromInt(int64(v.RequestedMediaFileID)),
		MediaItemID:              v.MediaItemID,
		MediaTitle:               v.MediaTitle,
		MediaType:                v.MediaType,
		SeriesTitle:              v.SeriesTitle,
		SeasonNumber:             v.SeasonNumber,
		EpisodeNumber:            v.EpisodeNumber,
		PosterURL:                v.PosterURL,
		PlayMethod:               v.PlayMethod,
		ReportingNode:            v.ReportingNode,
		NodeDisplayName:          v.NodeDisplayName,
		FileDuration:             v.MeasuredDuration(),
		StartedAt:                NewInstant(v.StartedAt),
		UpdatedAt:                NewInstant(v.UpdatedAt),
		PositionSeconds:          v.PositionSeconds,
		PositionUpdatedAt:        instantPtr(v.PositionUpdatedAt),
		IsPaused:                 v.IsPaused,
		HasPlaybackControl:       v.HasPlaybackControl,
		ClientIP:                 v.ClientIP,
		StreamLocation:           location,
		ClientName:               v.ClientName,
		ClientVersion:            v.ClientVersion,
		ClientBuild:              v.ClientBuild,
		ClientChannel:            v.ClientChannel,
		ClientLabel:              v.ClientLabel,
		ClientLabelFull:          v.ClientLabelFull,
		ClientUserAgent:          v.ClientUserAgent,
		DeviceID:                 v.DeviceID,
		DevicePlatform:           v.DevicePlatform,
		Origin:                   string(playback.NormalizePlayOrigin(v.Origin)),
		AudioTrackIndex:          v.AudioTrackIndex,
		TranscodeAudio:           v.TranscodeAudio,
		StreamBitrateKbps:        v.StreamBitrateKbps,
		TargetResolution:         v.TargetResolution,
		TargetVideoCodec:         v.TargetVideoCodec,
		TargetAudioCodec:         v.TargetAudioCodec,
		TargetAudioChannels:      v.TargetAudioChannels,
		TargetBitrateKbps:        v.TargetBitrateKbps,
		TranscodeHWAccel:         v.TranscodeHWAccel,
		ToneMapMode:              v.ToneMapMode,
		OutputContainer:          v.OutputContainer,
		OutputProtocol:           v.OutputProtocol,
		SourceContainer:          v.SourceContainer,
		SourceBitrateKbps:        v.SourceBitrateKbps,
		SourceVideoCodec:         v.SourceVideoCodec,
		SourceVideoResolution:    v.SourceVideoResolution,
		SourceVideoHeight:        v.SourceVideoHeight,
		SourceAudioCodec:         v.SourceAudioCodec,
		SourceAudioChannels:      v.SourceAudioChannels,
		SourceAudioLanguage:      v.SourceAudioLanguage,
		SourceAudioTitle:         v.SourceAudioTitle,
		SourceAudioLayout:        v.SourceAudioLayout,
		RequestedVideoCodec:      v.RequestedVideoCodec,
		RequestedVideoResolution: v.RequestedVideoResolution,
		VideoDecision:            v.VideoDecision,
		AudioDecision:            v.AudioDecision,
		EffectivePlayMethod:      nativeEffectivePlayMethod(v.EffectivePlayMethod),
		AdaptationReasons:        v.AdaptationReasons,
		IsJellyfinClient:         v.IsJellyfinClient,
		RoutingNetworkProvider:   v.RoutingNetworkProvider,
		MediaTransport:           v.MediaTransport,
		RoutingWorkload:          v.RoutingWorkload,
		RoutingExecution:         v.RoutingExecution,
		RoutingExecutionNodeID:   adminSessionNodeID(v.RoutingExecutionNodeID),
		RoutingExecutionNodeName: v.RoutingExecutionNodeName,
		RoutingEgress:            v.RoutingEgress,
		RoutingEgressNodeID:      adminSessionNodeID(v.RoutingEgressNodeID),
		RoutingEgressNodeName:    v.RoutingEgressNodeName,
		Subtitle:                 playbackSessionSubtitleOf(v.Subtitle),
		LifecycleSeq:             v.LifecycleSeq,
	}
}

type AdminPlaybackSessionsInput struct {
	LimitParam
	Cursor        string `query:"cursor" maxLength:"8192"`
	UserID        ID     `query:"user_id" doc:"Only live observations belonging to this login account"`
	IncludeEgress bool   `query:"include_egress" doc:"Add egress to the rows. Send it only when the capabilities report egress true."`
}
type AdminPlaybackSessionsOutput struct {
	Body Collection[AdminPlaybackSession]
}
type AdminPlaybackSessionCapabilitiesOutput struct {
	Status       int
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         AdminPlaybackSessionCapabilitiesOutputBody
}

type AdminPlaybackSessionCapabilitiesOutputBody struct {
	Capability
	Available                 bool     `json:"available"`
	UserFilter                bool     `json:"user_filter"`
	Summary                   bool     `json:"summary"`
	NodeObservations          bool     `json:"node_observations"`
	EffectivePlayMethod       bool     `json:"effective_play_method"`
	EffectivePlayMethodValues []string `json:"effective_play_method_values"`
	IsJellyfinClient          bool     `json:"is_jellyfin_client"`
	TranscodeHWAccel          bool     `json:"transcode_hw_accel"`
	ToneMapMode               bool     `json:"tone_map_mode"`
	ToneMapModeValues         []string `json:"tone_map_mode_values"`
	ClientBuild               bool     `json:"client_build"`
	ClientChannel             bool     `json:"client_channel"`
	TargetAudioChannels       bool     `json:"target_audio_channels"`
	NetworkAccessRoute        bool     `json:"network_access_route"`
	StreamLocation            bool     `json:"stream_location"`
	MediaTransport            bool     `json:"media_transport,omitempty" doc:"Rows may carry media_transport"`
	NodeRouting               bool     `json:"node_routing"`
	OutputFormat              bool     `json:"output_format" doc:"Rows may carry output_container and output_protocol"`
	SourceVideoHeight         bool     `json:"source_video_height" doc:"Rows may carry source_video_height"`
	DeviceIdentity            bool     `json:"device_identity" doc:"Rows may carry device_id and device_platform"`
	PositionUpdatedAt         bool     `json:"position_updated_at" doc:"Rows may carry position_updated_at"`
	LifecycleEvents           bool     `json:"lifecycle_events" doc:"The admin sessions channel carries session.started, session.paused, session.resumed and session.stopped, and rows may carry lifecycle_seq"`
	AdaptationReasons         bool     `json:"adaptation_reasons" doc:"Rows may carry adaptation_reasons"`
	Subtitle                  bool     `json:"subtitle" doc:"Rows and admin playback history entries carry subtitle"`
	Egress                    bool     `json:"egress" doc:"Stream telemetry is enabled: the list accepts include_egress and rows may then carry egress"`
	MediaTransfers            bool     `json:"media_transfers,omitempty" doc:"This server records media sent outside a playback session, and GET /admin/media-transfers lists it"`
	AdaptationReasonValues    []string `json:"adaptation_reason_values" doc:"Every adaptation_reasons value this server emits, in the order it reports them. A later server may add values."`
}

const opListAdminPlaybackSessions = "listAdminPlaybackSessions"

func registerAdminPlaybackSessions(reg *Registry) {
	cursors := NewCursors(reg.deps.CursorSecret)
	op := func(path, id, summary string) Operation {
		return Operation{Operation: humaOp("GET", Prefix+"/admin/sessions"+path, id, "admin", summary), Class: ClassActingAdmin, ServiceBacked: true}
	}
	Register(reg, op("/capabilities", "getAdminPlaybackSessionCapabilities", "Discover live playback observation features and supported row fields on this server."), func(_ context.Context, _ *CapabilityInput) (*AdminPlaybackSessionCapabilitiesOutput, error) {
		out := new(AdminPlaybackSessionCapabilitiesOutput)
		out.Body.Available = reg.deps.AdminPlaybackSessions != nil && reg.deps.AdminPlaybackSessions.AdminPlaybackSessionsAvailable()
		out.Body.UserFilter = out.Body.Available
		out.Body.Summary = out.Body.Available
		out.Body.NodeObservations = reg.deps.AdminNodeSessions != nil && reg.deps.AdminNodeSessions.Available()
		f := handlers.AdminPlaybackSessionFeatures()
		out.Body.EffectivePlayMethod = f.EffectivePlayMethod
		out.Body.EffectivePlayMethodValues = make([]string, len(f.EffectivePlayMethodValues))
		for i, method := range f.EffectivePlayMethodValues {
			out.Body.EffectivePlayMethodValues[i] = nativeEffectivePlayMethod(method)
		}
		out.Body.IsJellyfinClient = f.IsJellyfinClient
		out.Body.TranscodeHWAccel = f.TranscodeHWAccel
		out.Body.ToneMapMode = f.ToneMapMode
		out.Body.ToneMapModeValues = f.ToneMapModeValues
		out.Body.ClientBuild = f.ClientBuild
		out.Body.ClientChannel = f.ClientChannel
		out.Body.TargetAudioChannels = f.TargetAudioChannels
		out.Body.NodeRouting = f.NodeRouting
		out.Body.NetworkAccessRoute = true
		out.Body.StreamLocation = true
		out.Body.MediaTransport = true
		out.Body.OutputFormat = true
		out.Body.SourceVideoHeight = true
		out.Body.DeviceIdentity = true
		out.Body.PositionUpdatedAt = true
		out.Body.AdaptationReasons = true
		out.Body.Subtitle = true
		out.Body.AdaptationReasonValues = slices.Clone(playback.AdaptationReasons)
		out.Body.LifecycleEvents = out.Body.Available && reg.deps.PlaybackLifecycleEvents
		out.Body.Egress = out.Body.Available && reg.deps.AdminSessionEgress != nil
		out.Body.MediaTransfers = reg.deps.AdminMediaTransfers != nil
		return out, nil
	})
	Register(reg, op("", opListAdminPlaybackSessions, "Read live playback observations; these do not confer control authority. Pagination bounds the SQL source and response using session identity."), func(ctx context.Context, in *AdminPlaybackSessionsInput) (*AdminPlaybackSessionsOutput, error) {
		if reg.deps.AdminPlaybackSessions == nil || !reg.deps.AdminPlaybackSessions.AdminPlaybackSessionsAvailable() {
			return nil, unavailable("administrator playback sessions")
		}
		query, p := adminSessionQuery(in.UserID)
		if p != nil {
			return nil, p
		}
		filter := strconv.Itoa(in.Limit)
		if query.UserID > 0 {
			filter += "/" + strconv.Itoa(query.UserID)
		}
		const sessionSort = "session_id"
		scope := CursorScope{OperationID: opListAdminPlaybackSessions, Security: strconv.Itoa(claimsFrom(ctx).UserID) + "/" + profileFrom(ctx), Filter: filter, Sort: sessionSort, Tiebreaker: sessionSort}
		var after string
		if in.Cursor != "" {
			if p := cursors.Decode(scope, in.Cursor, &after); p != nil {
				return nil, p
			}
		}
		rows, err := reg.deps.AdminPlaybackSessions.ReadAdminPlaybackSessions(ctx, query, after, in.Limit)
		if err != nil {
			return nil, serviceProblem(err)
		}

		items := make([]AdminPlaybackSession, 0, in.Limit)
		next := ""
		for _, row := range rows {
			if len(items) == in.Limit {
				next, err = cursors.Encode(scope, items[len(items)-1].SessionID)
				if err != nil {
					return nil, serviceProblem(err)
				}
				break
			}
			items = append(items, adminPlaybackSessionOf(row))
		}
		if in.IncludeEgress && len(items) > 0 && reg.deps.AdminSessionEgress != nil {
			addAdminSessionEgress(ctx, reg.deps.AdminSessionEgress, items)
		}
		return &AdminPlaybackSessionsOutput{Body: Paginated(items, next)}, nil
	})
	summary := op("/summary", "getAdminPlaybackSummary", "Read a bounded sample and total count of live playback observations without session identifiers or diagnostic metadata.")
	summary.Description = "Read a bounded sample and total count of live playback observations, optionally filtered by account, without session identifiers or diagnostic metadata."
	Register(reg, summary, func(ctx context.Context, in *AdminPlaybackSummaryInput) (*AdminPlaybackSummaryOutput, error) {
		if reg.deps.AdminPlaybackSessions == nil || !reg.deps.AdminPlaybackSessions.AdminPlaybackSessionsAvailable() {
			return nil, unavailable("administrator playback sessions")
		}
		query, p := adminSessionQuery(in.UserID)
		if p != nil {
			return nil, p
		}
		rows, count, err := reg.deps.AdminPlaybackSessions.ReadAdminPlaybackSummary(ctx, query, in.Limit)
		if err != nil {
			return nil, serviceProblem(err)
		}
		out := new(AdminPlaybackSummaryOutput)
		out.Body.Count = count
		out.Body.Items = make([]AdminPlaybackSummaryItem, 0, len(rows))
		for _, row := range rows {
			out.Body.Items = append(out.Body.Items, AdminPlaybackSummaryItem{
				UserID: IDFromInt(int64(row.UserID)), MediaTitle: row.MediaTitle, MediaType: row.MediaType,
				SeriesTitle: row.SeriesTitle, SeasonNumber: row.SeasonNumber,
				EpisodeNumber: row.EpisodeNumber, IsPaused: row.IsPaused,
			})
		}
		return out, nil
	})
}

// addAdminSessionEgress fills egress on the rows the merged telemetry view can
// vouch for. Egress is omitted, never zero, when the count is unknown: no view
// yet, a failed refresh (the cache serves the last good view, whose counters a
// client would diff against newer ones), a session whose routes were capped or
// whose counting server's clock runs ahead, a session telemetry has no record
// of, or, when telemetry is local to this process, a session a proxy node
// served, whose bytes the view cannot see.
//
// A stale or missing publisher does not blank the list: it drops out of each
// session it served, which changes that session's series. A view served stale
// only because a rebuild is in flight still counts: each row's measured_at
// comes from the publishers, so a client diffs it correctly.
func addAdminSessionEgress(ctx context.Context, source AdminSessionEgressService, items []AdminPlaybackSession) {
	view, status := source.SessionEgress(ctx)
	if !status.Available || status.LastError != "" {
		return
	}
	for i := range items {
		egress, ok := view.Sessions[items[i].SessionID]
		if !ok || egress.Degraded || (!view.Distributed && items[i].RoutingEgressNodeID != nil) {
			continue
		}
		items[i].Egress = &AdminPlaybackSessionEgress{Bytes: egress.Bytes, MeasuredAt: NewInstant(egress.MeasuredAt), Series: egress.Series}
	}
}

// A fixed projection keeps diagnostic identifiers and network details out of summary credentials.
type AdminPlaybackSummaryItem struct {
	UserID        ID     `json:"user_id"`
	MediaTitle    string `json:"media_title" doc:"Episode or item title, as the session row names it"`
	MediaType     string `json:"media_type" doc:"episode, or the catalog item type; empty when unknown"`
	SeriesTitle   string `json:"series_title,omitempty" doc:"Series title for an episode; absent otherwise"`
	SeasonNumber  *int   `json:"season_number,omitempty"`
	EpisodeNumber *int   `json:"episode_number,omitempty"`
	IsPaused      bool   `json:"is_paused"`
}
type AdminPlaybackSummaryInput struct {
	UserID ID  `query:"user_id" doc:"Only live observations belonging to this login account; omitted means all accounts"`
	Limit  int `query:"limit" minimum:"1" maximum:"100" default:"20" doc:"Maximum sample size; count includes all matching observations"`
}
type AdminPlaybackSummaryOutput struct {
	Body struct {
		Count int                        `json:"count" minimum:"0"`
		Items []AdminPlaybackSummaryItem `json:"items" maxItems:"100" doc:"Most recently started matching observations; no pagination"`
	}
}

func adminSessionQuery(userID ID) (handlers.PlaybackSessionsQuery, *Problem) {
	query := handlers.PlaybackSessionsQuery{}
	if userID != "" {
		id, err := strconv.Atoi(string(userID))
		if err != nil || id < 1 {
			return query, NewProblem(TypeValidationFailed, "Invalid playback account filter.")
		}
		query.UserID = id
	}
	return query, nil
}

func (c AdminPlaybackSessionCapabilitiesOutputBody) capabilityState() string {
	return configuredCapabilityState(c.Available)
}
