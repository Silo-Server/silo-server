package handlers

import (
	"github.com/Silo-Server/silo-server/internal/playback"
)

// presetLocalRegistryV3 pins the handler's local transformation registry so
// tests never probe the machine's real ffmpeg.
func presetLocalRegistryV3(h *PlaybackHandler, registry *playback.TransformationRegistryV3) {
	h.v3Registry = registry
}
