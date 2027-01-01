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
		was := &membership{GroupID: group, title: d.title(), Until: now + episodeGapMS}
		for _, id := range r.groupMembers(d) {
			r.Devices[id].Was = was
		}
	}
	r.detach(d, now)
}

// resume puts a screen that starts another session back in the group it
// played in until just now, unless it moved on to something unrelated.
func (r *room) resume(ctx context.Context, tx pgx.Tx, d *device, now int64) error {
	was := d.Was
	d.Was = nil
	if was == nil || was.Until <= now {
		return nil
	}
	next := r.advancing(was.GroupID)
	if was.is(d.title()) {
		if next == nil {
			if r.rejoin(d, *was, now) && d.ChannelID != "" && !r.busy(d.ID) {
				// It follows no leader, so it has to be told that the others are paused.
				r.matchTransport(&operation{}, d, now)
			}
		} else if lead := r.playing(next); lead != nil && lead != d {
			r.arrive(next, lead, d, now)
		}
		return nil
	}
	if was.ChannelID != "" || d.ChannelID != "" {
		return nil // Whoever changes channel leaves the group.
	}
	same, err := sameSeries(ctx, tx, was.ContentID, d.ContentID)
	if err != nil || !same {
		return err
	}
	// The others may have been on this episode for a while.
	if next != nil || !r.rejoin(d, *was, now) {
		r.follow(d, *was, now)
	}
	return nil
}

// belongs reports whether a screen is in a group, or was until just now and
// has not joined another since.
func (d *device) belongs(group string, now int64) bool {
	return d.GroupID == group || d.GroupID == "" && d.Was != nil && d.Was.GroupID == group && d.Was.Until > now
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
		cmd, busy := op.Commands[id]
		if id == d.ID || peer.ChannelID != "" || !busy && !peer.belongs(was.GroupID, now) || peer.Until <= now || r.outstanding(id) == commandStop {
			continue
		}
		op.Members = append(op.Members, id)
		switch {
		case peer.SessionID == "" && busy && cmd.Action == commandRestore:
			// Next was pressed again before this screen presented the last one.
			r.issue(op, commandRestore, id, now)
		case peer.SessionID == "":
			// It is loading an episode too, or its viewer left.
		case peer.title().is(d.title()):
			r.regroup(op.Group, d, peer, now)
		default:
			r.regroup(op.Group, d, peer, now)
			r.release(id, op, now)
			if !busy {
				r.issue(op, commandYield, id, now)
			}
		}
	}
}

// arrive joins a screen that reached the next episode after the leader.
func (r *room) arrive(op *operation, lead, d *device, now int64) {
	if !lead.title().is(d.title()) {
		// Shuffle can pick a different episode on each screen.
		r.regroup(op.Group, lead, d, now)
		r.release(d.ID, op, now)
		r.issue(op, commandYield, d.ID, now)
		return
	}
	delete(op.Commands, d.ID)
	if r.join(op, d, now) {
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

// regroup puts a screen in a group led by lead, or by the member that already
// leads on the same title.
func (r *room) regroup(group string, lead, d *device, now int64) {
	for _, other := range r.Devices {
		if other.GroupID != group || !other.Leader {
			continue
		}
		if other != d && other.title().is(lead.title()) {
			lead.GroupID, lead = group, other
			break
		}
		other.Leader = false
	}
	lead.GroupID, lead.Leader = group, true
	d.GroupID, d.Leader = group, false
	r.preferTV(group, now)
}

// rejoin returns a screen whose player restarted on the same title. It
// follows the others, so its own position cannot move them.
func (r *room) rejoin(d *device, was membership, now int64) bool {
	var lead *device
	for _, peer := range r.Devices {
		if peer == d || peer.Until <= now || peer.SessionID == "" || !peer.title().is(d.title()) {
			continue
		}
		if peer.belongs(was.GroupID, now) && (lead == nil || peer.Leader || !lead.Leader && peer.ID < lead.ID) {
			lead = peer
		}
	}
	if lead != nil {
		r.regroup(was.GroupID, lead, d, now)
	}
	return lead != nil
}

// release drops a shared control the screen has not answered. It addressed
// the episode this screen is about to leave.
func (r *room) release(id string, next *operation, now int64) {
	for _, op := range r.Operations {
		if op == next || op.State.Status != statusPending || !transport(op.Request.Action) {
			continue
		}
		if op.Commands[id].ID == "" && !slices.Contains(op.Waiting, id) {
			continue
		}
		delete(op.Commands, id)
		op.Waiting = slices.DeleteFunc(op.Waiting, func(other string) bool { return other == id })
		op.Missed = append(op.Missed, id)
		r.passLead(op, now)
		if len(op.Commands)+len(op.Waiting) == 0 {
			op.finish("", now)
		}
	}
}

// forget drops commands that do not fit the player a screen has now.
func (r *room) forget(d *device, session string, now int64) {
	for _, op := range r.Operations {
		switch cmd := op.Commands[d.ID]; {
		case cmd.Action == commandTune:
			// Its viewer picked something else. That player needs no stop.
			delete(op.Commands, d.ID)
			if op.Request.Action == actionTune {
				r.endTune(op, reasonSourceChanged, now)
			} else if len(op.Commands) == 0 {
				op.finish(reasonSourceChanged, now)
			}
		case cmd.Action == commandStop && cmd.SessionID != session && op.Request.Action == actionTune:
			r.dropRoom(op, d.ID, reasonSourceChanged, now)
		case cmd.Action == commandStop && cmd.SessionID != session:
			delete(op.Commands, d.ID)
			op.State.Reason = reasonSourceChanged
			if len(op.Commands) == 0 {
				op.finish(op.State.Reason, now)
			}
		case cmd.Action != commandOffer && cmd.Action != commandYield:
		case op.fansOut():
			r.skip(op, d.ID, reasonSourceChanged)
			op.settle(now)
		default:
			r.abort(op, reasonSourceChanged, now)
		}
	}
}

func sameSeries(ctx context.Context, tx pgx.Tx, a, b string) (bool, error) {
	var same bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM episodes a JOIN episodes b USING(series_id)
		WHERE a.content_id=$1 AND b.content_id=$2 AND a.content_id<>b.content_id)`, a, b).Scan(&same)
	return same, err
}
