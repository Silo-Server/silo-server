package remote

import (
	"cmp"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
)

const (
	platformTVOS      = "tvos"
	platformAndroidTV = "android_tv"
	platformRoku      = "roku"

	actionMove          = "move"
	actionAdd           = "add"
	actionLaunch        = "launch"
	actionRemove        = "remove"
	actionOnly          = "only"
	actionStopAll       = "stop_all"
	actionPlay          = "play"
	actionPause         = "pause"
	actionSeek          = "seek"
	actionTune          = "tune"
	actionSaveGroup     = "save_group"
	actionDeleteGroup   = "delete_group"
	actionNext          = "next" // Issued by the server when a group changes episode.
	commandOffer        = "offer"
	commandYield        = "yield"
	commandStart        = "start"
	commandRestore      = "restore"
	commandStop         = "stop"
	commandTune         = "tune"
	statusPending       = "pending"
	statusFailed        = "failed"
	statusCompleted     = "completed"
	resultReady         = "ready"
	resultApplied       = "applied"
	resultDeclined      = "declined"
	resultStarted       = "started"
	resultEnded         = "ended"
	reasonSourceChanged = "source_changed"
	reasonCanceled      = "cancelled" //nolint:misspell // Shipped clients match this spelling.
	reasonStreamLimit   = "stream_limit_reached"
	reasonTimeout       = "timeout"
	reasonUnsupported   = "version_unsupported"
	reasonChannel       = "channel_unavailable"

	leaseMS         = 45_000
	commandMS       = 15_000
	consentMS       = 30_000 // A person answers on a phone.
	tvOfferMS       = 8_000  // A TV answers by itself.
	startupMS       = 90_000 // The native player's own window, including fallback.
	transportLeadMS = 500
	maxSampleAgeMS  = 5_000
	inStepSeconds   = 2 // Screens this close play together.
	// Playback reports nothing while a screen loads its next episode.
	episodeGapMS    = 20_000
	autoplayLeadMS  = 4_000
	maxScreens      = 16
	strayTolerance  = 0.5
	maxOpening      = 16
	maxReceipts     = 128
	receiptLifetime = time.Hour
)

// One row serializes changes for one viewer. Independent titles only conflict
// when they try to claim the same output. Login identifiers stay server-side.
type room struct {
	Revision   int64
	Devices    map[string]*device
	Groups     []RemoteGroup
	Operations []*operation

	// admitted names the session of each screen that took its stream but has
	// not confirmed its start. Read from the database when a request needs it.
	admitted map[string]string
	// unsupported is the command whose screen cannot play the version it names.
	unsupported string
}
type device struct {
	RemoteDevice
	Login    string
	Until    int64
	SampleMS int64
	// Told and ToldMS are the Position and SampleMS the others know, from
	// the last change they were woken for.
	Told     float64     `json:",omitempty"`
	ToldMS   int64       `json:",omitempty"`
	Direct   bool        `json:",omitempty"`
	Duration float64     `json:",omitempty"`
	Was      *membership `json:",omitempty"`
	// Unconfirmed marks a player whose start was withdrawn before the screen
	// said it plays. It is only here to be stopped.
	Unconfirmed bool `json:",omitempty"`
	// Carried is the first revision that held the screen's command, and Seen is
	// its latest sync since then, also one that had to wait for the reply.
	Carried int64     `json:",omitempty"`
	Seen    *sighting `json:",omitempty"`
	// Opening holds what the channel changes led to that a newer command
	// replaced. Only kept while the screen owes the answer to that one.
	Opening []viewing `json:",omitempty"`
	// Settled is the revision that took its last answer about a channel. A
	// sync that was sent before it can only confirm what was settled.
	Settled int64 `json:",omitempty"`
}

// sighting is what a screen reported while it owed an answer, and the revision
// it knew then. Syncs can overtake each other.
type sighting struct {
	SessionID string
	ChannelID string `json:",omitempty"`
	Revision  int64  `json:",omitempty"`
}

// membership remembers a group across the gap between two episodes.
type membership struct {
	GroupID string
	title
	Until int64
}
type operation struct {
	Owner string
	// By and ByName tell the screens who asks, also after the asking device left.
	By       string `json:",omitempty"`
	ByName   string `json:",omitempty"`
	Request  OperationRequest
	State    RemoteOperation
	Members  []string
	Playback RemotePlayback
	// Channel names the channel in Playback, or the one a tune changes to.
	Channel *Channel `json:",omitempty"`
	// Refused says why a tune left the source on its old channel.
	Refused string `json:",omitempty"`
	// At is the time Playback of a shared control describes. A screen that
	// gets the control later plays on from there.
	At       int64 `json:",omitempty"`
	Stage    string
	Deadline int64
	Commands map[string]RemoteCommand
	Replies  map[string]answer
	// Joined counts the screens that carried it out. Screens of an add or an
	// episode change proceed one at a time.
	Joined int    `json:",omitempty"`
	Group  string `json:",omitempty"`
	Hold   int64  `json:",omitempty"`
	// Waiting screens still owe an answer to a seek before a Pause, or the
	// other way around. Neither may be lost.
	Waiting []string `json:",omitempty"`
	// Missed names screens that did not carry out a shared control.
	Missed []string `json:",omitempty"`
	// From replaces the requested source once that screen left the group.
	From *origin `json:",omitempty"`
}
type origin struct {
	DeviceID, SessionID string
}
type answer struct {
	DeviceID string
	Request  ResponseRequest
}

