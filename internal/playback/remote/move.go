package remote

// leftAt sets where a move continues. Its source reports that, unless the
// viewer asked for something else before the source could act on it.
func (op *operation) leftAt(position *float64, now int64) {
	if op.Request.Action == actionMove && op.At != 0 {
		op.Playback.elapse(op.At, now)
		op.At = now
	} else if position != nil && op.Playback.ChannelID == "" {
		op.Playback.Position = *position
	}
}

func (r *room) abort(op *operation, reason string, now int64) {
	// An explicit refusal before presentation permits restoration. A lost
	// response is ambiguous and must never trigger another simultaneous play.
	refused := reason == statusFailed || reason == reasonUnsupported || reason == reasonStreamLimit || reason == reasonChannel
	if op.Request.Action == actionMove && op.Stage == commandStart && refused {
		if r.restoreSource(op, now) {
			if reason != statusFailed {
				op.State.Reason = reason // Still true once the source plays again.
			}
			return
		}
	}
	if op.Request.Action == actionMove || op.Request.Action == actionLaunch {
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
