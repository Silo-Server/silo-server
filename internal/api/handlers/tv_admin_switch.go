package handlers

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/tv"
)

const (
	// liveSwitchChunk is how many channels of one live source one switch
	// by id takes.
	liveSwitchChunk = livetv.MaxSwitchChannelIDs
	// tvSwitchBudget is how long one switch by filter may run in all. It is
	// under the server's write timeout (two minutes), so the answer is
	// always sent: what the time did not reach is counted as not done.
	tvSwitchBudget = 90 * time.Second
	// tvSwitchLock is the advisory lock one switch by filter holds, so two
	// runs, on one server or two, never interleave.
	tvSwitchLock int64 = 0x7476_7377_6974_6368 // "tvswitch"
)

// SwitchAdminTVChannels turns every channel the filter keeps on, or off: the
// way an administrator acts on a whole filtered list without its ids ever
// leaving the server. It is not one write. Scheduled channels are edited as
// UpdateAdminTVChannels edits them, a batch at a time; a live source's
// channels are switched by the source's own switch, the whole source in one
// write when the filter keeps all of it.
//
// One switch runs at a time on all the servers (tv.ErrSwitchRunning for a
// second). A run does not end with the request that began it: it goes on to
// its own time limit, so a request canceled or timed out leaves a finished
// run. A write that fails does not stop the rest. The result counts the
// channels changed, those already as asked, and those that should have been
// changed and were not, with why; the same is written to the audit log, so
// an administrator can find what a run did after the page that began it is
// gone. An error is returned only when nothing was attempted.
//
// expected, when set, is how many channels the caller was shown the filter
// keeps; when it keeps another number now nothing is switched
// (tv.ErrSwitchCountChanged), so what is switched is what was shown. A live
// source is then switched by the ids counted and never whole, which would
// take in channels a refresh added since.
func (h *TVAdminHandler) SwitchAdminTVChannels(ctx context.Context, filter tv.AdminChannelFilter, enabled bool, expected *int) (tv.ChannelSwitchResult, error) {
	// The run keeps the request's values (who acts, for the audit rows) and
	// not its end.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), h.switchBudget)
	defer cancel()
	release, err := h.lockSwitch(ctx)
	if err != nil {
		return tv.ChannelSwitchResult{}, err
	}
	defer release()

	matched, targets, err := h.channels.SwitchTargets(ctx, filter, enabled)
	if err != nil {
		return tv.ChannelSwitchResult{}, err
	}
	if expected != nil && *expected != matched {
		return tv.ChannelSwitchResult{}, tv.ErrSwitchCountChanged
	}
	result := tv.ChannelSwitchResult{Matched: matched}
	// A filter that keeps every channel of its sources, or every one of
	// them that is not yet as asked ("off" when turning on), asks for whole
	// sources: switching all of a source does exactly what it asks.
	rest := filter
	if rest.Enabled != nil && *rest.Enabled != enabled {
		rest.Enabled = nil
	}
	run := tvSwitchRun{h: h, enabled: enabled, whole: rest.Whole() && expected == nil, result: &result, rebuildUntil: h.now().Add(h.bulkRebuildBudget)}
	for _, target := range targets {
		if target.SourceID == tv.ScheduledSourceID {
			run.scheduled(ctx, target.IDs)
		} else {
			run.live(ctx, target.SourceID, target.IDs)
		}
	}
	h.recordSwitch(ctx, filter, enabled, result)
	return result, nil
}

// lockSwitch takes the lock one switch holds, on a connection of its own
// for as long as the run lasts.
func (h *TVAdminHandler) lockSwitch(ctx context.Context) (release func(), err error) {
	conn, err := h.pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, tvSwitchLock).Scan(&locked); err != nil || !locked {
		conn.Release()
		if err == nil {
			err = tv.ErrSwitchRunning
		}
		return nil, err
	}
	return func() {
		// Released whatever became of the run's context, within a time of
		// its own: a connection that does not answer is closed, and the
		// lock goes with its session.
		unlock, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, err := conn.Exec(unlock, `SELECT pg_advisory_unlock($1)`, tvSwitchLock); err != nil {
			_ = conn.Conn().Close(unlock)
		}
		conn.Release()
	}, nil
}

// tvSwitchRun is one switch by filter in progress.
type tvSwitchRun struct {
	h       *TVAdminHandler
	enabled bool
	// whole says the filter keeps every channel of the sources it names.
	whole  bool
	result *tv.ChannelSwitchResult
	// rebuildUntil is when the run stops rebuilding the timelines of the
	// scheduled channels it turns on and leaves them to the background.
	rebuildUntil time.Time
}

