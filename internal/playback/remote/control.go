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

	leaseMS         = 45_000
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
}
type device struct {
	RemoteDevice
	Login    string
	Until    int64
	SampleMS int64
}
type operation struct {
	Owner    string
	Request  OperationRequest
	State    RemoteOperation
	Members  []string
	Playback RemotePlayback
	Stage    string
	Deadline int64
	Commands map[string]RemoteCommand
	Replies  map[string]answer
}
type answer struct {
	DeviceID string
	Request  ResponseRequest
}

func (d *device) at(now int64) RemotePlayback {
	p := d.RemotePlayback
	if p.SessionID != "" && !p.Paused && d.SampleMS != 0 && now > d.SampleMS {
		p.Position += float64(now-d.SampleMS) / 1000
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
		view.RemotePlayback = d.at(now)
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
	for _, id := range append(slices.Clone(op.Members), targets...) {
		for _, prev := range r.Operations {
			if prev.State.Status == statusPending && (slices.Contains(prev.Members, id) || slices.Contains(prev.Request.TargetIDs, id)) {
				return ErrConflict
			}
		}
	}
	switch req.Action {
	case actionMove, actionAdd:
		if !op.validDestinations() {
			return ErrInvalid
		}
		if !r.targetsIdle(op, now) {
			return ErrConflict
		}
		r.dispatch(op, commandOffer, targets, now)
	case actionRemove, actionOnly:
		if len(targets) != 1 || len(op.Members) < 2 || !slices.Contains(op.Members, targets[0]) {
			return ErrInvalid
		}
		if req.Action == actionOnly {
			targets = slices.DeleteFunc(slices.Clone(op.Members), func(id string) bool { return id == targets[0] })
		}
		r.dispatch(op, commandStop, targets, now)
	case actionStopAll, actionPlay, actionPause, actionSeek:
		if len(targets) != 0 || (req.Action == actionSeek) != (req.Position != nil) {
			return ErrInvalid
		}
		if req.Action == actionSeek {
			op.Playback.Position = *req.Position
		}
		if req.Action == actionPause {
			op.Playback.Paused = true
		}
		if req.Action == actionPlay {
			op.Playback.Paused = false
		}
		action := req.Action
		if action == actionStopAll {
			action = commandStop
		}
		r.dispatch(op, action, op.Members, now)
	default:
		return ErrInvalid
	}
	return nil
}

func (r *room) dispatch(op *operation, stage string, ids []string, now int64) {
	op.Stage = stage
	op.Commands = make(map[string]RemoteCommand, len(ids))
	op.Deadline = now + 15_000
	switch stage {
	case commandOffer:
		op.Deadline = now + 30_000
	case commandStart, commandRestore:
		// Allow the same startup window as the native player, including fallback.
		op.Deadline = now + 90_000
	}
	for _, id := range ids {
		cmd := RemoteCommand{OperationAction: op.Request.Action, ID: uuid.NewString(), OperationID: op.State.ID, Action: stage, RemotePlayback: op.Playback, ExpiresAtMS: op.Deadline}
		if d := r.Devices[op.Request.SourceID]; d != nil {
			cmd.SourceName = d.Name
		}
		switch stage {
		case commandOffer, commandStart, commandRestore:
			cmd.SessionID = ""
			if stage != commandOffer {
				cmd.PlaybackAttemptID = uuid.NewString()
			}
		default:
			cmd.SessionID = r.Devices[id].SessionID
			if stage == actionPlay || stage == actionPause || stage == actionSeek {
				cmd.ExecuteAtMS = now + 500
			}
		}
		op.Commands[id] = cmd
	}
}

func (op *operation) finish(reason string, now int64) {
	op.State.Status = statusCompleted
	if reason != "" {
		op.State.Status = statusFailed
	}
	op.State.Reason = reason
	op.Deadline = now + receiptLifetime.Milliseconds()
	op.Commands = nil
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
		if resp.Result == resultDeclined && cmd.Action != commandOffer {
			return ErrInvalid
		}
		switch resp.Result {
		case statusFailed, resultDeclined:
			// A failure after dispatch must not discard another screen's
			// pending first frame or stop. Do not publish partial success.
			if cmd.Action != commandOffer && len(op.Commands) > 1 {
				delete(op.Commands, who)
				op.State.Reason = resp.Result
			} else {
				r.abort(op, resp.Result, now)
			}
		default:
			if err := r.apply(op, cmd, who, resp, session, now); err != nil {
				return err
			}
		}
		op.Replies[cmd.ID] = answer{who, resp}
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
	case commandYield, commandStop:
		if resp.Result != resultEnded {
			return ErrConflict
		}
		if resp.Position != nil {
			op.Playback.Position = *resp.Position
		}
		r.detach(d)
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
		if op.Request.Action == actionAdd {
			r.join(op, d)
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
	}
	delete(op.Commands, who)
	if len(op.Commands) > 0 {
		return nil
	}
	return r.advance(op, cmd, now)
}

func (op *operation) validDestinations() bool {
	n := len(op.Request.TargetIDs)
	if op.Request.Action == actionMove {
		return n == 1 && len(op.Members) == 1
	}
	return n > 0 && len(op.Members)+n <= maxScreens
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
		if op.Request.Action == actionMove {
			r.dispatch(op, commandYield, []string{src.ID}, now)
		} else {
			r.dispatch(op, commandStart, op.Request.TargetIDs, now)
		}
	case commandYield:
		if !r.targetsIdle(op, now) {
			r.dispatch(op, commandRestore, []string{op.Request.SourceID}, now)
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
		src := r.Devices[op.Request.SourceID]
		if src != nil && src.SessionID == "" && src.Until > now {
			r.dispatch(op, commandRestore, []string{src.ID}, now)
			return
		}
	}
	op.finish(reason, now)
}

func (r *room) detach(d *device) {
	group := d.GroupID
	d.RemotePlayback = RemotePlayback{}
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
	if len(remaining) > 1 && !slices.ContainsFunc(remaining, func(m *device) bool { return m.Leader }) {
		slices.MinFunc(remaining, func(a, b *device) int { return strings.Compare(a.ID, b.ID) }).Leader = true
	}
}

// A destination can present while the source changes titles. Acknowledge
// that frame and track it independently, without attaching the new title.
func (r *room) join(op *operation, d *device) {
	src := r.Devices[op.Request.SourceID]
	if src == nil || src.SessionID != op.Request.SessionID {
		op.State.Reason = reasonSourceChanged
		return
	}
	if src.GroupID == "" {
		src.GroupID = op.Request.ID
		src.Leader = true
	}
	d.GroupID = src.GroupID
}
