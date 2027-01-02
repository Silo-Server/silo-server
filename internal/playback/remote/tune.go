package remote

import "slices"

// A tune changes the channel on every screen of a group. A playlist can be
// limited to one connection, which the rooms hold while they are on the old
// channel, so it takes three steps:
//
//  1. Every room but the source stops.
//  2. The source changes channel the way its own app does, which goes back to
//     the old channel when the new one is refused.
//  3. The rooms start what the source plays then.
//
// Step 1 dissolves the group, so the rooms stay in Members. A newer tune takes
// them over and starts again with its own channel.
//
// Nothing waits for a source that is opening a channel. A newer tune or a stop
// replaces the command, and names the viewing the server knows of, because the
// replaced one may have changed the channel, failed or never arrived. Opening
// remembers what it may have led to until the screen says what it plays.

// viewing is one channel on one screen.
type viewing struct {
	SessionID string
	ChannelID string
	Channel   *Channel `json:",omitempty"`
}

// mayOpen remembers the viewing of a channel change nobody confirmed.
func (d *device) mayOpen(v viewing) {
	d.Opening = append(d.Opening, v)
	d.Opening = d.Opening[max(0, len(d.Opening)-maxOpening):]
}

// opening finds a viewing by its ID among those a replaced tune led to.
func (d *device) opening(session string) (viewing, bool) {
	i := slices.IndexFunc(d.Opening, func(v viewing) bool { return v.SessionID == session })
	if i < 0 {
		return viewing{}, false
	}
	return d.Opening[i], true
}

// turnsTo records the viewing a screen turned out to play.
func (r *room) turnsTo(d *device, v viewing, now int64) {
	r.detach(d, now)
	d.Was = nil
	d.RemotePlayback = RemotePlayback{SessionID: v.SessionID, ChannelID: v.ChannelID}
	d.SampleMS = now
	d.show(v.Channel)
}

// tuning returns the channel change that has not reached its third step.
func (r *room) tuning(id string) *operation {
	for _, op := range r.Operations {
		if op.State.Status == statusPending && op.changingChannel() && slices.Contains(op.Members, id) {
			return op
		}
	}
	return nil
}

func (op *operation) changingChannel() bool {
	return op.Request.Action == actionTune && !op.fansOut()
}

// takeOver ends a channel change that a newer request replaces. Rooms go on
// stopping, and the source gets another command instead of the one it has.
func (r *room) takeOver(op, prev *operation, now int64) {
	op.Members = slices.DeleteFunc(op.Members, func(id string) bool {
		return prev.Commands[id].ID != "" && !slices.Contains(prev.Members, id)
	})
	for _, id := range prev.Members {
		if !slices.Contains(op.Members, id) {
			op.Members = append(op.Members, id)
		}
	}
	// Every stop goes on, also of a room that is not to start again.
	op.Commands = make(map[string]RemoteCommand)
	for id, cmd := range prev.Commands {
		if cmd.Action == commandStop {
			op.Commands[id] = cmd
		} else if d := r.Devices[id]; d != nil {
			d.mayOpen(viewing{cmd.PlaybackAttemptID, cmd.ChannelID, prev.Channel})
		}
	}
	prev.finish(reasonCanceled, now)
}

// leaveTunes takes a screen out of the channel changes it is in, because its
// viewer started something else on it or it is gone. What is asked of it from
// then on is no business of theirs. A room that was to start again is named.
func (r *room) leaveTunes(d *device) {
	for _, op := range r.Operations {
		if op.State.Status != statusPending || op.Request.Action != actionTune || !slices.Contains(op.Members, d.ID) {
			continue
		}
		if source, _ := op.source(); op.changingChannel() && d.ID != source {
			op.leaveOut(d)
		}
		if op.Commands[d.ID].ID == "" {
			op.Members = slices.DeleteFunc(op.Members, func(id string) bool { return id == d.ID })
		}
	}
}

// stopChange is a remove or an only while the channel changes. Without its
// source the change is over, and the rooms it has stopped stay off. Keeping the
// source alone only means that they do not start again.
func (r *room) stopChange(op, change *operation, now int64) error {
	source, _ := change.source()
	targets := op.Request.TargetIDs
	if len(targets) == 0 || slices.ContainsFunc(targets, func(id string) bool { return !slices.Contains(change.Members, id) }) {
		return ErrInvalid
	}
	named := slices.Contains(targets, source)
	switch {
	case !named:
		return ErrConflict
	case op.Request.Action == actionOnly && len(targets) != 1:
		return ErrInvalid
	case op.Request.Action == actionOnly:
		change.Members = targets
		op.finish("", now)
	default:
		r.takeOver(op, change, now)
		r.stopRest(op, now)
	}
	return nil
}

// stopRest stops the members of a request that are not stopping already.
func (r *room) stopRest(op *operation, now int64) {
	taken := op.Commands
	left := slices.DeleteFunc(slices.Clone(op.Members), func(id string) bool {
		return r.stopping(id) || taken[id].ID != "" || r.Devices[id] == nil || r.Devices[id].SessionID == ""
	})
	r.dispatch(op, commandStop, left, now)
	op.keep(taken)
	if len(op.Commands) == 0 {
		op.finish("", now)
	}
}

// keep restores the commands taken over after a dispatch for the rest.
func (op *operation) keep(taken map[string]RemoteCommand) {
	for id, cmd := range taken {
		op.Commands[id] = cmd
		op.Deadline = max(op.Deadline, cmd.ExpiresAtMS)
	}
}