// failed records channels the run did not change, and logs why.
func (r tvSwitchRun) failed(ctx context.Context, source string, count int, err error) {
	reason := tv.SwitchFailedError
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		reason = tv.SwitchFailedOutOfTime
	case errors.Is(err, tv.ErrStaleRevision):
		reason = tv.SwitchFailedChanged
	case errors.Is(err, livetv.ErrNotFound), errors.Is(err, tv.ErrNotFound):
		reason = tv.SwitchFailedSourceGone
	case errors.Is(err, livetv.ErrNotAvailable):
		reason = tv.SwitchFailedLiveUnavailable
	}
	slog.WarnContext(ctx, "TV channel switch by filter left channels unchanged", "component", "tv",
		"tv_source_id", source, "channels", count, "reason", reason, "error", err)
	r.result.Failed += count
	// One entry a source and reason, however many batches failed.
	for i := range r.result.Failures {
		if r.result.Failures[i].SourceID == source && r.result.Failures[i].Reason == reason {
			r.result.Failures[i].Count += count
			return
		}
	}
	r.result.Failures = append(r.result.Failures, tv.ChannelSwitchFailure{SourceID: source, Count: count, Reason: reason})
}

// scheduled switches the scheduled channels, a batch at a time. A batch is
// all or nothing, so when one fails its channels are tried one by one: a
// channel another write changed or deleted meanwhile costs itself, never
// its batch or the run.
func (r tvSwitchRun) scheduled(ctx context.Context, ids []string) {
	done := 0
	for batch := range slices.Chunk(ids, tv.MaxBulkChannelEdits) {
		if ctx.Err() != nil {
			break
		}
		if err := r.edit(ctx, batch); err != nil {
			// Out of time: what is left is counted once below, not tried
			// two hundred more times.
			if ctx.Err() != nil {
				break
			}
			for i, id := range batch {
				if ctx.Err() != nil {
					done += i
					goto left
				}
				// One deleted between its read and its write is gone, not failed.
				if err := r.edit(ctx, []string{id}); err != nil && !errors.Is(err, tv.ErrNotFound) {
					r.failed(ctx, "", 1, err)
				}
			}
		}
		done += len(batch)
	}
left:
	if left := len(ids) - done; left > 0 {
		r.failed(ctx, "", left, ctx.Err())
	}
}

// edit turns the scheduled channels named on or off in one write, reading
// each as it is now. One deleted since, or already as asked, is passed over.
func (r tvSwitchRun) edit(ctx context.Context, ids []string) error {
	edits := make([]tv.Channel, 0, len(ids))
	for _, id := range ids {
		channel, err := r.h.repo.GetChannel(ctx, id)
		switch {
		case errors.Is(err, tv.ErrNotFound):
			continue
		case err != nil:
			return err
		case channel.Enabled != r.enabled:
			channel.Enabled = r.enabled
			edits = append(edits, channel)
		}
	}
	if len(edits) == 0 {
		return nil
	}
	// What is left of the run's rebuild time; none left means the
	// timelines of the channels turned on are left to the background.
	budget := max(r.rebuildUntil.Sub(r.h.now()), time.Nanosecond)
	written, err := r.h.updateAdminTVChannels(ctx, edits, budget)
	if err != nil {
		if batch, ok := err.(*tv.BatchError); ok { //nolint:errorlint // the service returns it unwrapped
			err = batch.Err
		}
		return err
	}
	r.result.Changed += len(written)
	for _, channel := range written {
		for _, warning := range channel.Warnings {
			if warning == tv.WarningScheduleNotBuilt {
				r.result.Unbuilt++
			}
			if !slices.Contains(r.result.Warnings, warning) {
				r.result.Warnings = append(r.result.Warnings, warning)
			}
		}
	}
	return nil
}

