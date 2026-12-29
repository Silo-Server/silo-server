package main

import (
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/worker"
)

// buildLiveSessionSyncs builds the live admin snapshot for a node. A play the
// client reported stopped without an ID that could end it stays out of the
// snapshot, while its session keeps its pause state and idle grace (#1454).
func buildLiveSessionSyncs(sessions []*playback.Session, reportingNode string) []worker.SessionSync {
	syncs := make([]worker.SessionSync, 0, len(sessions))
	for _, s := range sessions {
		if s == nil || s.StopReported || s.PreparingParty {
			continue
		}
		syncs = append(syncs, buildLiveSessionSync(s, reportingNode))
	}
	return syncs
}

// buildLiveSessionSync converts an in-memory playback session into the shared
// live admin session snapshot. For live admin views, play_method tracks the
// current transport method rather than the preserved semantic/base method used
// by player-facing responses and playback history.
func buildLiveSessionSync(s *playback.Session, reportingNode string) worker.SessionSync {
	if s == nil {
		return worker.SessionSync{ReportingNode: reportingNode}
	}

	return worker.SessionSync{
		SessionID:               s.ID,
		UserID:                  s.UserID,
		ProfileID:               s.ProfileID,
		MediaFileID:             s.MediaFileID,
		RequestedMediaFileID:    s.RequestedMediaFileID,
		PlayMethod:              string(s.PlayMethod),
		PlanID:                  s.PlanID,
		ReportingNode:           reportingNode,
		ClientIP:                s.ClientIP,
		StreamLocation:          s.StreamLocation,
		ClientName:              s.ClientName,
		ClientVersion:           s.ClientVersion,
		ClientBuild:             s.ClientBuild,
		ClientChannel:           s.ClientChannel,
		ClientUserAgent:         s.ClientUserAgent,
		DeviceID:                s.DeviceID,
		DevicePlatform:          s.DevicePlatform,
		Origin:                  s.Origin,
		AudioTrackIndex:         s.AudioTrackIndex,
		TranscodeAudio:          s.TranscodeAudio,
		StreamBitrateKbps:       s.StreamBitrateKbps,
		TranscodeNodeURL:        s.TranscodeNodeURL,
		TargetResolution:        s.TargetResolution,
		TargetVideoCodec:        s.TargetVideoCodec,
		OutputContainer:         s.OutputContainer,
		OutputProtocol:          s.OutputProtocol,
		TargetAudioCodec:        s.TargetAudioCodec,
		TargetAudioChannels:     s.TargetAudioChannels,
		TargetBitrateKbps:       s.TargetBitrateKbps,
		TranscodeHWAccel:        s.TranscodeHWAccel,
		ToneMapMode:             string(s.ToneMapMode),
		AdaptationReasons:       s.AdaptationReasons,
		Subtitle:                s.Subtitle,
		RoutingNetworkProvider:  s.RoutingNetworkProvider,
		MediaTransport:          s.MediaTransport,
		RoutingWorkload:         s.RoutingWorkload,
		RoutingExecution:        s.RoutingExecution,
		RoutingExecutionNodeID:  s.RoutingExecutionNodeID,
		RoutingExecutionNodeURL: s.RoutingExecutionNodeURL,
		RoutingEgress:           s.RoutingEgress,
		RoutingEgressNodeID:     s.RoutingEgressNodeID,
		RoutingEgressNodeURL:    s.RoutingEgressNodeURL,
		StartedAt:               s.StartedAt,
		UpdatedAt:               s.UpdatedAt,
		PositionSeconds:         s.Position,
		TimelineDurationSeconds: s.TimelineDuration,
		PositionUpdatedAt:       s.PositionAt,
		IsPaused:                s.IsPaused,
		HasWebSocket:            s.HasWebSocket,
		IsJellyfinCompat:        s.IsJellyfinCompat,
		Watch:                   playback.WatchTimeJSON(s.Watch),
	}
}
