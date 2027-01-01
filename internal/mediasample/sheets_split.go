package mediasample

import (
	"context"
	"sync"
	"sync/atomic"
)

// A keyframes-only read gains little from decoder threads: consecutive list
// entries are independent keyframes, but one ffmpeg demuxes, decodes, scales
// and writes them mostly one after another. A software Sheets list can
// instead be split between several ffmpeg processes (Request.Readers), each
// reading a consecutive run of the samples with its share of the request's
// threads.
//
// What a single read loses decides how a file is read again (see samples),
// and a split can hide that: every reader's fresh decoder keeps its first
// keyframe, so an open-GOP H.264 list that decodes almost nothing would come
// back with a few cells more, enough for the repairs to pass it off as whole
// instead of the window recovering every sample. A split in which a reader
// fails, or that leaves more than maxFilledShare of the entries without a
// frame, is therefore thrown away and one ffmpeg reads the whole list. Fewer
// missing cells go to the repairs, as after a single read: open-GOP HEVC
// often loses one or two in a hundred.
//
// Only a list whose every entry starts at a known keyframe is split (see
// keyframes.go). Which frame a sample-time entry gives, and the time ffmpeg
// writes on it, depend on the entries around it: a shorter list can miss a
// repair the whole list gets, or show a frame from after the sample.
//
// A keyframe list is abandoned for sample times by the same signs as in a
// single read, a dropped or reordered keyframe (see keyframeSheets), as soon
// as any reader shows one.

// minReaderEntries is the fewest list entries worth another ffmpeg process,
// which has to open and probe the input again.
const minReaderEntries = 8

// sheetReaders is how many ffmpeg processes read plan's list: no more than
// the request has threads for. Hardware attempts keep one: they reserved one
// decode session on their device.
func (a attemptRun) sheetReaders(req Request, plan listPlan) int {
	if req.Samples == nil || a.attempt.Hardware || !plan.byKeyframe {
		return 1
	}
	readers := min(req.Readers, len(plan.entries)/minReaderEntries)
	if req.Threads > 0 {
		readers = min(readers, req.Threads)
	}
	return max(1, readers)
}

// planPart is the part of a list one reader reads: the samples from first on
// that its times and plan cover.
type planPart struct {
	first int
	times []float64
	plan  listPlan
}

// split divides the plan's samples into n runs with about as many entries
// each. Each run starts at a sample with an entry of its own.
func (p listPlan) split(times []float64, n int) []planPart {
	parts := make([]planPart, 0, n)
	cell := 0
	for i := range n {
		from, to := i*len(p.entries)/n, (i+1)*len(p.entries)/n
		first := cell
		var entry []int
		for ; cell < len(times) && p.entry[cell] < to; cell++ {
			e := p.entry[cell]
			if e >= 0 {
				e -= from
			}
			entry = append(entry, e)
		}
		parts = append(parts, planPart{
			first: first,
			times: times[first:cell],
			plan:  listPlan{inputStart: p.inputStart, entries: p.entries[from:to], entry: entry},
		})
	}
	return parts
}

// readSplit reads whole's list with n ffmpeg processes at once and merges
// their frames into whole. It reports false, leaving whole untouched, when
// the list needs a single read or was abandoned.
func (a attemptRun) readSplit(req Request, whole *sheetAssembler, n int) bool {
	ctx, cancel := context.WithCancel(a.attemptCtx)
	defer cancel()
	run := a
	run.attemptCtx = ctx
	if req.Threads > 0 {
		req.Threads /= n
	}
	var failed atomic.Bool
	var wg sync.WaitGroup
	// One tile per canvas: a part holds only the frames it decoded.
	tile := *req.Sheets
	tile.Columns, tile.Rows = 1, 1
	parts := whole.plan.split(whole.times, n)
	assemblers := make([]*sheetAssembler, len(parts))
	for i, part := range parts {
		assembler := newSheetAssembler(tile, part.times, true, 0, whole.span)
		assembler.plan = part.plan
		assembler.onDisorder = whole.onDisorder
		assemblers[i] = assembler
		wg.Go(func() {
			partReq := req
			partReq.Samples = &Samples{Seconds: part.times}
			if !run.readPart(partReq, assembler, whole.onDisorder) {
				failed.Store(true)
				cancel()
			}
		})
	}
	wg.Wait()
	if failed.Load() || a.attemptCtx.Err() != nil {
		return false
	}
	missing := 0
	for _, assembler := range assemblers {
		missing += assembler.missingEntries()
	}
	if float64(missing) > maxFilledShare*float64(len(whole.plan.entries)) {
		return false
	}
	for i, part := range parts {
		whole.merge(part.first, assemblers[i])
	}
	return true
}

// readPart runs one reader's ffmpeg into assembler and reports whether it
// finished. onDrop, when set, is called once the decoder drops a keyframe.
func (a attemptRun) readPart(req Request, assembler *sheetAssembler, onDrop func()) bool {
	args, stdin, err := buildSheetsArgs(req, a.attempt, a.hw, assembler.plan.entries, a.sheetsGraph, "", sampledSheetsList)
	if err != nil {
		return false
	}
	watch := func(line string) {
		if onDrop != nil && droppedKeyframe(line) {
			onDrop()
		}
	}
	return a.exec(req, args, stdin, assembler, watch, assembler.line) == nil && assembler.close() == nil
}

// missingEntries counts the samples whose list entry gave no frame.
func (a *sheetAssembler) missingEntries() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	missing := 0
	for cell, entry := range a.plan.entry {
		if entry >= 0 && !a.placed(cell) {
			missing++
		}
	}
	return missing
}

// merge moves the frames of a closed part, whose first sample is a's cell
// first and whose canvases hold one tile each, into a.
func (a *sheetAssembler) merge(first int, part *sheetAssembler) {
	part.mu.Lock()
	defer part.mu.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := range part.times {
		if !part.placed(i) {
			continue
		}
		frame := part.canvas(i).read(0)
		delete(part.open, i)
		if a.setCell(first+i, frame) {
			a.decoded++
			a.sources[first+i] = part.sources[i]
		}
	}
}
