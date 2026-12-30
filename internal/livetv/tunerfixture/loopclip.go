package tunerfixture

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strconv"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

// loopClipSeconds is how long each repeating clip profile's clip runs, at
// 1080p and ten pictures a second with no audio, as such clips are sent.
var loopClipSeconds = map[Profile]int{ProfileLoopClip: 3, ProfileLoopClipFlagged: 3, ProfileLoopClipLong: 10}

// loopClips are the clips made, by FFmpeg binary and length, once each.
var loopClips sync.Map // path and seconds -> *loopClipOnce

type loopClipOnce struct {
	once sync.Once
	clip []byte
	err  error
}

// loopClip is the transport stream of a repeating clip seconds long, made
// once.
func (f FFmpeg) loopClip(ctx context.Context, seconds int) ([]byte, error) {
	v, _ := loopClips.LoadOrStore(f.Path+"\x00"+strconv.Itoa(seconds), &loopClipOnce{})
	c, ok := v.(*loopClipOnce)
	if !ok {
		return nil, fmt.Errorf("the repeating clip of %s is not one", f.Path)
	}
	c.once.Do(func() {
		var out, stderr bytes.Buffer
		cmd := fspath.CommandContext(context.WithoutCancel(ctx), f.Path, "-hide_banner", "-loglevel", "error", "-nostdin",
			"-f", "lavfi", "-i", "testsrc2=size=1920x1080:rate=10:duration="+strconv.Itoa(seconds),
			"-c:v", "libx264", "-preset", "veryfast", "-g", "10", "-pix_fmt", "yuv420p", "-b:v", "1M", "-an",
			"-f", "mpegts", "pipe:1")
		cmd.Stdout, cmd.Stderr = &out, &stderr
		if err := cmd.Run(); err != nil {
			c.err = fmt.Errorf("making the repeating clip: %w: %s", err, stderr.String())
			return
		}
		c.clip = out.Bytes()
	})
	return c.clip, c.err
}

// repeat sends clip again and again, once every period, until ctx ends: its
// clock goes back by the clip's length each time.
func repeat(ctx context.Context, clip []byte, period time.Duration) io.ReadCloser {
	r, w := io.Pipe()
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = w.Close() }()
		next := time.Now()
		for {
			if _, err := w.Write(clip); err != nil {
				return
			}
			next = next.Add(period)
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Until(next)):
			}
		}
	}()
	return &repeated{PipeReader: r, stop: func() { cancel(); _ = r.Close(); <-done }}
}

type repeated struct {
	*io.PipeReader
	stop func()
}

func (r *repeated) Close() error {
	r.stop()
	return nil
}

// loopClipVideoPID is the video stream's id FFmpeg's muxer gives the clip.
const loopClipVideoPID = 0x100

// seamFlag is a packet of the clip's video stream that flags a
// discontinuity and carries no clock sample: an adaptation field alone.
func seamFlag() []byte {
	p := make([]byte, packetBytes)
	p[0] = 0x47
	p[1], p[2] = byte(loopClipVideoPID>>8)&0x1F, byte(loopClipVideoPID&0xFF)
	p[3] = 0x20 // adaptation field only
	p[4] = packetBytes - 5
	p[5] = 0x80 // discontinuity indicator, no clock sample
	for i := 6; i < packetBytes; i++ {
		p[i] = 0xFF
	}
	return p
}