// elapse moves the position on by the time played between two moments. Each
// screen plays a channel at its own live point, without a position.
func (p *RemotePlayback) elapse(from, to int64) {
	if p.ChannelID == "" && !p.Paused && from != 0 && to > from {
		p.Position += float64(to-from) / 1000
	}
}

// sampled is the time a reported position holds. Without one from the device
// it is the time the server got to the request, which varies with the network.
func sampled(at, now int64) int64 {
	if at == 0 {
		return now
	}
	return min(max(at, now-maxSampleAgeMS), now)
}

func (d *device) at(now int64) RemotePlayback {
	p := d.RemotePlayback
	if p.SessionID != "" {
		p.elapse(d.SampleMS, now)
	}
	return p
}

func (r *room) snapshot(self string, now int64) Snapshot {
	result := Snapshot{SelfID: self, Revision: r.Revision, ServerMS: now, Devices: []RemoteDevice{}, Groups: append([]RemoteGroup{}, r.Groups...), Commands: []RemoteCommand{}, Operations: []RemoteOperation{}}
	for _, d := range r.Devices {
		if d.Until <= now {
			continue
		}
		view := d.RemoteDevice
		view.RemotePlayback = r.commanded(d, now)
		result.Devices = append(result.Devices, view.visibleTo(r.Devices[self]))
	}
	slices.SortFunc(result.Devices, func(a, b RemoteDevice) int {
		return cmp.Or(strings.Compare(a.Name, b.Name), strings.Compare(a.ID, b.ID))
	})
	for _, op := range r.Operations {
		if op.Owner == self {
			result.Operations = append(result.Operations, op.State)
		}
		if cmd, ok := op.Commands[self]; ok {
			result.Commands = append(result.Commands, cmd)
		}
		for id := range op.Commands {
			if d := r.Devices[id]; d != nil && d.Carried == 0 {
				d.Carried = r.Revision
			}
		}
	}
	return result
}

// commanded shows a screen where its unanswered Play, Pause or Seek puts it.
// Screens act together but answer one by one. A follower that answers first
// must not be corrected back to what the leader did before.
func (r *room) commanded(d *device, now int64) RemotePlayback {
	p := d.at(now)
	for _, op := range r.Operations {
		if slices.Contains(op.Waiting, d.ID) {
			op.applyTo(&p, now)
			continue
		}
		cmd, ok := op.Commands[d.ID]
		if !ok || !transport(cmd.Action) || cmd.SessionID != p.SessionID {
			continue
		}
		p.Paused, p.Position = cmd.Paused, cmd.Position
		p.elapse(cmd.ExecuteAtMS, now)
	}
	return p
}

// wanted is where the viewer wants the group of a screen to be, also when
// that screen itself missed the last control. Others take over from there.
func (r *room) wanted(d *device, now int64) RemotePlayback {
	p := r.commanded(d, now)
	for _, op := range r.Operations {
		if op.State.Status == statusPending && slices.Contains(op.Missed, d.ID) {
			op.applyTo(&p, now)
		}
	}
	return p
}

// applyTo changes a state the way a shared control does.
func (op *operation) applyTo(p *RemotePlayback, now int64) {
	p.Paused = op.Playback.Paused
	if p.title().is(op.Playback.title()) {
		p.Position = op.Playback.Position
		p.elapse(op.At, now)
	}
}

func transport(action string) bool {
	return action == actionPlay || action == actionPause || action == actionSeek
}

func validLabel(name string, n int) bool {
	return strings.TrimSpace(name) != "" && utf8.RuneCountInString(name) <= n && !strings.ContainsFunc(name, unicode.IsControl)
}
func validPosition(v *float64) bool {
	return v == nil || (*v >= 0 && *v <= 365*24*3600 && !math.IsNaN(*v))
}
func canonical(id string) bool {
	v, err := uuid.Parse(id)
	return err == nil && v != uuid.Nil && v.String() == id
}

func (r *room) saveGroup(req OperationRequest) error {
	idx := slices.IndexFunc(r.Groups, func(g RemoteGroup) bool { return g.ID == req.GroupID })
	if idx < 0 && (req.GroupID != "" || req.Action == actionDeleteGroup) {
		return ErrNotFound
	}
	if req.Action == actionDeleteGroup {
		r.Groups = slices.Delete(r.Groups, idx, idx+1)
		return nil
	}
	if !validLabel(req.Name, 80) || len(req.TargetIDs) == 0 {
		return ErrInvalid
	}
	group := RemoteGroup{ID: req.GroupID, Name: strings.TrimSpace(req.Name), DeviceIDs: req.TargetIDs}
	if idx >= 0 {
		r.Groups[idx] = group
		return nil
	}
	if len(r.Groups) >= 32 {
		return ErrConflict
	}
	group.ID = req.ID
	r.Groups = append(r.Groups, group)
	return nil
}

