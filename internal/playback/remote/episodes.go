package remote

import (
	"context"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// A group outlives an episode. Every screen ends its session and starts
// another one, usually on its own through autoplay and a few seconds apart.
// The first to play the new episode leads. The others join when they arrive,
// or get a command to close the old episode and open the new one.

// leave takes a screen that stopped reporting out of its group, and lets
// every member find the others again if it was only between two episodes.
func (r *room) leave(d *device, now int64) {
	group := d.GroupID
	for _, op := range r.Operations {
		// The others may all be reopening, which leaves no group to be in.
		if op.State.Status == statusPending && op.Request.Action == actionNext && op.Request.SourceID == d.ID {
			group = op.Group
		}
	}
	if group != "" {
		was := &membership{GroupID: group, ContentID: d.ContentID, Until: now + episodeGapMS}
		for _, id := range r.groupMembers(d) {
			r.Devices[id].Was = was
		}
	}
	r.detach(d)
}

// follow brings the rest of the group along to the episode d now plays.
func (r *room) follow(d *device, was membership, now int64) {
	op := r.advancing(was.GroupID)
	if op != nil && op.Request.SourceID != d.ID {
		lead := r.Devices[op.Request.SourceID]
		if lead != nil && lead.Until > now && lead.SessionID == op.Request.SessionID {
			r.arrive(op, lead, d, now)
			return
		}
	}
	if op == nil {
		id := uuid.NewString()
		op = &operation{
			Request:  OperationRequest{ID: id, Action: actionNext},
			State:    RemoteOperation{ID: id, Action: actionNext, Status: statusPending},
			Commands: make(map[string]RemoteCommand),
			Replies:  make(map[string]answer),
			Group:    was.GroupID,
		}
		r.Operations = append(r.Operations, op)
	}
	delete(op.Commands, d.ID)
	op.Request.SourceID, op.Request.SessionID = d.ID, d.SessionID
	op.Playback = d.at(now)
	op.Hold = now + episodeGapMS
	op.Deadline = max(op.Deadline, op.Hold)
	op.Members = []string{d.ID}
	for id, peer := range r.Devices {
		member := peer.GroupID == was.GroupID || peer.Was != nil && peer.Was.GroupID == was.GroupID && peer.Was.Until > now
		cmd, busy := op.Commands[id]
		if id == d.ID || !member && !busy || peer.Until <= now {
			continue
		}
		op.Members = append(op.Members, id)
		switch {
		case peer.SessionID == "" && busy && cmd.Action == commandRestore:
			// Next was pressed again before this screen presented the last one.
			r.issue(op, commandRestore, id, now)
		case peer.SessionID == "":
			// It is loading an episode too, or its viewer left.
		case peer.ContentID == d.ContentID && peer.FileID == d.FileID:
			r.regroup(op, d, peer)
		default:
			r.regroup(op, d, peer)
			r.release(id, op, now)
			if !busy {
				r.issue(op, commandYield, id, now)
			}
		}
	}
}

// arrive joins a screen that reached the next episode after the leader.
func (r *room) arrive(op *operation, lead, d *device, now int64) {
	if lead.ContentID != d.ContentID || lead.FileID != d.FileID {
		// Shuffle can pick a different episode on each screen.
		r.regroup(op, lead, d)
		r.issue(op, commandYield, d.ID, now)
		return
	}
	delete(op.Commands, d.ID)
	if r.join(op, d) {
		op.Joined++
	}
	op.settle(now)
}

func (r *room) advancing(group string) *operation {
	for _, op := range r.Operations {
		if op.State.Status == statusPending && op.Request.Action == actionNext && op.Group == group {
			return op
		}
	}
	return nil
}

func (r *room) regroup(op *operation, lead, d *device) {
	for _, other := range r.Devices {
		if other.GroupID == op.Group {
			other.Leader = false
		}
	}
	lead.GroupID, lead.Leader = op.Group, true
	d.GroupID = op.Group
}

// release drops a shared control the screen has not answered. It addressed
// the episode this screen is about to leave.
func (r *room) release(id string, next *operation, now int64) {
	for _, op := range r.Operations {
		if op == next || op.State.Status != statusPending || !transport(op.Request.Action) {
			continue
		}
		delete(op.Commands, id)
		op.Waiting = slices.DeleteFunc(op.Waiting, func(other string) bool { return other == id })
		if len(op.Commands)+len(op.Waiting) == 0 {
			op.finish("", now)
		}
	}
}

func sameSeries(ctx context.Context, tx pgx.Tx, a, b string) (bool, error) {
	var same bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM episodes a JOIN episodes b USING(series_id)
		WHERE a.content_id=$1 AND b.content_id=$2 AND a.content_id<>b.content_id)`, a, b).Scan(&same)
	return same, err
}