// live switches channels of one live source: the whole source in one write
// when the filter keeps all of it, else the channels named, a batch at a
// time.
func (r tvSwitchRun) live(ctx context.Context, source string, ids []string) {
	switch {
	case ctx.Err() != nil:
		r.failed(ctx, source, len(ids), ctx.Err())
	case r.h.liveSwitch == nil:
		r.failed(ctx, source, len(ids), livetv.ErrNotAvailable)
	case r.whole:
		// One write, one audit row and one cue for the source, however
		// many channels it has.
		changed, err := r.h.liveSwitch(ctx, source, true, nil, r.enabled)
		if err != nil {
			r.failed(ctx, source, len(ids), err)
			return
		}
		// The whole source as it is when its row is taken: a refresh that
		// landed since the list was read may have added channels, which
		// "every channel of this source" covers. They are counted as kept
		// and changed, so the answer never changes more than it kept.
		if more := changed - len(ids); more > 0 {
			r.result.Matched += more
		}
		r.result.Changed += changed
	default:
		done := 0
		for batch := range slices.Chunk(ids, liveSwitchChunk) {
			if ctx.Err() != nil {
				break
			}
			changed, err := r.h.liveSwitch(ctx, source, false, batch, r.enabled)
			if err != nil {
				// One switch is one write: none of the batch changed.
				r.failed(ctx, source, len(batch), err)
			} else {
				r.result.Changed += changed
			}
			done += len(batch)
		}
		if left := len(ids) - done; left > 0 {
			r.failed(ctx, source, left, ctx.Err())
		}
	}
}

// tvFilterAudit is a filter as an audit row shows it: what it was asked with,
// by the list's names.
func tvFilterAudit(filter tv.AdminChannelFilter) map[string]any {
	kept := map[string]any{}
	if filter.Search != "" {
		kept["q"] = filter.Search
	}
	if filter.Enabled != nil {
		kept["enabled"] = *filter.Enabled
	}
	if filter.Kind != "" {
		kept["kind"] = filter.Kind
	}
	if filter.SourceID != "" {
		kept["source_id"] = filter.SourceID
	}
	if filter.SourceGroup != "" {
		kept["source_group"] = filter.SourceGroup
	}
	if filter.CollectionID != "" {
		kept["collection_id"] = filter.CollectionID
	}
	if filter.Uncollected {
		kept["uncollected"] = true
	}
	if filter.HasRule != nil {
		kept["has_rule"] = *filter.HasRule
	}
	if filter.SourceEnabled != nil {
		kept["source_enabled"] = *filter.SourceEnabled
	}
	if filter.Available {
		kept["available"] = true
	}
	if filter.SharesNumber {
		kept["shares_number"] = true
	}
	return kept
}

// recordSwitch writes what a run did to the audit log, in a write of its
// own after the run: a run that changed nothing and failed nothing is not a
// change and records nothing. It is recorded even when the request that
// began the run is gone, which is when it is needed.
func (h *TVAdminHandler) recordSwitch(ctx context.Context, filter tv.AdminChannelFilter, enabled bool, result tv.ChannelSwitchResult) {
	slog.InfoContext(ctx, "TV channel switch by filter finished", "component", "tv", "enabled", enabled,
		tvSwitchAuditMatched, result.Matched, "changed", result.Changed, tvSwitchAuditFailed, result.Failed, "unbuilt", result.Unbuilt)
	if result.Changed == 0 && result.Failed == 0 {
		return
	}
	kept := tvFilterAudit(filter)
	// A field a number, so the log and the page read each as it is; the
	// filter and the failures as the list names them.
	failures := make([]string, 0, len(result.Failures))
	for _, failure := range result.Failures {
		failures = append(failures, fmt.Sprintf("%s:%d:%s", cmp.Or(failure.SourceID, tv.ScheduledSourceID), failure.Count, failure.Reason))
	}
	filterText, err := json.Marshal(kept)
	if err != nil {
		filterText = []byte("{}")
	}
	outcome := map[string]any{
		"enabled": enabled, "filter": string(filterText), tvSwitchAuditMatched: result.Matched, "changed": result.Changed,
		"already": max(result.Matched-result.Changed-result.Failed, 0), tvSwitchAuditFailed: result.Failed, "unbuilt": result.Unbuilt,
		"failures": failures,
	}
	// Its own time: the run's may be spent.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	err = h.write(ctx, func(_ *tv.Repository, tx pgx.Tx) ([]*auditmutation.Entry, error) {
		return tvAuditEntries(auditmutation.RecordMutation(ctx, tx, auditmutation.ActionTVChannelsSwitched, auditmutation.TargetTVChannel,
			tvSwitchAuditTarget, http.StatusOK, auditmutation.Changes(nil, outcome)))
	})
	if err != nil {
		slog.ErrorContext(ctx, "TV channel switch by filter could not be written to the audit log", "component", "tv", "error", err)
	}
}

const (
	// tvSwitchAuditTarget is the target a switch's audit row names: a
	// switch is of a filter, not of one channel.
	tvSwitchAuditTarget = "filter"
	// tvSwitchAuditFailed is the field of the row, and of the log line,
	// that counts what a run did not change.
	tvSwitchAuditFailed  = "failed"
	tvSwitchAuditMatched = "matched"
)