func (r *room) operate(self string, req OperationRequest, now int64) error {
	if len(req.TargetIDs) == 0 {
		req.TargetIDs = nil
	}
	channel := req.Channel
	req.Channel = nil // A retry compares what the app sent.
	if !canonical(req.ID) || !validPosition(req.Position) || len(req.TargetIDs) > maxScreens {
		return ErrInvalid
	}
	for _, prev := range r.Operations {
		if prev.Request.ID == req.ID {
			if prev.Owner != self || !reflect.DeepEqual(req, prev.Request) {
				return ErrConflict
			}
			return nil
		}
	}
	seen := make(map[string]bool)
	for _, target := range req.TargetIDs {
		if seen[target] {
			return ErrInvalid
		}
		// A saved group can name a screen that is asleep.
		if d := r.Devices[target]; d == nil || d.Until <= now && req.Action != actionSaveGroup {
			return ErrNotFound
		}
		seen[target] = true
	}
	op := &operation{Owner: self, Request: req, State: RemoteOperation{ID: req.ID, Action: req.Action, Status: statusPending}, Replies: make(map[string]answer), Channel: channel}
	if owner := r.Devices[self]; owner != nil {
		op.By, op.ByName = signInID(owner.Login), owner.Name
	}
	if req.Action == actionSaveGroup || req.Action == actionDeleteGroup {
		if err := r.saveGroup(req); err != nil {
			return err
		}
		op.finish("", now)
	} else {
		if err := r.begin(op, now); err != nil {
			return err
		}
	}
	if !r.record(op) {
		return ErrConflict
	}
	r.Revision++
	return nil
}

// record adds an operation in place of the oldest finished ones, and reports
// whether that kept the limit. Callers may be going through the old list.
func (r *room) record(op *operation) bool {
	ops := slices.Clone(r.Operations)
	for len(ops) >= maxReceipts {
		old := slices.IndexFunc(ops, func(o *operation) bool { return o.State.Status != statusPending })
		if old < 0 {
			break
		}
		ops = slices.Delete(ops, old, old+1)
	}
	r.Operations = append(ops, op)
	return len(r.Operations) <= maxReceipts
}

func (r *room) begin(op *operation, now int64) error {
	req := op.Request
	if req.Action == actionLaunch {
		return r.beginLaunch(op, now)
	}
	if (req.ChannelID != "") != (req.Action == actionTune) || req.ContentID != "" || req.FileID != "" || req.AudioTrackID != "" || req.SubtitleTrackID != "" || req.SubtitlesOff {
		return ErrInvalid
	}
	src := r.Devices[req.SourceID]
	if src == nil || src.Until <= now {
		return ErrNotFound
	}
	if src.SessionID == "" || src.SessionID != req.SessionID {
		return ErrConflict
	}
	if src.ChannelID != "" && req.Action == actionSeek {
		return ErrInvalid
	}
	if req.Action == actionTune {
		if len(req.TargetIDs) != 0 || req.Position != nil || src.ChannelID == "" {
			return ErrInvalid
		}
		if !src.Channels || r.stopping(src.ID) {
			return ErrConflict
		}
		if src.ChannelID == req.ChannelID && r.tuning(src.ID) == nil {
			op.finish("", now)
			return nil
		}
	} else {
		op.Channel = src.channel()
	}
	op.Playback = src.at(now)
	op.Members = r.groupMembers(src)
	if change := r.tuning(src.ID); change != nil && (req.Action == actionRemove || req.Action == actionOnly) {
		return r.stopChange(op, change, now)
	}
	targets := req.TargetIDs
	// Shared controls act a moment later, where the source will be by then.
	ahead := r.commanded(src, now+transportLeadMS)
	free, busy := targets, []string(nil)
	if req.Action == actionMove || req.Action == actionAdd {
		free, busy = r.split(op.Owner, targets)
	}
	if len(busy) > 0 && len(free) == 0 {
		// Nobody is left to ask, so nothing that is under way has to give way.
		if !op.validDestinations(r.joining(op.Members)) {
			return ErrInvalid
		}
		r.invite(op, nil, now)
		r.refuse(op, busy, now)
		return nil
	}
	if err := r.supersede(op, free, now); err != nil {
		return err
	}
	switch req.Action {
	case actionMove, actionAdd:
		if !op.validDestinations(r.joining(op.Members)) {
			return ErrInvalid
		}
		if !r.idle(free, now) || src.ChannelID != "" && !r.playChannels(free) {
			return ErrConflict
		}
		r.invite(op, free, now)
		r.refuse(op, busy, now)
	case actionTune:
		r.beginTune(op, src, now)
	case actionRemove:
		return r.remove(op, now)
	case actionOnly:
		if len(targets) != 1 || len(op.Members) < 2 || !slices.Contains(op.Members, targets[0]) {
			return ErrInvalid
		}
		r.dispatch(op, commandStop, slices.DeleteFunc(slices.Clone(op.Members), func(id string) bool { return id == targets[0] }), now)
	case actionStopAll, actionPlay, actionPause, actionSeek:
		if len(targets) != 0 || (req.Action == actionSeek) != (req.Position != nil) {
			return ErrInvalid
		}
		if req.Action == actionStopAll {
			r.stopRest(op, now)
			return nil
		}
		op.Playback, op.At = ahead, now+transportLeadMS
		switch req.Action {
		case actionSeek:
			op.Playback.Position = *req.Position
		case actionPause:
			op.Playback.Paused = true
		case actionPlay:
			op.Playback.Paused = false
		}
		return r.control(op, src, now)
	default:
		return ErrInvalid
	}
	return nil
}

