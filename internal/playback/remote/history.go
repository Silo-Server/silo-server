package remote

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/playback/remotehistory"
)

// Change writers and publish the commands they follow in one transaction.
func (r *room) history(ctx context.Context, tx pgx.Tx, a Actor) error {
	var outputs []remotehistory.Output
	var starts []remotehistory.Start
	for _, d := range r.Devices {
		if d.ChannelID != "" {
			continue // Live TV keeps its own history.
		}
		out := remotehistory.Output{SessionID: d.SessionID, Writer: d.GroupID == "" || d.Leader}
		if d.Unconfirmed {
			// It never showed a frame. The others finish the viewing.
			out.SessionID = ""
		}
		if !out.Writer {
			out.Follows = r.followed(d)
		}
		for _, op := range r.Operations {
			cmd, ok := op.Commands[d.ID]
			if !ok {
				continue
			}
			// The screen can replace its player before it answers. Nobody
			// asked the new one to stop.
			asked := cmd.SessionID == d.SessionID
			switch cmd.Action {
			case commandYield:
				// Giving way to the next episode finishes this one.
				out.Yielding = asked && op.Request.Action == actionMove
			case commandStop:
				out.Finishing = asked && op.Request.Action == actionStopAll && out.Writer
			case commandStart, commandRestore:
				if op.Request.Action == actionLaunch || cmd.ChannelID != "" {
					break // A viewing of its own, like any other start.
				}
				starts = append(starts, remotehistory.Start{AttemptID: cmd.PlaybackAttemptID, SourceSessionID: op.Request.SessionID})
			}
		}
		if out.SessionID != "" {
			outputs = append(outputs, out)
		}
	}
	return remotehistory.Sync(ctx, tx, a.UserID, a.ProfileID, outputs, starts)
}

func (r *room) followed(d *device) string {
	for _, lead := range r.Devices {
		if lead.Leader && lead.GroupID == d.GroupID && lead.title().is(d.title()) {
			return lead.SessionID
		}
	}
	return ""
}