// beginTune stops the rooms. Members holds them and the source.
func (r *room) beginTune(op *operation, src *device, now int64) {
	op.Members = slices.DeleteFunc(op.Members, r.stopping)
	taken := op.Commands
	playing := slices.DeleteFunc(slices.Clone(op.Members), func(id string) bool {
		return id == src.ID || taken[id].ID != "" || r.Devices[id] == nil || r.Devices[id].SessionID == ""
	})
	r.dispatch(op, commandStop, playing, now)
	op.keep(taken)
	if len(op.Commands) == 0 {
		r.tuneSource(op, now)
	}
}

// tuneSource is the second step.
func (r *room) tuneSource(op *operation, now int64) {
	src := r.playing(op)
	switch {
	case src == nil || src.Until <= now:
		r.endTune(op, reasonSourceChanged, now)
	case src.ChannelID == op.Request.ChannelID && len(src.Opening) == 0:
		r.startRooms(op, src, now)
	default:
		r.release(src.ID, op, now)
		r.dispatch(op, commandTune, []string{src.ID}, now)
	}
}

// startRooms is the third step. The rooms join the source on what it plays.
func (r *room) startRooms(op *operation, src *device, now int64) {
	op.Playback, op.Channel = RemotePlayback{ChannelID: src.ChannelID}, src.channel()
	op.Joined = 1 // The source.
	src.Was = nil // They meet in a new group. Others may still be leaving the old one.
	r.dispatch(op, commandStart, nil, now)
	for _, id := range slices.Clone(op.Members) {
		switch d := r.Devices[id]; {
		case id == src.ID:
		case d == nil || d.Until <= now:
			r.skip(op, id, reasonTimeout)
		case d.SessionID != "" || r.busy(id) || !d.Channels:
			r.skip(op, id, statusFailed)
		default:
			r.issue(op, commandStart, id, now)
		}
	}
	op.settle(now)
}

// tuned takes the source's answer: started on the new channel, or failed with
// the session of what it plays, and without one if it plays nothing. It can
// have gone back to a channel that a replaced tune had already opened.
func (r *room) tuned(op *operation, cmd RemoteCommand, d *device, resp ResponseRequest, reason string, now int64) {
	delete(op.Commands, d.ID)
	before, known := d.opening(resp.SessionID)
	switch {
	case resp.Result == resultStarted:
		r.turnsTo(d, viewing{cmd.PlaybackAttemptID, cmd.ChannelID, op.Channel}, now)
	case known:
		r.turnsTo(d, before, now)
	case resp.SessionID == "":
		r.detach(d, now)
		d.Was = nil
		r.endTune(op, reason, now)
		return
	}
	d.Opening = nil
	op.From = &origin{d.ID, d.SessionID}
	if d.ChannelID != op.Request.ChannelID {
		op.Refused = reason
	}
	r.startRooms(op, d, now)
}

// tuneLost settles a channel change the source never answered. Its latest sync
// says what it plays. If that is nothing it may still be opening a channel, and
// has to stop. The stop names the viewing it changed from, which it accepts
// whichever of the changes it received.
func (r *room) tuneLost(op *operation, cmd RemoteCommand, d *device, now int64) {
	lost := ResponseRequest{CommandID: cmd.ID, Result: statusFailed, Reason: reasonTimeout}
	before, turned := d.turned()
	switch {
	case d.reports(cmd.PlaybackAttemptID, cmd.ChannelID):
		lost.Result, lost.Reason, lost.SessionID = resultStarted, "", cmd.PlaybackAttemptID
		r.assume(d.ID, lost, now)
	case turned:
		lost.SessionID = before.SessionID
		r.assume(d.ID, lost, now)
	case d.reports(cmd.SessionID, d.ChannelID) && d.heard():
		lost.SessionID = cmd.SessionID
		r.assume(d.ID, lost, now)
	default:
		delete(op.Commands, d.ID)
		d.mayOpen(viewing{cmd.PlaybackAttemptID, cmd.ChannelID, op.Channel})
		d.Unconfirmed = true // Nothing but the stop is left for it.
		r.sendStop(d, now)
		r.endTune(op, reasonTimeout, now)
		r.Revision++
	}
}

// turned returns the viewing of a replaced tune that the latest sync named. One
// from before the screen had the newer command can be out of date.
func (d *device) turned() (viewing, bool) {
	if !d.heard() {
		return viewing{}, false
	}
	v, ok := d.opening(d.Seen.SessionID)
	return v, ok && v.ChannelID == d.Seen.ChannelID
}

// stopLost records what a screen plays that did not confirm its stop.
func (r *room) stopLost(d *device, now int64) {
	if v, ok := d.turned(); ok {
		r.turnsTo(d, v, now)
		r.Revision++
		d.Settled = r.Revision
	}
	d.Opening = nil
}

// dropRoom goes on without a room that did not confirm its stop. It is out of
// the group and may play on by itself.
func (r *room) dropRoom(op *operation, id, reason string, now int64) {
	r.skip(op, id, reason)
	op.Members = slices.DeleteFunc(op.Members, func(other string) bool { return other == id })
	if d := r.Devices[id]; d != nil && d.GroupID != "" {
		playing, channel, unconfirmed := d.RemotePlayback, d.channel(), d.Unconfirmed
		r.detach(d, now)
		d.Was = nil // It does not come back by itself.
		d.RemotePlayback, d.Unconfirmed = playing, unconfirmed
		d.show(channel)
	}
	if len(op.Commands) == 0 {
		r.tuneSource(op, now)
	}
}

// endTune gives up, and names the screens it leaves dark.
func (r *room) endTune(op *operation, reason string, now int64) {
	for _, id := range op.Members {
		if d := r.Devices[id]; d != nil && (d.SessionID == "" || d.Unconfirmed) {
			r.skip(op, id, reason)
		}
	}
	op.finish(reason, now)
}
