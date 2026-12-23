package playback

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"syscall"
	"time"

	"github.com/Silo-Server/silo-server/internal/embeddedsub"
)

// Bitmap subtitle burn-in after a seek.
//
// FFmpeg seeks the media file to a video keyframe, so a transcode that starts
// while a bitmap cue is on screen may never read the packet that drew it, and
// the caption stays missing until the next one. Such a start reads the burn-in
// track through the source's own index instead (embeddedsub), from the open
// cue on, and FFmpeg takes it from a pipe as a second input. -copyts keeps
// both inputs on the container's timeline. A start with no cue open, one whose
// cue builds on packets the read didn't find, or whose track the index can't
// read in time takes the track from the media file.

const (
	// bitmapFeedTimeout bounds what a start waits for the open cue, so slow
	// storage costs it that caption, not the start.
	bitmapFeedTimeout = 3 * time.Second
	// bitmapFeedFirst is how much of the track a start waits for, and
	// bitmapFeedWindow how much each later read covers: a session holds one
	// window, not a film's 40 MB of bitmaps.
	bitmapFeedFirst  = 10 * time.Second
	bitmapFeedWindow = 2 * time.Minute
	// bitmapFeedStall bounds what a later window may take, waits, retries and
	// smaller reads included. FFmpeg holds the video back until the next cue
	// or the end of the track, so a window that can't be read ends the
	// captions, not the stream.
	bitmapFeedStall = 10 * time.Second
	bitmapFeedRetry = time.Second

	// bitmapFeedLead puts each caption just before the frame it starts on.
	// Discs time captions to a frame, and FFmpeg may draw either picture on a
	// frame with the very time of a change. Matroska files count in
	// milliseconds, so half of one can't put a caption on another frame's
	// time; write halves the unit too, or FFmpeg would round it to a whole one.
	bitmapFeedLead = time.Millisecond / 2

	bitmapFeedPad = "[1:s:0]"
	// bitmapFeedReferenceFilter keeps one frame of the video for the graphs
	// that fit a subtitle to it. FFmpeg repeats subtitle frames only for an
	// input that carries video too, so with a live reference the scale would
	// hold every video frame back until the next cue.
	bitmapFeedReferenceFilter = "trim=end_frame=1,setpts=0"
)

// bitmapSubtitleFeed is a burn-in track read from the cue open at a start.
type bitmapSubtitleFeed struct {
	path   string
	idx    *embeddedsub.Index
	track  *embeddedsub.Track
	first  []embeddedsub.Packet
	next   time.Duration // where the packets after first start
	last   time.Duration // the track's last cue
	canvas string
}

// prepareBitmapSubtitleFeed returns the feed of a start that seeks into an
// open bitmap cue, and nil for any other start.
func prepareBitmapSubtitleFeed(ctx context.Context, opts TranscodeOpts) *bitmapSubtitleFeed {
	if !bitmapBurnInActive(opts) || opts.SeekSeconds <= 0 || opts.preparedFileEncode {
		return nil
	}
	started := time.Now()
	ctx, cancel := context.WithTimeout(ctx, bitmapFeedTimeout)
	defer cancel()
	feed, err := openBitmapSubtitleFeed(ctx, opts)
	if err != nil {
		slog.InfoContext(ctx, "burn-in subtitle not read from the open cue; a caption on screen now may be missing", "component", "playback",
			"playback_session_id", opts.LogSessionID(), "subtitle_track", opts.SubtitleTrackIndex,
			"duration_ms", time.Since(started).Milliseconds(), "error", err)
		return nil
	}
	return feed
}

func openBitmapSubtitleFeed(ctx context.Context, opts TranscodeOpts) (*bitmapSubtitleFeed, error) {
	idx, track, err := burnInSubtitleTrack(ctx, opts)
	if err != nil {
		return nil, err
	}
	feed := &bitmapSubtitleFeed{path: opts.InputPath, idx: idx, track: track}
	if track.FFmpegCodec() == subtitleCodecDVBFFmpeg {
		// FFmpeg draws a DVB track on a canvas of its file's video size. The
		// pipe has no video, and the 720x576 it would assume squashes HD
		// captions.
		if opts.SourceVideoWidth <= 0 || opts.SourceVideoHeight <= 0 {
			return nil, errors.New("subtitle burn-in: unknown video size for a DVB canvas")
		}
		feed.canvas = fmt.Sprintf("%dx%d", opts.SourceVideoWidth, opts.SourceVideoHeight)
	}
	// FFmpeg counts -ss from the source's start time.
	sourceStart, err := renditionStarts.get(ctx, opts.FFmpegPath, opts.InputPath, idx)
	if err != nil {
		return nil, err
	}
	seek := sourceStart + time.Duration(opts.SeekSeconds*float64(time.Second))
	feed.next = seek + bitmapFeedFirst
	if feed.first, err = feed.read(ctx, seek, feed.next, 0); err != nil {
		return nil, err
	}
	if !startsAtOpenCue(track, feed.first, seek) {
		return nil, nil
	}
	for _, c := range track.Cues.All() {
		feed.last = max(feed.last, c.Time)
	}
	return feed, nil
}

