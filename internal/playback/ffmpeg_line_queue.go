package playback

import (
	"context"
	"strings"
	"sync"
	"time"
)

// ffmpegLineQueue holds the stderr lines a session's log sink has not taken
// yet. The copy of FFmpeg's stderr must not wait for the sink: it also carries
// the messages that stop a run (audioConversionGuard). The queue holds as many
// lines as a session may log (maxPersistedFFmpegLines, maxPersistedFFmpegBytes)
// and one more, which makes logFFmpegLine report the cap, so it drops only
// lines the cap would.
type ffmpegLineQueue struct {
	mu      sync.Mutex
	lines   []ffmpegLine
	bytes   int
	dropped int
	// drained is closed when the goroutine that delivers the lines has none
	// left. It is nil while there is no such goroutine.
	drained chan struct{}
}

// ffmpegLine is one line of the run that ctx and attrs describe. The session
// can be on a later run by the time the sink takes it.
type ffmpegLine struct {
	ctx   context.Context //nolint:containedctx // the run that wrote the line; a restart can queue behind it
	attrs *FFmpegLogAttrs
	text  string
}

// queueFFmpegLine hands a line of stderr to the log sink without waiting for
// it. attrs describe the run that wrote it, and must not change afterwards.
func (s *TranscodeSession) queueFFmpegLine(ctx context.Context, attrs *FFmpegLogAttrs, line string) {
	if s == nil {
		return
	}
	line = strings.ToValidUTF8(line, "\uFFFD")
	if strings.TrimSpace(line) == "" {
		return
	}
	line, truncated := truncateUTF8String(line, maxPersistedFFmpegChars)
	if truncated {
		line += "...[truncated]"
	}

	q := &s.stderrLines
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.lines) > maxPersistedFFmpegLines || q.bytes > maxPersistedFFmpegBytes {
		q.dropped++
		return
	}
	q.lines = append(q.lines, ffmpegLine{ctx, attrs, line})
	q.bytes += len(line)
	if q.drained == nil {
		q.drained = make(chan struct{})
		go s.deliverFFmpegLines()
	}
}

func (s *TranscodeSession) deliverFFmpegLines() {
	q := &s.stderrLines
	for {
		q.mu.Lock()
		if len(q.lines) == 0 {
			q.lines = nil
			close(q.drained)
			q.drained = nil
			q.mu.Unlock()
			return
		}
		line, dropped := q.lines[0], q.dropped
		q.lines[0] = ffmpegLine{}
		q.lines = q.lines[1:]
		q.bytes -= len(line.text)
		q.dropped = 0
		q.mu.Unlock()
		s.logFFmpegLine(line, dropped)
	}
}

// awaitFFmpegLines waits up to limit for the sink to take the queued lines.
func (s *TranscodeSession) awaitFFmpegLines(limit time.Duration) {
	s.stderrLines.mu.Lock()
	drained := s.stderrLines.drained
	s.stderrLines.mu.Unlock()
	if drained == nil {
		return
	}
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-drained:
	case <-timer.C:
	}
}
