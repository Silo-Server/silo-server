package nodee2e

import (
	"strings"

	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// hlsCard is the grant the core writes for a /stream/v3 HLS transcode that
// runs on the worker under transportID and egresses through proxy egress.
func (c *cluster) hlsCard(sessionID, transportID string, egress int) playback.RecipeCard {
	return playback.RecipeCard{
		SessionID: sessionID, UserID: userID, ProfileID: profileID, MediaFileID: mediaFileID,
		PlayMethod: playback.PlayTranscode, InputPath: c.media,
		TranscodeNodeURL: c.worker.url(), TranscodeTransportID: transportID,
		RoutingWorkload: string(noderouting.WorkloadVideoTranscode), RoutingExecution: string(noderouting.ExecutionTranscode),
		RoutingExecutionNodeID: workerID,
		RoutingEgress:          string(noderouting.EgressProxy), RoutingEgressNodeID: egress,
	}
}

// playlistEntries is the URIs a media playlist lists, tags excepted.
func playlistEntries(playlist string) []string {
	var entries []string
	for line := range strings.SplitSeq(playlist, "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			entries = append(entries, line)
		}
	}
	return entries
}

// segmentURL is where a viewer fetches entry, as its player resolves the
// playlist's relative URI against the playlist's own URL.
func segmentURL(base, entry string) string {
	if strings.HasPrefix(entry, "http://") || strings.HasPrefix(entry, "https://") {
		return entry
	}
	if strings.HasPrefix(entry, "/") {
		scheme, rest, _ := strings.Cut(base, "://")
		host, _, _ := strings.Cut(rest, "/")
		return scheme + "://" + host + entry
	}
	return base + "/" + entry
}
