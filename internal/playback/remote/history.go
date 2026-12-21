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
		out := remotehistory.Output{SessionID: d.SessionID, Writer: d.GroupID == "" || d.Leader}
		if !out.Writer {
			out.Follows = r.followed(d)
		}
		for _, op := range r.Operations {
			cmd, ok := op.Commands[d.ID]
			if !ok {
				continue
			}
			switch cmd.Action {
			case commandYield:
				// Giving way to the next episode finishes this one.
				out.Yielding = op.Request.Action == actionMove
			case commandStop:
				out.Finishing = op.Request.Action == actionStopAll && out.Writer
			case commandStart, commandRestore:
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
		if lead.Leader && lead.GroupID == d.GroupID && lead.ContentID == d.ContentID {
			return lead.SessionID
		}
	}
	return ""
}
