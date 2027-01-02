package remote

import (
	"cmp"
	"math"
	"slices"
	"strings"
)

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

func (r *room) detach(d *device, now int64) {
	group, was := d.GroupID, r.wanted(d, now)
	for _, op := range r.Operations {
		if id, _ := op.source(); id == d.ID && op.State.Status == statusPending && op.Request.Action == actionTune && op.fansOut() {
			op.Joined-- // The source no longer plays what the rooms come for.
		}
	}
	r.release(d.ID, nil, now)
	r.excuse(d.ID)
	d.RemotePlayback = RemotePlayback{}
	d.Duration, d.Unconfirmed, d.Opening = 0, false, nil
	d.show(nil)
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
		// One that had not caught up would take the others back. Between two
		// episodes nobody is in step, and the one furthest along leads.
		slices.MaxFunc(remaining, func(a, b *device) int {
			x, y := r.commanded(a, now), r.commanded(b, now)
			return cmp.Or(compareBool(inStep(x, was), inStep(y, was)), compareBool(x.Paused == was.Paused, y.Paused == was.Paused), cmp.Compare(x.Position, y.Position))
		}).Leader = true
	}
	r.preferTV(group, now)
	// Screens still joining follow one that keeps playing the same title.
	remaining = slices.DeleteFunc(remaining, func(m *device) bool { return !m.title().is(was.title()) })
	if len(remaining) == 0 {
		return
	}
	next := remaining[max(slices.IndexFunc(remaining, func(m *device) bool { return m.Leader }), 0)]
	for _, op := range r.Operations {
		if id, _ := op.source(); op.State.Status == statusPending && (op.Request.Action == actionAdd || op.Request.Action == actionTune && op.fansOut()) && id == d.ID {
			op.From = &origin{next.ID, next.SessionID}
		}
	}
}

func (d *device) isTV() bool {
	return d.Platform == platformTVOS || d.Platform == platformAndroidTV || d.Platform == platformRoku
}

func compareBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return 1
	}
	return -1
}

func inStep(a, b RemotePlayback) bool {
	return a.title().is(b.title()) && a.Paused == b.Paused && math.Abs(a.Position-b.Position) < inStepSeconds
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
	if slices.ContainsFunc(r.Operations, func(op *operation) bool {
		return op.State.Status == statusPending && slices.Contains(op.Missed, lead.ID)
	}) {
		return false // Whoever carries out that control leads.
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
	if src == nil || !src.title().is(d.title()) || r.outstanding(src.ID) == commandYield {
		op.State.Reason = reasonSourceChanged
		return false
	}
	if src.GroupID == "" {
		group := cmp.Or(op.Group, op.Request.ID)
		if was := src.Was; was != nil && was.Until > now && was.is(src.title()) {
			// A screen of its last group may still return to it.
			group = was.GroupID
		}
		r.regroup(group, src, d, now)
		return true
	}
	d.GroupID = src.GroupID
	d.Leader = false
	r.preferTV(d.GroupID, now)
	return true
}

// passLead gives the lead to a screen that carried out a control its leader
// missed. The others would follow the leader back. A leader with a newer
// control on its way keeps the lead.
func (r *room) passLead(op *operation, now int64) {
	state := op.Playback
	state.elapse(op.At, now)
	missed := slices.IndexFunc(op.Missed, func(id string) bool {
		d := r.Devices[id]
		return d != nil && d.Leader && d.title().is(state.title()) && !transport(r.outstanding(id)) && !r.waits(id) && !inStep(r.commanded(d, now), state)
	})
	if missed < 0 {
		return
	}
	d := r.Devices[op.Missed[missed]]
	for _, id := range r.groupMembers(d) {
		m := r.Devices[id]
		if m != d && !r.owes(id) && inStep(r.commanded(m, now), state) {
			d.Leader, m.Leader = false, true
			r.preferTV(d.GroupID, now)
			return
		}
	}
}
