package remote

import (
	"cmp"
	"maps"
	"slices"
)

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

// named returns the channel with this ID. A command can outlast the request it
// was for.
func (op *operation) named(id string) *Channel {
	for _, channel := range []*Channel{op.Channel, op.Replaced} {
		if channel != nil && channel.ID == id {
			return channel
		}
	}
	return nil
}

// takeOver continues a channel change under a newer request. The screens go on
// with the commands they have, and what they answer leads to the next step. A
// room whose viewer started something else meanwhile is not one of them.
func (r *room) takeOver(op, prev *operation, now int64) {
	for _, id := range prev.Members {
		d := r.Devices[id]
		waits := d != nil && d.SessionID == "" || prev.Commands[id].ID != ""
		if waits && !slices.Contains(op.Members, id) {
			op.Members = append(op.Members, id)
		}
	}
	for _, cmd := range prev.Commands {
		if cmd.Action == commandTune {
			op.Replaced = prev.named(cmd.ChannelID)
		}
	}
	op.Group = cmp.Or(op.Group, prev.Group)
	op.Commands = maps.Clone(prev.Commands)
	prev.finish(reasonCanceled, now)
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
	op.Group = cmp.Or(op.Group, src.GroupID)
	op.Members = slices.DeleteFunc(op.Members, r.stopping)
	taken := op.Commands
	playing := slices.DeleteFunc(slices.Clone(op.Members), func(id string) bool {
		return id == src.ID || taken[id].ID != "" || r.Devices[id] == nil || r.Devices[id].SessionID == ""
	})
	r.dispatch(op, commandStop, playing, now)
	op.keep(taken)
	if taken[src.ID].Action == commandTune {
		op.Stage = commandTune // What it plays is known once it has answered.
	}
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
	case src.ChannelID == op.Request.ChannelID:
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
// the session of the old one if it plays that, and without one if it plays
// nothing.
func (r *room) tuned(op *operation, cmd RemoteCommand, d *device, resp ResponseRequest, reason string, now int64) {
	delete(op.Commands, d.ID)
	if resp.Result == resultStarted || resp.SessionID == "" {
		r.detach(d, now)
		d.Was = nil
	}
	if resp.Result == resultStarted {
		d.RemotePlayback = RemotePlayback{SessionID: cmd.PlaybackAttemptID, ChannelID: cmd.ChannelID}
		d.SampleMS = now
		d.show(op.named(cmd.ChannelID))
	}
	switch {
	case op.Request.Action == actionStopAll:
		r.stopTuned(op, d, now)
	case d.SessionID == "":
		r.endTune(op, reason, now)
	default:
		op.From = &origin{d.ID, d.SessionID}
		if cmd.ChannelID != op.Request.ChannelID {
			r.tuneSource(op, now) // A newer request came while it was changing.
			return
		}
		if resp.Result != resultStarted {
			op.Refused = reason
		}
		r.startRooms(op, d, now)
	}
}

// stopTuned goes on with Stop Everywhere once the source has answered a channel
// change that was under way.
func (r *room) stopTuned(op *operation, d *device, now int64) {
	if d.SessionID != "" {
		r.issue(op, commandStop, d.ID, now)
	} else if len(op.Commands) == 0 {
		op.finish(op.State.Reason, now)
	}
}

// tuneLost settles a channel change the source never answered. Its latest sync
// says what it plays. If that is nothing it may still be opening the channel,
// and has to stop.
func (r *room) tuneLost(op *operation, cmd RemoteCommand, d *device, now int64) {
	lost := ResponseRequest{CommandID: cmd.ID, Result: statusFailed, Reason: reasonTimeout}
	switch {
	case d.reports(cmd.PlaybackAttemptID, cmd.ChannelID):
		lost.Result, lost.Reason, lost.SessionID = resultStarted, "", cmd.PlaybackAttemptID
		r.assume(d.ID, lost, now)
	case d.reports(cmd.SessionID, d.ChannelID):
		lost.SessionID = cmd.SessionID
		r.assume(d.ID, lost, now)
	default:
		r.detach(d, now)
		r.mount(op, d.ID, now)
		delete(op.Commands, d.ID)
		r.Revision++
		if op.Request.Action == actionStopAll {
			r.stopTuned(op, d, now)
			return
		}
		r.sendStop(d, now)
		r.endTune(op, reasonTimeout, now)
	}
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
