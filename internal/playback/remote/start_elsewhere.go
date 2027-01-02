package remote

import (
	"context"
	"strconv"
	"strings"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// signInID names a device to the others for as long as it stays signed in. Its
// ID in the roster ends 45 seconds after the app closes, which is too short for
// an answer that should hold. The login identifier itself stays on the server.
func signInID(login string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("silo:remote:sign-in:"+login)).String()
}

// canLaunch refuses what no screen could report as its playback, before anyone
// is asked: extras, files in parts, and a file of another title. See playbackFor.
func canLaunch(ctx context.Context, tx pgx.Tx, req OperationRequest) error {
	var ok bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM media_files f JOIN media_items item ON item.content_id=f.content_id
  AND (item.type='movie' AND f.episode_id IS NULL OR item.type='series' AND f.episode_id IS NOT NULL)
 WHERE f.id=$1::bigint AND f.extra_id IS NULL AND coalesce(f.presentation_part_total,1)<=1
 AND ($2 IN (f.episode_id,CASE WHEN f.episode_id IS NULL THEN f.content_id END)
  OR EXISTS(SELECT FROM (`+catalog.SpannedEpisodesSQL("mf.id=f.id")+`) spanned WHERE spanned.content_id=$2)))`, req.FileID, req.ContentID).Scan(&ok)
	if err == nil && !ok {
		return ErrConflict
	}
	return err
}

// validTitle reports whether a launch names one library file or one channel.
func (req RemoteOperationRequest) validTitle() bool {
	if req.ChannelID != "" {
		return req.ContentID == "" && req.FileID == "" && req.Position == nil && req.AudioTrackID == "" && req.SubtitleTrackID == "" && !req.SubtitlesOff
	}
	file, err := strconv.ParseInt(req.FileID, 10, 64)
	return err == nil && file > 0 && strconv.FormatInt(file, 10) == req.FileID &&
		strings.TrimSpace(req.ContentID) != "" && !strings.ContainsFunc(req.ContentID, unicode.IsControl) &&
		(!req.SubtitlesOff || req.SubtitleTrackID == "")
}

// A launch starts a title on a screen that only has the app open. Nothing
// plays yet, so there is no source to follow, to stop or to restore. The
// screen that plays checks access to the title with its own start.
func (r *room) beginLaunch(op *operation, now int64) error {
	req := op.Request
	if len(req.TargetIDs) != 1 || req.TargetIDs[0] == op.Owner || req.SourceID != "" || req.SessionID != "" || !req.validTitle() {
		return ErrInvalid
	}
	op.Playback = RemotePlayback{ChannelID: req.ChannelID, ContentID: req.ContentID, FileID: req.FileID, AudioTrackID: req.AudioTrackID, SubtitleTrackID: req.SubtitleTrackID, SubtitlesOff: req.SubtitlesOff}
	if req.Position != nil {
		op.Playback.Position = *req.Position
	}
	for _, prev := range r.Operations {
		// The viewer picked another title or screen before anyone answered. A
		// late yes must not start the first one as well.
		if prev.State.Status == statusPending && prev.Request.Action == actionLaunch && prev.Owner == op.Owner && prev.Stage == commandOffer {
			prev.finish(reasonCanceled, now)
		}
	}
	free, busy := r.split(op.Owner, req.TargetIDs)
	if err := r.supersede(op, free, now); err != nil {
		return err
	}
	if !r.idle(free, now) || req.ChannelID != "" && !r.playChannels(free) {
		return ErrConflict
	}
	r.invite(op, free, now)
	r.refuse(op, busy, now)
	return nil
}