// involves reports whether a pending operation concerns a screen.
func (op *operation) involves(id string) bool {
	if op.Commands[id].ID != "" {
		return true
	}
	if op.Request.Action == actionAdd {
		// The others may have left the group for something else.
		source, _ := op.source()
		return id == source
	}
	return slices.Contains(op.Members, id) || slices.Contains(op.Request.TargetIDs, id)
}

// supersede settles the pending work a new request replaces. A newer seek
// replaces the last one, and so does a newer Play or Pause. Screens still
// joining do not lock the controls of those already playing.
func (r *room) supersede(op *operation, targets []string, now int64) error {
	ids := append(slices.Clone(op.Members), targets...)
	for _, prev := range r.Operations {
		if prev.State.Status != statusPending || !slices.ContainsFunc(ids, prev.involves) {
			continue
		}
		if prev.Request.Action == actionNext && op.Playback.ChannelID != "" && !slices.ContainsFunc(ids, func(id string) bool { return prev.Commands[id].ID != "" }) {
			continue // Whoever went to a channel takes no part in the next episode.
		}
		stopping := prev.Stage == commandStop
		joining := prev.fansOut() || prev.Request.Action == actionMove && prev.Stage == commandOffer
		switch {
		case prev.changingChannel():
			// Its source is between two channels. Another change or a stop replaces this one.
			if op.Request.Action != actionTune && op.Request.Action != actionStopAll {
				return ErrConflict
			}
			r.takeOver(op, prev, now)
		case prev.changesScreens() && op.changesScreens():
			// Several rooms can change at once, each by one request. remove
			// settles the case of a screen that is still joining.
			if op.Request.Action == actionAdd && slices.ContainsFunc(targets, r.busy) {
				return ErrConflict
			}
		case stopping && (transport(op.Request.Action) || op.Request.Action == actionStopAll || op.Request.Action == actionTune):
			// A screen told to stop takes no part in what the others do.
		case stopping && prev.Request.Action == actionMove && r.idle([]string{prev.Request.SourceID}, now):
			return ErrConflict // Its source is about to get the channel back.
		case stopping && !slices.ContainsFunc(ids, func(id string) bool { return prev.Commands[id].ID != "" }):
		case transport(prev.Request.Action) && op.changesScreens():
		case transport(prev.Request.Action) && transport(op.Request.Action) &&
			(prev.Request.Action == actionSeek) != (op.Request.Action == actionSeek):
		case transport(prev.Request.Action), prev.Request.Action == actionNext && len(prev.Commands) == 0:
			if !transport(op.Request.Action) {
				prev.Missed, prev.Waiting = append(prev.Missed, prev.Waiting...), nil
				r.miss(prev, now)
			}
			prev.finish("", now)
		case joining && transport(op.Request.Action):
		case joining && (op.Request.Action == actionStopAll || op.Request.Action == actionTune):
			var opening []*device
			for id := range prev.Commands {
				if r.mount(prev, id, now) {
					opening = append(opening, r.Devices[id])
				}
			}
			prev.finish(reasonCanceled, now)
			for _, d := range opening {
				if op.Request.Action == actionTune && !d.title().is(op.Playback.title()) {
					// The source has left what this one opens. It does not come along,
					// and may even play on if it ignores the stop.
					r.sendStop(d, now)
					op.leaveOut(d)
				} else {
					op.Members = append(op.Members, d.ID)
				}
			}
		default:
			return ErrConflict
		}
	}
	return nil
}

// control sends a shared control to the group. A screen that is changing
// episode follows once it starts, and never seeks by another title's clock.
func (r *room) control(op *operation, src *device, now int64) error {
	var ready []string
	for _, id := range op.Members {
		if op.Request.Action == actionSeek && !r.Devices[id].title().is(src.title()) {
			continue
		}
		switch pending := r.outstanding(id); {
		case transport(pending), r.waits(id):
			op.Waiting = append(op.Waiting, id)
		case pending == "":
			ready = append(ready, id)
		case id == src.ID:
			return ErrConflict
		default:
			op.Missed = append(op.Missed, id)
		}
	}
	r.dispatch(op, op.Request.Action, ready, now)
	op.Deadline = max(op.Deadline, now+commandMS)
	r.deliver(now)
	return nil
}

// waits reports whether an earlier control is still due on a screen. A later
// one must not overtake it.
func (r *room) waits(id string) bool {
	return slices.ContainsFunc(r.Operations, func(op *operation) bool { return slices.Contains(op.Waiting, id) })
}

