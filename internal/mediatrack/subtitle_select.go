package mediatrack

import (
	"strings"

	"github.com/Silo-Server/silo-server/internal/models"
)

// IsCommentarySubtitle reports whether the track's title names a commentary
// track, by the rule IsCommentaryTrack applies to audio.
func IsCommentarySubtitle(track models.SubtitleTrack) bool {
	return namesCommentary(track.Title, track.EmbeddedTitle)
}

// IsCommentaryExternal reports whether the sidecar's title names a commentary
// track, by the rule IsCommentaryTrack applies to audio.
func IsCommentaryExternal(sub models.ExternalSubtitle) bool {
	return namesCommentary(sub.Title, sub.EmbeddedTitle)
}

func namesCommentary(title, embeddedTitle string) bool {
	return strings.Contains(strings.ToLower(title+" "+embeddedTitle), "comment")
}
