package hub

import (
	"errors"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// An ingest's health as the playback reports show it (Hub.IngestReport):
// its feed's redials and outage time, its replans, and the bitrate coming
// into its ring. Kept under the hub's mutex, except the meter, which the
// feed's writes reach without it.

type ingestHealth struct {
	redials    int
	outage     time.Duration
	outageFrom time.Time
	meter      *byteMeter
}

// outputHealth is an output's own part of it.
type outputHealth struct {
	replans   int
	replanned *livetv.Replan
	// pastEpochs are the epochs of the renditions replans replaced.
	pastEpochs int
}

// noteFeedLocked notes a change of the feed's state: a redial begins an
// outage, and the stream ready again ends it.
func (in *ingest) noteFeedLocked(reconnecting bool, now time.Time) {
	switch {
	case reconnecting && in.health.outageFrom.IsZero():
		in.health.redials++
		in.health.outageFrom = now
	case !reconnecting && !in.health.outageFrom.IsZero():
		in.health.outage += now.Sub(in.health.outageFrom)
		in.health.outageFrom = time.Time{}
	}
}

// replanOf is what a replan records: from what, and why. A copy the packager
// found unsafe says so in the new rendition's reasons, and a conversion that was
// too slow ended as that. It reads the renditions, so it is called without the hub's mutex.
func replanOf(from livetv.RenditionPlan, ended, next livetv.Rendition, now time.Time) *livetv.Replan {
	replan := &livetv.Replan{From: livetv.MethodOf(from), Reason: livetv.ReplanStreamChanged, At: now}
	if errors.Is(ended.Err(), livetv.ErrConversionTooSlow) && next.Plan().Height < from.Height {
		replan.Reason = livetv.ReasonTooSlow
	}
	if decision, _, ok := livetv.ReportOf(next); ok && from.VideoCopy {
		for _, reason := range decision.Reasons {
			if reason.Code == livetv.ReasonCopyUnsafe {
				replan.Reason, replan.Value = reason.Code, reason.Value
			}
		}
	}
	return replan
}

// noteReplanLocked records a replan, and the epochs the rendition it
// replaced began, so the ingest's count goes on across renditions.
func (o *output) noteReplanLocked(replan *livetv.Replan, previousEpochs int) {
	o.health.replans++
	o.health.replanned = replan
	o.health.pastEpochs += previousEpochs
}

// IngestReport is livetv.Hub.IngestReport: the decision, stats and
// health of the output an ingest is described by (mainLocked), or false for an
// ingest this hub does not hold or one with no rendition yet.
func (h *Hub) IngestReport(ingestID string) (livetv.PlaybackReport, bool) {
	h.mu.Lock()
	in := h.byID[ingestID]
	if in == nil {
		// An ingest that is ending still answers.
		in = h.ending[ingestID]
	}
	var o *output
	if in != nil {
		o = in.mainLocked()
	}
	return h.reportUnlock(in, o)
}

// SessionReport is livetv.Hub.SessionReport. A session that the hub
// ended still answers until its end is recorded, with what it played.
func (h *Hub) SessionReport(sessionID string) (livetv.PlaybackReport, bool) {
	h.mu.Lock()
	in := h.sessions[sessionID]
	if in == nil {
		left := h.notifying[sessionID]
		if left.direct {
			return h.directReportUnlock(left.in, left.given, left.reading)
		}
		return h.reportUnlock(left.in, left.on)
	}
	if v := in.viewers[sessionID]; v.direct {
		return h.directReportUnlock(in, *v.given.Load(), v.reading)
	}
	return h.reportUnlock(in, in.viewers[sessionID].on)
}

// OutputReports is livetv.Hub.OutputReports.
func (h *Hub) OutputReports(ingestID string) []livetv.PlaybackReport {
	h.mu.Lock()
	in := h.byID[ingestID]
	var running []*output
	if in != nil {
		for _, kind := range []livetv.Output{livetv.OutputCommon, livetv.OutputHEVC} {
			if o := in.outputs[kind]; o != nil && !o.ended {
				running = append(running, o)
			}
		}
	}
	h.mu.Unlock()
	var out []livetv.PlaybackReport
	for _, o := range running {
		h.mu.Lock()
		if report, ok := h.reportUnlock(in, o); ok {
			out = append(out, report)
		}
	}
	return out
}

// reportUnlock is the report of one output. The caller holds h.mu, which it
// lets go: the rendition is asked without it.
func (h *Hub) reportUnlock(in *ingest, o *output) (livetv.PlaybackReport, bool) {
	now := time.Now()
	if in == nil || o == nil || o.rendition == nil {
		h.mu.Unlock()
		return livetv.PlaybackReport{}, false
	}
	rendition := o.rendition
	health := livetv.IngestHealth{Redials: in.health.redials, OutageSeconds: in.health.outage.Seconds(),
		Replans: o.health.replans, Viewers: len(o.viewers)}
	if !in.health.outageFrom.IsZero() {
		health.OutageSeconds += now.Sub(in.health.outageFrom).Seconds()
	}
	replanned := o.health.replanned
	meter := in.health.meter
	pastEpochs := o.health.pastEpochs
	plan, info := o.plan, o.info
	h.mu.Unlock()

	report := livetv.PlaybackReport{IngestID: in.id, RenditionID: rendition.ID(), Health: health, At: now}
	if meter != nil {
		health.InputBitrate = meter.rate(now)
		report.Health.InputBitrate = health.InputBitrate
	}
	var reported bool
	report.Decision, report.Stats, reported = livetv.ReportOf(rendition)
	if !reported {
		report.Decision = livetv.Decision{Source: info, Plan: plan}
	}
	report.Decision.InputBitrate = health.InputBitrate
	report.Health.Epochs = pastEpochs + report.Stats.Epochs
	if replanned != nil {
		copied := *replanned
		report.Decision.Replanned = &copied
	}
	return report, true
}

// epochsOf is the epochs a rendition began; 0 for one that does not say.
func epochsOf(r livetv.Rendition) int {
	if r == nil {
		return 0
	}
	_, stats, _ := livetv.ReportOf(r)
	return stats.Epochs
}

// meterWriter counts what the feed writes into the ring.
type meterWriter struct {
	livetv.BlockWriter
	meter *byteMeter
}

func (w meterWriter) WriteBlocks(p []byte) error {
	w.meter.add(len(p), time.Now())
	return w.BlockWriter.WriteBlocks(p)
}

// meterSpan is how far back the input bitrate is measured.
const (
	meterSpan  = 10 * time.Second
	meterMarks = 11
)

// byteMeter keeps the running byte count once a second, for a rate over the
// last meterSpan.
type byteMeter struct {
	mu    sync.Mutex
	total int64
	marks []meterMark
}

type meterMark struct {
	at    time.Time
	total int64
}

func newByteMeter() *byteMeter { return &byteMeter{} }

func (m *byteMeter) add(n int, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.total += int64(n)
	if k := len(m.marks); k == 0 || now.Sub(m.marks[k-1].at) >= time.Second {
		m.marks = append(m.marks, meterMark{at: now, total: m.total})
		if len(m.marks) > meterMarks {
			m.marks = m.marks[len(m.marks)-meterMarks:]
		}
	}
}

// rate is bits a second over the marks of the last meterSpan; 0 before two
// seconds of input, and once the input stopped for longer than the span.
func (m *byteMeter) rate(now time.Time) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	var first *meterMark
	for i := range m.marks {
		if now.Sub(m.marks[i].at) <= meterSpan {
			first = &m.marks[i]
			break
		}
	}
	if first == nil {
		return 0
	}
	last := m.marks[len(m.marks)-1]
	span := last.at.Sub(first.at).Seconds()
	if span < 2 {
		return 0
	}
	return int64(float64(last.total-first.total) * 8 / span)
}