func (r *room) busy(id string) bool { return r.outstanding(id) != "" }

func (op *operation) changesScreens() bool {
	return op.Request.Action == actionAdd || op.Request.Action == actionRemove
}

// invite asks each screen to play. A TV that can refuse a start by itself
// skips the question.
func (r *room) invite(op *operation, targets []string, now int64) {
	r.dispatch(op, commandOffer, nil, now)
	for _, id := range targets {
		stage := commandOffer
		if op.Request.Action == actionAdd && r.Devices[id].Direct && r.Devices[id].isTV() {
			stage = commandStart
		}
		r.issue(op, stage, id, now)
	}
}

// remove stops screens of the group. One that has not started yet only loses
// its command. Something must be left playing for the others to join.
func (r *room) remove(op *operation, now int64) error {
	var playing []string
	for _, id := range op.Request.TargetIDs {
		started := slices.Contains(op.Members, id)
		if !started {
			add := r.adding(id, op.Members)
			if add == nil {
				return ErrInvalid
			}
			started = r.mount(add, id, now)
			delete(add.Commands, id)
			add.State.Reason = reasonCanceled
			add.settle(now)
		}
		if started {
			playing = append(playing, id)
		}
	}
	if len(op.Request.TargetIDs) == 0 {
		return ErrInvalid
	}
	staying := slices.DeleteFunc(slices.Clone(op.Members), func(id string) bool {
		return slices.Contains(playing, id) || r.outstanding(id) == commandStop
	})
	if len(staying) == 0 {
		return ErrConflict
	}
	for _, id := range playing {
		r.release(id, op, now)
		if r.busy(id) {
			return ErrConflict
		}
	}
	r.dispatch(op, commandStop, playing, now)
	if len(playing) == 0 {
		op.finish("", now)
	}
	return nil
}

// adding returns the add that is still bringing a screen into the group.
func (r *room) adding(id string, group []string) *operation {
	for _, op := range r.Operations {
		source, _ := op.source()
		if _, joining := op.Commands[id]; op.Request.Action == actionAdd && joining && slices.Contains(group, source) {
			return op
		}
	}
	return nil
}

// joining counts the screens on their way into a group.
func (r *room) joining(group []string) int {
	n := 0
	for _, op := range r.Operations {
		if source, _ := op.source(); op.Request.Action == actionAdd && slices.Contains(group, source) {
			n += len(op.Commands)
		}
	}
	return n
}

// mount records the player of a screen that took its stream but has not said
// so. Withdrawing its start is not enough. It has to be told to stop.
func (r *room) mount(op *operation, id string, now int64) bool {
	session, d, cmd := r.admitted[id], r.Devices[id], op.Commands[id]
	if cmd.ChannelID != "" {
		session = cmd.PlaybackAttemptID // It may be opening from the moment it is told.
	}
	if session == "" || d == nil {
		return false
	}
	d.RemotePlayback = cmd.RemotePlayback
	d.SessionID, d.SampleMS, d.Unconfirmed = session, now, true
	if d.show(op.Channel); cmd.ChannelID == "" {
		// It may not listen before its player has loaded.
		d.Until = max(d.Until, now+startupMS)
	}
	return true
}

func (op *operation) source() (device, session string) {
	if op.From != nil {
		return op.From.DeviceID, op.From.SessionID
	}
	return op.Request.SourceID, op.Request.SessionID
}

// playing returns the screen this operation follows, while it still plays
// what it did.
func (r *room) playing(op *operation) *device {
	id, session := op.source()
	if src := r.Devices[id]; src != nil && src.SessionID == session {
		return src
	}
	return nil
}

func (r *room) outstanding(id string) string { return r.pending(id).Action }

// pending returns the command a screen has yet to answer, if any.
func (r *room) pending(id string) RemoteCommand {
	for _, op := range r.Operations {
		if cmd, ok := op.Commands[id]; ok {
			return cmd
		}
	}
	return RemoteCommand{}
}

// stopping reports whether a screen was told to stop.
func (r *room) stopping(id string) bool { return r.outstanding(id) == commandStop }

// deliver sends a waiting control to each screen that is free for it.
func (r *room) deliver(now int64) {
	for _, op := range r.Operations {
		op.Waiting = slices.DeleteFunc(op.Waiting, func(id string) bool {
			d := r.Devices[id]
			if d == nil || d.SessionID == "" {
				return true
			}
			if r.outstanding(id) != "" {
				return false
			}
			r.issue(op, op.Request.Action, id, now)
			return true
		})
		if op.State.Status == statusPending && transport(op.Request.Action) && len(op.Commands)+len(op.Waiting) == 0 {
			op.settleControl(now)
		}
	}
}

// owes reports whether a screen has yet to carry out a control or a stop.
func (r *room) owes(id string) bool {
	pending := r.outstanding(id)
	return transport(pending) || pending == commandStop || r.waits(id)
}

