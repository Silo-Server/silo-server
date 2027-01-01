package remote

import (
	"fmt"
	"maps"
	"slices"

	"github.com/google/uuid"
)

// A TV channel has no playback attempt, file or position to read back. The
// session_id of a screen on a channel is its viewing ID: one channel on one
// screen, kept across programs. What the screens say is all there is, so their
// replies drive each step, and a lost one is settled by the latest sync.

// ErrChannelNotFound means the profile cannot see the channel a request names.
var ErrChannelNotFound = fmt.Errorf("remote channel: %w", ErrNotFound)

const featureChannels = "channels"

// Channel is a channel as the acting profile sees it. The API layer reads it
// before a request reaches the roster, which is locked while it changes.
type Channel struct {
	ID     string
	Name   string
	Number string `json:",omitempty"`
}

// title is what a screen plays: a movie or an episode, or a channel.
type title struct {
	ContentID string
	ChannelID string `json:",omitempty"`
}

func (p RemotePlayback) title() title { return title{p.ContentID, p.ChannelID} }

// is reports whether both are the same title. Nothing is never the same.
func (t title) is(other title) bool { return t == other && t != title{} }

// visible reports whether the API layer found the channel for this profile.
func visible(id string, channel *Channel) bool {
	return id == "" || channel != nil && channel.ID == id
}

// validChannel refuses what a channel does not have: a title, a position on a
// shared clock and tracks. An app that plays channels lists the feature.
func (req RemoteSyncRequest) validChannel() bool {
	return req.ChannelID == "" || slices.Contains(req.Features, featureChannels) && canonical(req.SessionID) && req.ContentID == "" && req.Position == 0 && req.SampledAtMS == 0 &&
		req.AudioTrackID == "" && req.SubtitleTrackID == "" && !req.SubtitlesOff
}

func (d *device) channel() *Channel {
	if d.ChannelID == "" {
		return nil
	}
	return &Channel{d.ChannelID, d.ChannelName, d.ChannelNumber}
}

// show names the channel a screen plays. Nil leaves it without one.
func (d *device) show(channel *Channel) {
	if channel == nil {
		channel = &Channel{}
	}
	d.ChannelName, d.ChannelNumber = channel.Name, channel.Number
}

// visibleTo hides channels from a device whose app does not know them. To it
// a screen on a channel is idle.
func (d RemoteDevice) visibleTo(self *device) RemoteDevice {
	switch {
	case self != nil && self.Channels:
		return d
	case d.ChannelID != "":
		return RemoteDevice{ID: d.ID, Name: d.Name, Platform: d.Platform}
	}
	d.Channels = false
	return d
}

// split sets aside the screens on a channel that the asking app was shown as
// idle. They are busy, which is no conflict that app could understand.
func (r *room) split(owner string, targets []string) (free, busy []string) {
	self := r.Devices[owner]
	for _, id := range targets {
		if d := r.Devices[id]; d != nil && d.ChannelID != "" && (self == nil || !self.Channels) {
			busy = append(busy, id)
		} else {
			free = append(free, id)
		}
	}
	return free, busy
}

// refuse answers for screens the way a busy TV does.
func (r *room) refuse(op *operation, busy []string, now int64) {
	for _, id := range busy {
		r.skip(op, id, statusFailed)
	}
	if len(busy) > 0 {
		op.settle(now)
	}
}

// playChannels reports whether all these screens can be told to play a channel.
func (r *room) playChannels(ids []string) bool {
	return !slices.ContainsFunc(ids, func(id string) bool { return r.Devices[id] == nil || !r.Devices[id].Channels })
}

// reports tells whether the latest sync since the command named this viewing.
// Its ID proves that the screen received the command it came from.
func (d *device) reports(viewing, channel string) bool {
	return d.Seen != nil && d.Seen.SessionID == viewing && d.Seen.ChannelID == channel
}