// startsAtOpenCue reports whether a decoder that starts with packets draws
// the cue on screen at seek.
func startsAtOpenCue(track *embeddedsub.Track, packets []embeddedsub.Packet, seek time.Duration) bool {
	ready := false
	for _, p := range packets {
		if p.PTS > seek {
			break
		}
		reset, shows := track.BitmapPage(p)
		if ready = ready || reset; ready && shows {
			return true
		}
	}
	return false
}

// read returns the packets that show in [from, to), and what a PGS decoder
// needs to draw them. lookback is embeddedsub.ReadOptions'.
func (f *bitmapSubtitleFeed) read(ctx context.Context, from, to, lookback time.Duration) ([]embeddedsub.Packet, error) {
	for {
		res, err := embeddedsub.ReadPackets(ctx, f.path, f.idx, f.track.Number, from, to, embeddedsub.ReadOptions{MaxBytes: embeddedsub.WindowMaxBytes, Lookback: lookback})
		switch {
		case errors.Is(err, embeddedsub.ErrDamaged):
			return res.Packets, nil // FFmpeg skips what it can't read too
		case err == nil:
			return res.Packets, nil
		case !errors.Is(err, embeddedsub.ErrReadBusy):
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(stageSubtitleBusyRetry):
		}
	}
}

// readUntil is read for a running session: it tries again until ctx ends.
func (f *bitmapSubtitleFeed) readUntil(ctx context.Context, from, to time.Duration) ([]embeddedsub.Packet, error) {
	for {
		// What started before from was read with the window before it.
		packets, err := f.read(ctx, from, to, time.Nanosecond)
		if err == nil || errors.Is(err, embeddedsub.ErrTooLarge) {
			return packets, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(bitmapFeedRetry):
		}
	}
}

// inputArgs are FFmpeg's options for the feed, its second input.
func (f *bitmapSubtitleFeed) inputArgs() []string {
	if f == nil {
		return nil
	}
	var args []string
	if f.canvas != "" {
		args = append(args, "-canvas_size", f.canvas)
	}
	return append(args, "-itsoffset", formatMicroseconds(-bitmapFeedLead), ffmpegProtocolWhitelistArg, "pipe", "-f", f.idx.StreamFormat(), "-i", "pipe:3")
}

// attach gives cmd the pipe inputArgs names. The caller reports to started
// whether cmd started; the feed then writes until the track or FFmpeg ends.
func (f *bitmapSubtitleFeed) attach(ctx context.Context, cmd *exec.Cmd, sessionID string) (started func(bool), err error) {
	if f == nil {
		return func(bool) {}, nil
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd.ExtraFiles = []*os.File{r}
	return func(ok bool) {
		_ = r.Close()
		if !ok {
			_ = w.Close()
			return
		}
		go func() {
			defer func() { _ = w.Close() }()
			if err := f.write(ctx, w); err != nil && ctx.Err() == nil && !errors.Is(err, syscall.EPIPE) {
				slog.WarnContext(ctx, "burn-in subtitle ended early", "component", "playback", "playback_session_id", sessionID, "error", err)
			}
		}()
	}, nil
}

// write writes the track from the open cue to its end.
func (f *bitmapSubtitleFeed) write(ctx context.Context, w io.Writer) error {
	scale := max(f.idx.TimestampScale/2, 1) // see bitmapFeedLead
	first := f.first
	f.first = nil // the session's options keep f
	if err := embeddedsub.WriteMKS(w, f.track, scale, first); err != nil {
		return err
	}
	window := bitmapFeedWindow
	for from := f.next; from <= f.last; from += window {
		stall, cancel := context.WithTimeout(ctx, bitmapFeedStall)
		packets, err := f.readUntil(stall, from, from+window)
		for errors.Is(err, embeddedsub.ErrTooLarge) && window > time.Second {
			window /= 2
			packets, err = f.readUntil(stall, from, from+window)
		}
		cancel()
		if err != nil {
			return err
		}
		// A window also returns what opened before it, which was written.
		packets = slices.DeleteFunc(packets, func(p embeddedsub.Packet) bool { return p.PTS < from })
		if len(packets) == 0 {
			continue
		}
		if err := embeddedsub.AppendMKS(w, f.track, scale, packets); err != nil {
			return err
		}
	}
	return nil
}

// bitmapSubtitlePad is the filtergraph pad of the burn-in track. s:N counts
// subtitle streams only, as the text path's si=N does: SubtitleTrackIndex is
// the embedded subtitle ordinal.
func bitmapSubtitlePad(opts TranscodeOpts) string {
	if opts.bitmapFeed != nil {
		return bitmapFeedPad
	}
	return fmt.Sprintf("[0:s:%d]", opts.SubtitleTrackIndex)
}
