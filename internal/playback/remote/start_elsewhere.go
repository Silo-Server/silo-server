package remote

import (
	"strconv"
	"strings"
	"unicode"
)

// A launch starts a title on a screen that only has the app open. Nothing
// plays yet, so there is no source to follow, to stop or to restore. The
// screen that plays checks access to the title with its own start.
func (r *room) beginLaunch(op *operation, now int64) error {
	req := op.Request
	file, err := strconv.ParseInt(req.FileID, 10, 64)
	if err != nil || file <= 0 || strconv.FormatInt(file, 10) != req.FileID || len(req.TargetIDs) != 1 || req.TargetIDs[0] == op.Owner ||
		req.SourceID != "" || req.SessionID != "" || strings.TrimSpace(req.ContentID) == "" || strings.ContainsFunc(req.ContentID, unicode.IsControl) ||
		req.SubtitlesOff && req.SubtitleTrackID != "" {
		return ErrInvalid
	}
	op.Playback = RemotePlayback{ContentID: req.ContentID, FileID: req.FileID, AudioTrackID: req.AudioTrackID, SubtitleTrackID: req.SubtitleTrackID, SubtitlesOff: req.SubtitlesOff}
	if req.Position != nil {
		op.Playback.Position = *req.Position
	}
	for _, prev := range r.Operations {
		// The viewer picked another title before the screen answered.
		if prev.State.Status == statusPending && prev.Request.Action == actionLaunch && prev.Owner == op.Owner &&
			prev.Stage == commandOffer && prev.Request.TargetIDs[0] == req.TargetIDs[0] {
			prev.finish(reasonCanceled, now)
		}
	}
	if err := r.supersede(op, now); err != nil {
		return err
	}
	if !r.targetsIdle(op, now) {
		return ErrConflict
	}
	r.invite(op, req.TargetIDs, now)
	return nil
}