// excuse drops what a screen missed.
func (r *room) excuse(id string) {
	for _, op := range r.Operations {
		op.Missed = slices.DeleteFunc(op.Missed, func(other string) bool { return other == id })
	}
}

// miss takes back a control from the screens that have not answered.
func (r *room) miss(op *operation, now int64) {
	op.Missed = slices.AppendSeq(op.Missed, maps.Keys(op.Commands))
	clear(op.Commands)
	r.passLead(op, now)
}

// expireControl gives up on the screens that did not answer. A control that
// still waits for an earlier one is sent once that is settled.
func (r *room) expireControl(op *operation, now int64) {
	if op.Deadline > now || len(op.Commands) == 0 && len(op.Waiting) > 0 {
		return
	}
	r.miss(op, now)
	op.State.Reason = reasonTimeout
	if len(op.Waiting) == 0 {
		op.settleControl(now)
	}
	r.Revision++
}

// settleControl reports a control as done if any screen carried it out. One
// that did not answer catches up with its leader or leaves the group.
func (op *operation) settleControl(now int64) {
	if op.Joined > 0 {
		op.State.Reason = ""
	}
	op.finish(op.State.Reason, now)
}

func (r *room) dispatch(op *operation, stage string, ids []string, now int64) {
	op.Stage = stage
	op.Commands = make(map[string]RemoteCommand, len(ids))
	op.Deadline = 0
	for _, id := range ids {
		r.issue(op, stage, id, now)
	}
}

func (r *room) issue(op *operation, stage, id string, now int64) {
	d := r.Devices[id]
	d.Carried, d.Seen = 0, nil
	cmd := RemoteCommand{OperationAction: op.Request.Action, ID: uuid.NewString(), OperationID: op.State.ID, Action: stage, RemotePlayback: op.Playback, ExpiresAtMS: now + commandMS, RequestedBy: op.By, RequestedByName: op.ByName}
	if source, _ := op.source(); r.Devices[source] != nil {
		cmd.SourceName = r.Devices[source].Name
	} else if op.Request.Action == actionLaunch {
		cmd.SourceName = op.ByName
	}
	switch stage {
	case commandOffer:
		cmd.SessionID = ""
		cmd.ExpiresAtMS = now + consentMS
		if d.isTV() {
			cmd.ExpiresAtMS = now + tvOfferMS
		}
	case commandStart, commandRestore:
		cmd.SessionID = ""
		cmd.PlaybackAttemptID = uuid.NewString()
		cmd.ExpiresAtMS = now + startupMS
		if cmd.ChannelID != "" {
			cmd.Paused = false // A channel opens live. matchTransport pauses it after.
		}
	case commandTune:
		cmd.RemotePlayback = RemotePlayback{SessionID: d.SessionID, ChannelID: op.Request.ChannelID}
		cmd.PlaybackAttemptID = uuid.NewString()
		cmd.ExpiresAtMS = now + startupMS
	default:
		if stage == commandStop {
			// The source can have left the title this screen still plays.
			cmd.RemotePlayback = d.at(now)
		}
		if op.Request.Action == actionNext {
			// Name the episode this screen still plays, not the next one.
			cmd.RemotePlayback = d.at(now)
			cmd.ExecuteAtMS = now + transportLeadMS
			if d.Duration <= 0 || cmd.Position > 0.85*d.Duration {
				cmd.ExecuteAtMS = now + autoplayLeadMS
			}
		}
		cmd.SessionID = d.SessionID
		if transport(stage) {
			cmd.ExecuteAtMS = now + transportLeadMS
			cmd.elapse(op.At, cmd.ExecuteAtMS)
			if !d.title().is(op.Playback.title()) {
				// Between two episodes each screen keeps its own place.
				cmd.RemotePlayback = d.at(cmd.ExecuteAtMS)
				cmd.Paused = op.Playback.Paused
			}
		}
		if d.Unconfirmed && d.ChannelID == "" {
			cmd.ExpiresAtMS = now + startupMS
		}
	}
	op.Commands[id] = cmd
	op.Deadline = max(op.Deadline, cmd.ExpiresAtMS)
}

// fansOut reports whether each screen proceeds on its own. One that is busy,
// asleep or broken must not hold back the others.
func (op *operation) fansOut() bool {
	return op.Request.Action == actionAdd || op.Request.Action == actionNext || op.Request.Action == actionTune && op.Stage == commandStart
}

func (r *room) skip(op *operation, id, reason string) {
	delete(op.Commands, id)
	if op.State.Reason != reasonStreamLimit {
		op.State.Reason = reason
	}
	if d := r.Devices[id]; d != nil && op.Request.Action != actionNext {
		op.leaveOut(d)
	}
}

// leaveOut names a screen that did not start.
func (op *operation) leaveOut(d *device) {
	if !slices.Contains(op.State.Skipped, d.Name) {
		op.State.Skipped = append(op.State.Skipped, d.Name)
	}
}

// settle finishes a fanned out operation after its last screen.
func (op *operation) settle(now int64) {
	if len(op.Commands) > 0 || op.Hold > now {
		return
	}
	reason := op.State.Reason
	if op.Joined > 0 || op.Request.Action == actionNext {
		reason = ""
	}
	op.finish(cmp.Or(op.Refused, reason), now)
}