// heard tells whether the screen had received the command when it sent its
// latest sync. An answer that carries a command can be lost on the way.
func (d *device) heard() bool { return d.Seen != nil && d.Carried != 0 && d.Seen.Revision >= d.Carried }

// letGo tells whether the screen plays nothing since it received the command.
// Before that it can still be about to open something.
func (d *device) letGo() bool { return d.reports("", "") && d.heard() }

// see keeps the newest sync as evidence for the command a screen owes. The
// revision tells the order. Between two with the same one, the sync that
// carries out the command was sent last.
func (d *device) see(next sighting, cmd RemoteCommand) {
	if d.Seen != nil {
		done := d.letGo()
		if cmd.PlaybackAttemptID != "" {
			done = d.reports(cmd.PlaybackAttemptID, cmd.ChannelID)
		}
		if next.Revision < d.Seen.Revision || next.Revision == d.Seen.Revision && done {
			return
		}
	}
	d.Seen = &next
}

// awaitsTarget reports whether only the destination of a request can still
// move it on.
func (op *operation) awaitsTarget() bool {
	moving := op.Request.Action == actionMove && op.Playback.ChannelID != "" && (op.Stage == commandStart || op.Stage == commandStop)
	return op.Request.Action == actionLaunch || moving
}

// settleChannels gives the answer a screen owes once its command has run out.
// Its latest sync says whether the viewing ended or started.
func (r *room) settleChannels(now int64) {
	for _, op := range slices.Clone(r.Operations) {
		for _, id := range slices.Sorted(maps.Keys(op.Commands)) {
			cmd, d := op.Commands[id], r.Devices[id]
			if cmd.ChannelID == "" || cmd.ExpiresAtMS > now || d == nil || d.Until <= now {
				continue
			}
			switch cmd.Action {
			case commandTune:
				r.tuneLost(op, cmd, d, now)
			case commandYield, commandStop:
				if d.letGo() {
					r.assume(id, ResponseRequest{CommandID: cmd.ID, Result: resultEnded}, now)
				} else {
					r.stopLost(d, now)
				}
			case commandStart, commandRestore:
				switch {
				case d.reports(cmd.PlaybackAttemptID, cmd.ChannelID):
					r.assume(id, ResponseRequest{CommandID: cmd.ID, Result: resultStarted, SessionID: cmd.PlaybackAttemptID}, now)
				case cmd.Action == commandRestore: // The source may have its channel back, however late.
				case d.Seen == nil, d.reports("", ""):
					r.withdraw(op, id, now)
				case op.Request.Action == actionMove:
					// It plays something else, so the source can have the channel back.
					r.abort(op, statusFailed, now)
					r.Revision++
				}
			}
		}
	}
}

// assume takes a reply as given. One that no longer fits is left to time out.
func (r *room) assume(id string, resp ResponseRequest, now int64) {
	_ = r.respond(id, resp, resp.SessionID, now)
}

// withdraw stops a screen that never confirmed its start. It may still be
// opening the channel, and no reservation runs out to prevent that. Only once
// it has let go can the source of a move play again.
func (r *room) withdraw(op *operation, id string, now int64) {
	r.mount(op, id, now)
	r.skip(op, id, reasonTimeout)
	r.Revision++
	if op.Request.Action == actionMove {
		r.dispatch(op, commandStop, []string{id}, now)
		return
	}
	r.sendStop(r.Devices[id], now)
	op.settle(now)
}

// sendStop tells a mounted screen to stop, apart from the request it was for.
func (r *room) sendStop(d *device, now int64) {
	stop := uuid.NewString()
	closing := &operation{
		Request:  OperationRequest{ID: stop, Action: actionRemove, SourceID: d.ID, SessionID: d.SessionID},
		State:    RemoteOperation{ID: stop, Action: actionRemove, Status: statusPending},
		Members:  []string{d.ID},
		Playback: d.RemotePlayback,
		Replies:  make(map[string]answer),
	}
	r.dispatch(closing, commandStop, closing.Members, now)
	r.Operations = append(r.Operations, closing)
}
