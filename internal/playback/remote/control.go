package remote

import (
	"cmp"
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
	actionRemove        = "remove"
	actionOnly          = "only"
	actionStopAll       = "stop_all"
	actionPlay          = "play"
	actionPause         = "pause"
	actionSeek          = "seek"
	actionSaveGroup     = "save_group"
	actionDeleteGroup   = "delete_group"
	actionNext          = "next" // Issued by the server when a group changes episode.
	commandOffer        = "offer"
	commandYield        = "yield"
	commandStart        = "start"
	commandRestore      = "restore"
	commandStop         = "stop"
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

	leaseMS         = 45_000
	commandMS       = 15_000
	consentMS       = 30_000 // A person answers on a phone.
	tvOfferMS       = 8_000  // A TV answers by itself.
	startupMS       = 90_000 // The native player's own window, including fallback.
	transportLeadMS = 500
	inStepSeconds   = 2 // Screens this close play together.
	// Playback reports nothing while a screen loads its next episode.
	episodeGapMS    = 20_000
	autoplayLeadMS  = 4_000
	maxScreens      = 16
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
}
type device struct {
	RemoteDevice
	Login    string
	Until    int64
	SampleMS int64
	Direct   bool        `json:",omitempty"`
	Duration float64     `json:",omitempty"`
	Was      *membership `json:",omitempty"`
	// Unconfirmed marks a player whose start was withdrawn before the screen
	// said it plays. It is only here to be stopped.
	Unconfirmed bool `json:",omitempty"`
}

