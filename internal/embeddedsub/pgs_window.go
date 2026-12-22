package embeddedsub

import (
	"context"
	"slices"
	"time"
)

const (
	// PGSSegmentPCS is the type of a presentation composition segment.
	PGSSegmentPCS = 0x16
	// MaxPGSLeadIn is how far before a window's first packet its PGS lead-in
	// may start; a window cut from a cached .sup counts from its position.
	MaxPGSLeadIn = maxLookback
	// PGSLeadInWait bounds how long a window waits for its lead-in, from the
	// source or a cached .sup, so that slow storage costs it the lead-in, not
	// the window itself.
	PGSLeadInWait = 3 * time.Second

	pgsCodecID          = "S_HDMV/PGS"
	pgsSegmentHeader    = 3 // type and size
	pgsStateOffset      = 7
	pgsObjectsOffset    = 10
	pgsAcquisitionPoint = 0x40
	pgsEpochStart       = 0x80
)

// PGSDecoderReset reports whether a PGS presentation composition segment's
// payload starts an epoch or is an acquisition point. Its display set
// carries every palette and object it shows, so a decoder can start there;
// a normal one may place objects any earlier set of its epoch defined.
func PGSDecoderReset(pcs []byte) bool {
	return len(pcs) > pgsStateOffset && pcs[pgsStateOffset]&(pgsEpochStart|pgsAcquisitionPoint) != 0
}

// pgsComposition returns the presentation composition a packet starts with,
// or nil. Files muxed by an older FFmpeg hold one segment per packet.
func (p Packet) pgsComposition() []byte {
	if len(p.Data) <= pgsSegmentHeader+pgsObjectsOffset || p.Data[0] != PGSSegmentPCS {
		return nil
	}
	return p.Data[pgsSegmentHeader:]
}

// needsPGSLeadIn reports whether a window's packets, in file order, place
// objects before the first one a decoder can start from.
func needsPGSLeadIn(window []Packet) bool {
	for _, p := range window {
		pcs := p.pgsComposition()
		if PGSDecoderReset(pcs) {
			return false
		}
		if pcs != nil && pcs[pgsObjectsOffset] > 0 {
			return true
		}
	}
	return false
}

// pgsLeadInTime is how long a window waits for its lead-in.
func pgsLeadInTime(ctx context.Context) time.Duration {
	if deadline, ok := ctx.Deadline(); ok {
		return min(PGSLeadInWait, time.Until(deadline)/2)
	}
	return PGSLeadInWait
}

// pgsLeadIn returns the packets from the last one a decoder can start from
// up to the window's first packet. read holds the packets already read, and
// done the cues they came from. It returns nil when it finds none within
// MaxPGSLeadIn, wait and the read's budgets: the window is still good from its
// next epoch on. A cue whose read failed only rules out what is behind it, but
// one still being read when wait is over costs the window the whole lead-in.
func (m *matroskaRead) pgsLeadIn(ctx context.Context, wait time.Duration, first Packet, read []Packet, done []bool, concurrency int) (leadIn []Packet, cuesRead int) {
	// The last quarter is for reads already sent to finish in.
	ctx, cancel := context.WithTimeout(ctx, wait-wait/4)
	defer cancel()

	// The cues from the window's first packet back, latest first.
	cues := m.t.Cues
	var before []int
	for i, c := range cues {
		if c.Time <= first.PTS && c.Time >= satSub(first.PTS, MaxPGSLeadIn) {
			before = append(before, i)
		}
	}
	slices.SortFunc(before, func(a, b int) int {
		if cues[a].Time != cues[b].Time {
			return cmpInt(int64(cues[b].Time), int64(cues[a].Time))
		}
		return compareCues(cues[b], cues[a])
	})

	next, failed := 0, false
	for batch := concurrency; ; batch *= 2 {
		for next < len(before) && done[before[next]] {
			next++
		}
		// Only what follows the last unread cue is known to be complete.
		if next > 0 {
			if leadIn := packetsFromPGSReset(read, cues[before[next-1]].Time, first); leadIn != nil {
				return leadIn, cuesRead
			}
		}
		if failed || next == len(before) {
			return nil, cuesRead
		}
		var sel []int
		for _, i := range before[next:] {
			if len(sel) == batch {
				break
			}
			if !done[i] {
				sel = append(sel, i)
			}
		}
		if m.budget.take(len(sel)*cueMetadataBytes) != nil {
			return nil, cuesRead
		}
		jobs := m.jobs(sel)
		// Kept here too, since a batch cut short returns no results.
		results := make([]jobResult, len(jobs))
		intact := make([]bool, len(jobs))
		_, err := runPacketJobs(ctx, len(jobs), concurrency, func(jobCtx context.Context, j int) jobResult {
			results[j] = m.do(jobCtx, jobs[j])
			intact[j] = results[j].err == nil && len(results[j].damage) == 0
			return results[j]
		})
		failed = err != nil
		cuesRead += len(sel)
		for j, jr := range results {
			if !intact[j] {
				failed = true
				break
			}
			read = append(read, jr.packets...)
			for _, i := range jobs[j].cues {
				done[i] = true
			}
		}
	}
}

// packetsFromPGSReset returns the packets stored before first, from the last
// decoder reset among those that start at since or later; nil without one.
func packetsFromPGSReset(packets []Packet, since time.Duration, first Packet) []Packet {
	reset := int64(-1)
	for _, p := range packets {
		if p.PTS >= since && p.pos < first.pos && p.pos > reset && PGSDecoderReset(p.pgsComposition()) {
			reset = p.pos
		}
	}
	if reset < 0 {
		return nil
	}
	var out []Packet
	for _, p := range packets {
		if p.pos >= reset && p.pos < first.pos {
			out = append(out, p)
		}
	}
	return out
}
