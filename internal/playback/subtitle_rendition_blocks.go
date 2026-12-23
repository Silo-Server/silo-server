package playback

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/Silo-Server/silo-server/internal/embeddedsub"
)

// On-demand segments are a couple of seconds long, so converting each one's
// window by itself starts an FFmpeg for nearly every segment of a film.
// Segments share the conversion of the block their window starts in instead,
// and each is cut from it. A block stands in for a window only where the cut
// gives the bytes the window's own conversion would; any other window, and
// any whose block can't be read, is converted by itself.
const (
	// renditionBlock is how far apart blocks start on the cue clock, and
	// renditionBlockOverlap how far one runs into the next, so it holds the
	// whole window of a segment that starts near its end.
	renditionBlock        = 30 * time.Second
	renditionBlockOverlap = 10 * time.Second
	// renditionBlockSlowSpan is the stretch of a track whose blocks are given
	// up once one of them runs out of time, rather than each costing its first
	// segment that wait.
	renditionBlockSlowSpan = 10 * time.Minute
	// renditionBlockClock is how far into the cue clock blocks reach. Past the
	// MPEG-TS rollover, at about 26.5 h, the first cue of what was read picks a
	// segment's epoch (subtitleWindowEpoch), and a block's can be another than
	// its window's.
	renditionBlockClock = 25 * time.Hour
)

var (
	// renditionBlockMaxPackets bounds the packets a block is read for. The
	// block's first segment waits for all of them, two reads each and
	// embeddedsub.DefaultConcurrency at once, where its own window's few take
	// one round. Spoken lines rarely need more; typeset ASS has hundreds.
	renditionBlockMaxPackets = 24
	// renditionBlockWait bounds a block's read and conversion, so a segment
	// on slow storage still has the time its own window's read needs.
	renditionBlockWait = 5 * time.Second
)

// renditionBlockUnfit is kept as the cues of a block whose segments are
// converted one by one. Converted cues start with a WebVTT header or are
// empty, so they never equal it.
var renditionBlockUnfit = []byte("unfit")

// renditionReader reads and converts windows of one track on one cue clock.
type renditionReader struct {
	opts  TranscodeOpts
	idx   *embeddedsub.Index
	track *embeddedsub.Track
	// kept, when set, has the track's kept copy, by ref.
	kept EmbeddedSubtitleSource
	ref  EmbeddedSubtitleRef
	// startTime is the source's start time, which kept windows are relative
	// to, and clockStart the part of it the cue clock leaves out.
	startTime, clockStart time.Duration
}

// cues returns the cues that show in [from, to) on the container's timeline,
// and maybe others around them.
func (r *renditionReader) cues(ctx context.Context, from, to time.Duration) ([]byte, error) {
	// A block and then the window may each be loaded, within one load's time.
	ctx, cancel := context.WithTimeout(ctx, subtitleSegmentProductionWait)
	defer cancel()
	key := renditionCueKey{
		path: r.opts.InputPath, size: r.idx.Size, mtime: r.idx.ModTime.UnixNano(),
		track: r.track.Number, startTime: r.clockStart, from: from, to: to,
	}
	block, slow := key, key
	block.from = renditionBlockStart(from, r.clockStart, renditionBlock)
	block.to, block.block = block.from+renditionBlock+renditionBlockOverlap, true
	slow.from, slow.to, slow.block = renditionBlockStart(from, r.clockStart, renditionBlockSlowSpan), 0, true
	if to <= block.to && block.to-r.clockStart <= renditionBlockClock && r.track.WindowsNest() && !renditionCues.has(slow) &&
		r.track.WindowSplits(block.from, block.to, r.clockStart, renditionBlockMaxPackets) {
		cues, err := renditionCues.get(ctx, block, func(ctx context.Context) ([]byte, error) {
			return r.readBlock(ctx, block.from, block.to, slow)
		})
		// A busy read may be one of this block whose requests all gave up,
		// which ends in its own time; the window's is another read.
		if !errors.Is(err, embeddedsub.ErrReadBusy) && (err != nil || !bytes.Equal(cues, renditionBlockUnfit)) {
			return cues, err
		}
	}
	return renditionCues.get(ctx, key, func(ctx context.Context) ([]byte, error) {
		// The slot bounds the window's reads as well as its conversion.
		if err := acquireRenditionSlot(ctx); err != nil {
			return nil, err
		}
		defer releaseRenditionSlot()
		in, err := r.packets(ctx, from, to)
		if err != nil {
			return nil, err
		}
		return convertRenditionWindow(ctx, in, r.opts.FFmpegPath)
	})
}