func (op *operation) finish(reason string, now int64) {
	op.State.Status = statusCompleted
	if reason != "" {
		op.State.Status = statusFailed
	}
	op.State.Reason = reason
	op.Deadline = now + receiptLifetime.Milliseconds()
	op.Commands = nil
	op.Waiting = nil
}

func (r *room) respond(who string, resp ResponseRequest, session string, now int64) error {
	if !validPosition(resp.Position) {
		return ErrInvalid
	}
	for _, op := range r.Operations {
		if previous, ok := op.Replies[resp.CommandID]; ok && previous.DeviceID == who {
			if !reflect.DeepEqual(previous.Request, resp) {
				return ErrConflict
			}
			return nil
		}
		cmd, ok := op.Commands[who]
		if !ok || cmd.ID != resp.CommandID {
			continue
		}
		if cmd.SessionID != "" && resp.SessionID != "" && !r.answersFor(who, cmd, resp) {
			return ErrConflict
		}
		if cmd.ChannelID != "" && resp.Result == resultStarted && session != cmd.PlaybackAttemptID {
			return ErrConflict
		}
		if resp.Result == resultDeclined && cmd.Action != commandOffer && (cmd.Action != commandStart || op.Request.Action != actionAdd) {
			return ErrInvalid
		}
		reason := resp.Result
		switch {
		case r.unsupported == cmd.ID:
			reason = reasonUnsupported
		case resp.Reason != "":
			reason = resp.Reason
		case reason == resultDeclined && (r.Devices[who] == nil || r.Devices[who].isTV()):
			reason = statusFailed // Nobody said no. A TV declines when it is busy.
		}
		switch resp.Result {
		case statusFailed, resultDeclined:
			if d := r.Devices[who]; d != nil && cmd.Action == commandStop {
				d.Opening = nil // Its next sync says what it plays.
			}
			// A failure after dispatch must not discard another screen's
			// pending first frame or stop.
			if cmd.Action == commandTune {
				r.tuned(op, cmd, r.Devices[who], resp, reason, now)
			} else if op.fansOut() {
				r.skip(op, who, reason)
				op.settle(now)
			} else if op.Request.Action == actionTune {
				r.dropRoom(op, who, reason, now)
			} else if cmd.Action != commandOffer && (len(op.Commands) > 1 || transport(cmd.Action)) {
				delete(op.Commands, who)
				op.State.Reason = reason
				if transport(cmd.Action) {
					op.Missed = append(op.Missed, who)
					r.passLead(op, now)
				}
			} else {
				r.abort(op, reason, now)
			}
		default:
			if err := r.apply(op, cmd, who, resp, session, now); err != nil {
				return err
			}
		}
		op.Replies[cmd.ID] = answer{who, resp}
		r.deliver(now)
		r.Revision++
		if d := r.Devices[who]; d != nil && cmd.ChannelID != "" {
			d.Settled = r.Revision
		}
		return nil
	}
	return ErrNotFound
}

// answersFor reports whether the session in a reply fits its command: the one it
// names, the next one, or one that a replaced channel change had opened.
func (r *room) answersFor(who string, cmd RemoteCommand, resp ResponseRequest) bool {
	if cmd.Action == commandTune && resp.Result == resultStarted {
		return resp.SessionID == cmd.PlaybackAttemptID
	}
	if resp.SessionID == cmd.SessionID {
		return true
	}
	d := r.Devices[who]
	if d == nil {
		return false
	}
	_, known := d.opening(resp.SessionID)
	return known
}

func (r *room) apply(op *operation, cmd RemoteCommand, who string, resp ResponseRequest, session string, now int64) error {
	d := r.Devices[who]
	if d == nil || d.Until <= now {
		return ErrConflict
	}
	if cmd.SessionID != "" && d.SessionID != cmd.SessionID {
		return ErrConflict
	}
	switch cmd.Action {
	case commandOffer:
		if resp.Result != resultReady || d.SessionID != "" {
			return ErrConflict
		}
		if op.Request.Action == actionAdd {
			r.launch(op, commandStart, who, now)
			return nil
		}
	case commandYield, commandStop:
		if resp.Result != resultEnded {
			return ErrConflict
		}
		r.detach(d, now)
		d.Was = nil // Asked to leave. Playing the title again is a new choice.
		if op.Request.Action == actionNext {
			r.launch(op, commandRestore, who, now)
			return nil
		}
		op.leftAt(resp.Position, now)
	case commandTune:
		if resp.Result != resultStarted {
			return ErrConflict
		}
		r.tuned(op, cmd, d, resp, "", now)
		return nil
	case commandStart, commandRestore:
		if resp.Result != resultStarted || session == "" || (d.SessionID != "" && d.SessionID != session) {
			return ErrConflict
		}
		d.RemotePlayback = cmd.RemotePlayback
		d.SessionID, d.SampleMS = session, now
		d.show(op.Channel)
		if resp.Position != nil && d.ChannelID == "" {
			d.Position, d.SampleMS = *resp.Position, sampled(resp.SampledAtMS, now)
		}
		if d.Was != nil && !d.Was.is(d.title()) {
			d.Was = nil // Sent to another title, so its last group goes on without it.
		}
		if op.fansOut() && r.join(op, d, now) {
			op.Joined++
			r.matchTransport(op, d, now)
		} else if op.Request.Action == actionTune {
			delete(op.Commands, who)
			op.leaveOut(d)
			r.sendStop(d, now) // Nobody is left to play the channel with.
		}
	default:
		if resp.Result != resultApplied {
			return ErrInvalid
		}
		d.Paused = cmd.Paused
		d.Position = cmd.Position
		d.SampleMS = cmd.ExecuteAtMS
		if resp.Position != nil && d.ChannelID == "" {
			d.Position, d.SampleMS = *resp.Position, sampled(resp.SampledAtMS, now)
		}
		op.Joined++
		delete(op.Commands, who)
		r.excuse(who) // This control settles what the screen missed before it.
		r.passLead(op, now)
		return nil
	}
	delete(op.Commands, who)
	if op.fansOut() {
		op.settle(now)
		return nil
	}
	if len(op.Commands) > 0 {
		return nil
	}
	return r.advance(op, cmd, now)
}

