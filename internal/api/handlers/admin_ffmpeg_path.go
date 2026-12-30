package handlers

import (
	"context"
	"strings"

	"github.com/Silo-Server/silo-server/internal/playback"
)

const ffmpegPathKey = "playback.ffmpeg_path"

// checkFFmpegPathSave refuses a save that changes the FFmpeg path to one with
// no executable on this server. It never starts the file, and it cannot see
// the other servers and transcode nodes that share the setting. A save that
// leaves the path as it is checks nothing, so a path that has since gone
// missing does not block the rest of the page. It runs before the save takes
// the settings lock, because the path can be on network storage.
func (h *AdminHandler) checkFFmpegPathSave(ctx context.Context, changes map[string]string, field string) error {
	value, ok := changes[ffmpegPathKey]
	if !ok {
		return nil
	}
	stored, err := h.SettingsRepo.GetAll(ctx)
	if err != nil {
		return err
	}
	path := strings.TrimSpace(value)
	if path == strings.TrimSpace(h.effectiveAdminSettings(stored)[ffmpegPathKey]) {
		return nil
	}
	if playback.CheckFFmpegPath(path) != nil {
		return fieldError(field, "There is no FFmpeg this server can run at "+path+". Install it there on every server and transcode node, or leave the path blank.")
	}
	return nil
}
