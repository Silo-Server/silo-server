package handlers

import (
	"strings"

	"github.com/Silo-Server/silo-server/internal/playback"
)

// Older sessions lack a stored compatibility origin. Use the client name or
// user agent for those rows, excluding generic browser markers shared with
// the Silo web player.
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

// isJellyfinEcosystemClient reports whether the session's client metadata
// matches a known Jellyfin-ecosystem client. This heuristic remains a fallback
// for rows created before compat-origin identity was persisted.
func isJellyfinEcosystemClient(clientName, userAgent string) bool {
	// An approved name or user agent can contain a Jellyfin client name.
	// The server knows the play came from a grant.
	if playback.IsGrantedAppClientName(clientName) {
		return false
	}
	for _, value := range []string{clientName, userAgent} {
		value = strings.ToLower(strings.TrimSpace(value))
		if value == "" {
			continue
		}
		for _, token := range jellyfinClientTokens {
			if strings.Contains(value, token) {
				return true
			}
		}
	}
	return false
}