// matchTransport pauses or resumes a screen that started before it could
// hear a control the rest of its group already carried out.
func (r *room) matchTransport(joined *operation, d *device, now int64) {
	src := r.playing(joined)
	for _, id := range r.groupMembers(d) {
		// The source itself may be on its way out.
		if m := r.Devices[id]; m.Leader && m.title().is(d.title()) && r.outstanding(id) != commandStop {
			src = m
		}
	}
	if src == nil {
		return
	}
	state := r.wanted(src, now+transportLeadMS)
	if state.Paused == d.Paused {
		return
	}
	action := actionPlay
	if state.Paused {
		action = actionPause
	}
	id := uuid.NewString()
	op := &operation{
		Request:  OperationRequest{ID: id, Action: action, SourceID: src.ID, SessionID: src.SessionID},
		State:    RemoteOperation{ID: id, Action: action, Status: statusPending},
		Members:  []string{d.ID},
		Playback: state,
		At:       now + transportLeadMS,
		Replies:  make(map[string]answer),
	}
	r.dispatch(op, action, op.Members, now)
	r.record(op)
}

// launch starts one screen of a group where its source is now.
func (r *room) launch(op *operation, stage, id string, now int64) {
	src := r.playing(op)
	if src == nil || src.Until <= now {
		r.skip(op, id, reasonSourceChanged)
		op.settle(now)
		return
	}
	op.Playback = r.wanted(src, now)
	r.issue(op, stage, id, now)
}

func (op *operation) validDestinations(joining int) bool {
	n := len(op.Request.TargetIDs)
	if op.Request.Action == actionMove {
		return n == 1 && len(op.Members) == 1
	}
	return n > 0 && len(op.Members)+joining+n <= maxScreens
}

func (r *room) advance(op *operation, cmd RemoteCommand, now int64) error {
	if op.Request.Action == actionMove && op.Stage == commandStop {
		// The destination let go of a start it never confirmed. See withdraw.
		if !r.restoreSource(op, now) {
			op.finish(reasonTimeout, now)
		}
		return nil
	}
	if op.Request.Action == actionTune {
		r.tuneSource(op, now)
		return nil
	}
	if op.State.Reason != "" {
		op.finish(op.State.Reason, now)
		return nil
	}
	switch cmd.Action {
	case commandOffer:
		if op.Request.Action == actionLaunch {
			if !r.targetsIdle(op, now) {
				r.abort(op, "destination_changed", now)
				return nil
			}
			r.dispatch(op, commandStart, op.Request.TargetIDs, now)
			return nil
		}
		src := r.Devices[op.Request.SourceID]
		if src == nil || src.SessionID != op.Request.SessionID || src.Until <= now {
			op.finish(reasonSourceChanged, now)
			return nil
		}
		if !r.targetsIdle(op, now) {
			op.finish("destination_changed", now)
			return nil
		}
		op.Playback, op.At = src.at(now), 0
		if r.owes(src.ID) {
			// The destination carries out what the source has yet to do.
			op.Playback, op.At = r.commanded(src, now), now
			r.release(src.ID, op, now)
		}
		r.dispatch(op, commandYield, []string{src.ID}, now)
	case commandYield:
		if !r.targetsIdle(op, now) {
			if !r.restoreSource(op, now) {
				op.finish("destination_changed", now)
			}
			return nil
		}
		r.dispatch(op, commandStart, op.Request.TargetIDs, now)
	case commandRestore:
		op.finish("restored", now)
	default:
		op.finish("", now)
	}
	return nil
}

func (r *room) targetsIdle(op *operation, now int64) bool {
	return r.idle(op.Request.TargetIDs, now)
}

func (r *room) idle(ids []string, now int64) bool {
	for _, id := range ids {
		if d := r.Devices[id]; d == nil || d.Until <= now || d.SessionID != "" {
			return false
		}
	}
	return true
}