// membership remembers a group across the gap between two episodes.
type membership struct {
	GroupID   string
	ContentID string
	Until     int64
}
type operation struct {
	Owner    string
	Request  OperationRequest
	State    RemoteOperation
	Members  []string
	Playback RemotePlayback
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

// elapse moves the position on by the time played between two moments.
func (p *RemotePlayback) elapse(from, to int64) {
	if !p.Paused && from != 0 && to > from {
		p.Position += float64(to-from) / 1000
	}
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
		result.Devices = append(result.Devices, view)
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
			p.Paused, p.Position = op.Playback.Paused, op.Playback.Position
			p.elapse(op.At, now)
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

func (r *room) groupMembers(src *device) []string {
	ids := []string{src.ID}
	if src.GroupID != "" {
		for _, d := range r.Devices {
			if d.GroupID == src.GroupID && d.ID != src.ID {
				ids = append(ids, d.ID)
			}
		}
	}
	slices.Sort(ids)
	return ids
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
		d := r.Devices[target]
		if d == nil || d.Until <= now {
			return ErrNotFound
		}
		seen[target] = true
	}
	op := &operation{Owner: self, Request: req, State: RemoteOperation{ID: req.ID, Action: req.Action, Status: statusPending}, Replies: make(map[string]answer)}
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
	if len(r.Operations) >= maxReceipts {
		old := slices.IndexFunc(r.Operations, func(o *operation) bool { return o.State.Status != statusPending })
		if old < 0 {
			return ErrConflict
		}
		r.Operations = slices.Delete(r.Operations, old, old+1)
	}
	r.Operations = append(r.Operations, op)
	r.Revision++
	return nil
}

func (r *room) begin(op *operation, now int64) error {
	req := op.Request
	src := r.Devices[req.SourceID]
	if src == nil || src.Until <= now {
		return ErrNotFound
	}
	if src.SessionID == "" || src.SessionID != req.SessionID {
		return ErrConflict
	}
	op.Playback = src.at(now)
	op.Members = r.groupMembers(src)
	targets := req.TargetIDs
	// Shared controls act a moment later, where the source will be by then.
	ahead := r.commanded(src, now+transportLeadMS)
	if err := r.supersede(op, now); err != nil {
		return err
	}
	switch req.Action {
	case actionMove, actionAdd:
		if !op.validDestinations(r.joining(op.Members)) {
			return ErrInvalid
		}
		if !r.targetsIdle(op, now) {
			return ErrConflict
		}
		r.invite(op, targets, now)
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
			// Some may be stopping already.
			left := slices.DeleteFunc(slices.Clone(op.Members), func(id string) bool { return r.outstanding(id) == commandStop })
			r.dispatch(op, commandStop, left, now)
			if len(left) == 0 {
				op.finish("", now)
			}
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
	if op.Request.Action == actionAdd {
		// The others may have left the group for something else.
		source, _ := op.source()
		return id == source || op.Commands[id].ID != ""
	}
	return slices.Contains(op.Members, id) || slices.Contains(op.Request.TargetIDs, id)
}

// supersede settles the pending work a new request replaces. A newer seek
// replaces the last one, and so does a newer Play or Pause. Screens still
// joining do not lock the controls of those already playing.
func (r *room) supersede(op *operation, now int64) error {
	ids := append(slices.Clone(op.Members), op.Request.TargetIDs...)
	for _, prev := range r.Operations {
		if prev.State.Status != statusPending || !slices.ContainsFunc(ids, prev.involves) {
			continue
		}
		stopping := prev.Stage == commandStop
		joining := prev.fansOut() || prev.Request.Action == actionMove && prev.Stage == commandOffer
		switch {
		case prev.changesScreens() && op.changesScreens():
			// Several rooms can change at once, each by one request. remove
			// settles the case of a screen that is still joining.
			if op.Request.Action == actionAdd && slices.ContainsFunc(op.Request.TargetIDs, r.busy) {
				return ErrConflict
			}
		case stopping && (transport(op.Request.Action) || op.Request.Action == actionStopAll):
			// A screen told to stop takes no part in what the others do.
		case stopping && !slices.ContainsFunc(ids, func(id string) bool { return prev.Commands[id].ID != "" }):
		case transport(prev.Request.Action) && op.changesScreens():
		case transport(prev.Request.Action) && transport(op.Request.Action) &&
			(prev.Request.Action == actionSeek) != (op.Request.Action == actionSeek):
		case transport(prev.Request.Action), prev.Request.Action == actionNext && len(prev.Commands) == 0:
			prev.finish("", now)
		case joining && transport(op.Request.Action):
		case joining && op.Request.Action == actionStopAll:
			for id := range prev.Commands {
				if r.mount(prev, id, now) {
					op.Members = append(op.Members, id)
				}
			}
			prev.finish(reasonCanceled, now)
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
		if op.Request.Action == actionSeek && r.Devices[id].ContentID != src.ContentID {
			continue
		}
		switch pending := r.outstanding(id); {
		case transport(pending), r.waits(id):
			op.Waiting = append(op.Waiting, id)
		case pending == "":
			ready = append(ready, id)
		case id == src.ID:
			return ErrConflict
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
		r.release(id, op, now) // Meant for a player it has closed.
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
	session, d := r.admitted[id], r.Devices[id]
	if session == "" || d == nil {
		return false
	}
	d.RemotePlayback = op.Commands[id].RemotePlayback
	d.SessionID, d.SampleMS, d.Unconfirmed = session, now, true
	// It may not listen before its player has loaded.
	d.Until = max(d.Until, now+startupMS)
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

func (r *room) outstanding(id string) string {
	for _, op := range r.Operations {
		if cmd, ok := op.Commands[id]; ok {
			return cmd.Action
		}
	}
	return ""
}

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

// passLead gives the lead to a screen that carried out a control its leader
// missed. The others would follow the leader back.
func (r *room) passLead(op *operation, id string, now int64) {
	d := r.Devices[id]
	if d == nil || !d.Leader {
		return
	}
	state := op.Playback
	state.elapse(op.At, now)
	for _, other := range r.groupMembers(d) {
		m := r.Devices[other]
		if m != d && !r.owes(other) && inStep(r.commanded(m, now), state) {
			d.Leader, m.Leader = false, true
			r.preferTV(d.GroupID, now)
			return
		}
	}
}

// expireControl gives up on the screens that did not answer. A control that
// still waits for an earlier one is sent once that is settled.
func (r *room) expireControl(op *operation, now int64) {
	if op.Deadline > now || len(op.Commands) == 0 && len(op.Waiting) > 0 {
		return
	}
	for id := range op.Commands {
		r.passLead(op, id, now)
	}
	clear(op.Commands)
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
	cmd := RemoteCommand{OperationAction: op.Request.Action, ID: uuid.NewString(), OperationID: op.State.ID, Action: stage, RemotePlayback: op.Playback, ExpiresAtMS: now + commandMS}
	if source, _ := op.source(); r.Devices[source] != nil {
		cmd.SourceName = r.Devices[source].Name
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
	default:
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
		}
		if d.Unconfirmed {
			cmd.ExpiresAtMS = now + startupMS
		}
	}
	op.Commands[id] = cmd
	op.Deadline = max(op.Deadline, cmd.ExpiresAtMS)
}

// fansOut reports whether each screen proceeds on its own. One that is busy,
// asleep or broken must not hold back the others.
func (op *operation) fansOut() bool {
	return op.Request.Action == actionAdd || op.Request.Action == actionNext
}

func (r *room) skip(op *operation, id, reason string) {
	delete(op.Commands, id)
	if op.State.Reason != reasonStreamLimit {
		op.State.Reason = reason
	}
	if d := r.Devices[id]; d != nil && op.Request.Action != actionNext && !slices.Contains(op.State.Skipped, d.Name) {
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
	op.finish(reason, now)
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
		if cmd.SessionID != "" && resp.SessionID != "" && resp.SessionID != cmd.SessionID {
			return ErrConflict
		}
		if resp.Result == resultDeclined && cmd.Action != commandOffer && (cmd.Action != commandStart || op.Request.Action != actionAdd) {
			return ErrInvalid
		}
		switch resp.Result {
		case statusFailed, resultDeclined:
			// A failure after dispatch must not discard another screen's
			// pending first frame or stop.
			if op.fansOut() {
				r.skip(op, who, resp.Result)
				op.settle(now)
			} else if cmd.Action != commandOffer && (len(op.Commands) > 1 || transport(cmd.Action)) {
				delete(op.Commands, who)
				op.State.Reason = resp.Result
				if transport(cmd.Action) {
					r.passLead(op, who, now)
				}
			} else {
				r.abort(op, resp.Result, now)
			}
		default:
			if err := r.apply(op, cmd, who, resp, session, now); err != nil {
				return err
			}
		}
		op.Replies[cmd.ID] = answer{who, resp}
		r.deliver(now)
		r.Revision++
		return nil
	}
	return ErrNotFound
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
		if resp.Position != nil {
			op.Playback.Position = *resp.Position
		}
	case commandStart, commandRestore:
		if resp.Result != resultStarted || session == "" || (d.SessionID != "" && d.SessionID != session) {
			return ErrConflict
		}
		d.RemotePlayback = cmd.RemotePlayback
		d.SessionID = session
		if resp.Position != nil {
			d.Position = *resp.Position
		}
		d.SampleMS = now
		if op.fansOut() && r.join(op, d, now) {
			op.Joined++
			r.matchTransport(op, d, now)
		}
	default:
		if resp.Result != resultApplied {
			return ErrInvalid
		}
		d.Paused = cmd.Paused
		d.Position = cmd.Position
		d.SampleMS = cmd.ExecuteAtMS
		if resp.Position != nil {
			d.Position = *resp.Position
			d.SampleMS = now
		}
		op.Joined++
		delete(op.Commands, who)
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
	state := r.commanded(src, now+transportLeadMS)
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
	r.Operations = append(r.Operations, op)
}

// launch starts one screen of a group where its source is now.
func (r *room) launch(op *operation, stage, id string, now int64) {
	src := r.playing(op)
	if src == nil || src.Until <= now {
		r.skip(op, id, reasonSourceChanged)
		op.settle(now)
		return
	}
	op.Playback = src.at(now)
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
	if op.State.Reason != "" {
		op.finish(op.State.Reason, now)
		return nil
	}
	switch cmd.Action {
	case commandOffer:
		src := r.Devices[op.Request.SourceID]
		if src == nil || src.SessionID != op.Request.SessionID || src.Until <= now {
			op.finish(reasonSourceChanged, now)
			return nil
		}
		if !r.targetsIdle(op, now) {
			op.finish("destination_changed", now)
			return nil
		}
		op.Playback = src.at(now)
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
	for _, id := range op.Request.TargetIDs {
		if d := r.Devices[id]; d == nil || d.Until <= now || d.SessionID != "" {
			return false
		}
	}
	return true
}

func (r *room) abort(op *operation, reason string, now int64) {
	// An explicit refusal before presentation permits restoration. A lost
	// response is ambiguous and must never trigger another simultaneous play.
	if op.Request.Action == actionMove && op.Stage == commandStart && reason == statusFailed {
		if r.restoreSource(op, now) {
			return
		}
	}
	if op.Request.Action == actionMove {
		r.skip(op, op.Request.TargetIDs[0], reason)
	}
	op.finish(reason, now)
}

func (r *room) restoreSource(op *operation, now int64) bool {
	src := r.Devices[op.Request.SourceID]
	if src == nil || src.SessionID != "" || src.Until <= now {
		return false
	}
	r.skip(op, op.Request.TargetIDs[0], "")
	r.dispatch(op, commandRestore, []string{src.ID}, now)
	return true
}

func (r *room) detach(d *device, now int64) {
	group, was := d.GroupID, r.commanded(d, now)
	d.RemotePlayback = RemotePlayback{}
	d.Duration, d.Unconfirmed = 0, false
	d.GroupID = ""
	d.Leader = false
	if group == "" {
		return
	}
	var remaining []*device
	for _, other := range r.Devices {
		if other.GroupID == group {
			remaining = append(remaining, other)
		}
	}
	if len(remaining) == 1 {
		remaining[0].GroupID = ""
		remaining[0].Leader = false
	}
	slices.SortFunc(remaining, func(a, b *device) int { return strings.Compare(a.ID, b.ID) })
	if len(remaining) > 1 && !slices.ContainsFunc(remaining, func(m *device) bool { return m.Leader }) {
		// One that had not caught up would take the others back.
		next := slices.IndexFunc(remaining, func(m *device) bool { return inStep(r.commanded(m, now), was) })
		remaining[max(next, 0)].Leader = true
	}
	r.preferTV(group, now)
	// Screens still joining follow one that keeps playing the same title.
	next := slices.IndexFunc(remaining, func(m *device) bool { return m.ContentID == was.ContentID })
	if next < 0 {
		return
	}
	for _, op := range r.Operations {
		if id, _ := op.source(); op.State.Status == statusPending && op.Request.Action == actionAdd && id == d.ID {
			op.From = &origin{remaining[next].ID, remaining[next].SessionID}
		}
	}
}

func (d *device) isTV() bool {
	return d.Platform == platformTVOS || d.Platform == platformAndroidTV || d.Platform == platformRoku
}

func inStep(a, b RemotePlayback) bool {
	return a.ContentID == b.ContentID && a.Paused == b.Paused && math.Abs(a.Position-b.Position) < inStepSeconds
}

// preferTV gives the group a TV to follow. A phone can change its speed by
// amounts nobody hears, and most TVs cannot, so the phone adjusts to the TV.
// A TV that just started, or has yet to seek, has to catch up first. The
// others would follow it back.
func (r *room) preferTV(group string, now int64) bool {
	if group == "" {
		return false
	}
	var lead, tv *device
	for _, d := range r.Devices {
		if d.GroupID == group && d.Leader {
			lead = d
		}
	}
	if lead == nil || lead.isTV() {
		return false
	}
	at := r.commanded(lead, now)
	for _, d := range r.Devices {
		if d.GroupID == group && d.isTV() && !r.owes(d.ID) && inStep(r.commanded(d, now), at) && (tv == nil || d.ID < tv.ID) {
			tv = d
		}
	}
	if tv == nil {
		return false
	}
	lead.Leader, tv.Leader = false, true
	return true
}

// A destination can present while the source changes titles. Acknowledge
// that frame and track it independently, without attaching the new title.
func (r *room) join(op *operation, d *device, now int64) bool {
	src := r.playing(op)
	if src == nil || src.ContentID != d.ContentID {
		op.State.Reason = reasonSourceChanged
		return false
	}
	if src.GroupID == "" {
		group := cmp.Or(op.Group, op.Request.ID)
		if was := src.Was; was != nil && was.Until > now && was.ContentID == src.ContentID {
			// A screen of its last group may still return to it.
			group = was.GroupID
		}
		src.GroupID, src.Leader = group, true
	}
	d.GroupID = src.GroupID
	d.Leader = false
	r.preferTV(d.GroupID, now)
	return true
}