// renditionBlockStart is where the stretch of the given length that holds at
// starts. They are aligned to the zero of the cue clock, which starts at
// clockStart.
func renditionBlockStart(at, clockStart, length time.Duration) time.Duration {
	into := (at - clockStart) % length
	if into < 0 {
		into += length
	}
	return at - into
}

// readBlock converts the block [from, to), or answers renditionBlockUnfit
// when its segments have to be converted one by one. One that runs out of time
// is noted under slow.
func (r *renditionReader) readBlock(ctx context.Context, from, to time.Duration, slow renditionCueKey) ([]byte, error) {
	if err := acquireRenditionSlot(ctx); err != nil {
		return nil, err
	}
	defer releaseRenditionSlot()
	blockCtx, cancel := context.WithTimeout(ctx, renditionBlockWait)
	defer cancel()
	in, err := r.packets(blockCtx, from, to)
	var cues []byte
	if err == nil {
		cues, err = convertRenditionWindow(blockCtx, in, r.opts.FFmpegPath)
	}
	if err == nil && (in.KeptUnread || !renditionBlockSplits(in, cues, r.clockStart)) {
		return renditionBlockUnfit, nil
	}
	switch {
	case err == nil, errors.Is(err, embeddedsub.ErrReadBusy):
		return cues, err
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case blockCtx.Err() != nil:
		renditionCues.note(slow)
	}
	// Too large, too slow or unreadable somewhere: only the segments that need
	// the part at fault should answer for it.
	slog.InfoContext(ctx, "on-demand subtitle rendition block not converted; converting its segments one by one", "component", "playback",
		"playback_session_id", r.opts.LogSessionID(), "track_number", r.track.Number, "error", err)
	return renditionBlockUnfit, nil
}

// renditionBlockSplits reports whether cues, a block's conversion, holds one
// cue with text for each of the block's packets, showing exactly when both the
// packet and its index entry say. Each packet then shows in the segments whose
// own windows find it, as the cue it converts to there. FFmpeg can leave out a
// packet, move its cue or give it another duration, depending on the packets
// around it, and a window whose only cue has no text answers without it.
func renditionBlockSplits(in *SubtitlePacketInput, cues []byte, clockStart time.Duration) bool {
	parsed := parseSubtitleRenditionCues(cues)
	for _, p := range in.Packets {
		if in.Index.Container == embeddedsub.ContainerMP4 && bytes.Equal(p.Data, []byte{0, 0}) {
			continue // the gap before the next cue
		}
		if len(parsed) == 0 || !p.MatchesCue() || !hasTimedText([]byte(parsed[0].text)) ||
			p.PTS-clockStart != time.Duration(parsed[0].from)*time.Millisecond ||
			p.End()-clockStart != time.Duration(parsed[0].to)*time.Millisecond {
			return false
		}
		parsed = parsed[1:]
	}
	return len(parsed) == 0
}

// packets reads the packets that show in [from, to), from the track's kept
// copy or else the source.
func (r *renditionReader) packets(ctx context.Context, from, to time.Duration) (*SubtitlePacketInput, error) {
	keptUnread := false
	// A window open to the end would have the kept tracks read the
	// whole track first; it is read from the source.
	if r.kept != nil && to != embeddedsub.WholeTo {
		in, err := r.kept.Window(ctx, r.opts.InputPath, r.ref, from-r.startTime, to-r.startTime)
		if err == nil {
			// Kept windows are asked for on the playback timeline, which
			// starts at the source's start time, but their packets keep the
			// source's timestamps, so they convert on the cue clock as the
			// source's do.
			in.SourceStartTime = r.clockStart
			return in, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		slog.InfoContext(ctx, "on-demand subtitle rendition window not read from the kept track; reading the source", "component", "playback",
			"playback_session_id", r.opts.LogSessionID(), "track_number", r.track.Number, "error", err)
		keptUnread = true
	}
	res, err := embeddedsub.ReadPackets(ctx, r.opts.InputPath, r.idx, r.track.Number, from, to, embeddedsub.ReadOptions{MaxBytes: renditionWindowMaxBytes})
	var damaged *embeddedsub.DamagedError
	if errors.As(err, &damaged) {
		// A window keeps what it could read; the rest of the file's
		// cues are still worth showing.
		slog.WarnContext(ctx, "on-demand subtitle rendition read damaged cues", "component", "playback",
			"playback_session_id", r.opts.LogSessionID(), "track_number", r.track.Number, "error", err)
		err = nil
	}
	if err != nil {
		return nil, err
	}
	return &SubtitlePacketInput{Index: r.idx, Track: r.track, Packets: res.Packets, SourceStartTime: r.clockStart, KeptUnread: keptUnread}, nil
}

func acquireRenditionSlot(ctx context.Context) error {
	select {
	case renditionSlots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func releaseRenditionSlot() { <-renditionSlots }
