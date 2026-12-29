package tunerfixture_test

import (
	"context"
	"io"
	"math"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv/tunerfixture"
)

// pcrs reads the program clock samples of a transport stream's packets, in
// seconds.
func pcrs(b []byte) []float64 {
	var out []float64
	for i := 0; i+188 <= len(b); i += 188 {
		p := b[i : i+188]
		if p[0] != 0x47 || p[3]&0x20 == 0 || p[4] < 7 || p[5]&0x10 == 0 {
			continue
		}
		base := int64(p[6])<<25 | int64(p[7])<<17 | int64(p[8])<<9 | int64(p[9])<<1 | int64(p[10])>>7
		out = append(out, float64(base)/90000)
	}
	return out
}

// The repeating clip channel sends a short video-only clip again and again,
// as a box in front of an expired account does: its clock goes back by the
// same length each time round.
func TestTheRepeatingClipGoesBackTheSameWayEachTime(t *testing.T) {
	if p, err := tunerfixture.ParseProfile("loopclip"); err != nil || p != tunerfixture.ProfileLoopClip {
		t.Fatalf("parse: %q %v", p, err)
	}
	open := ffmpegSource(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stream, err := open(ctx, tunerfixture.Channel{Index: 1, Profile: tunerfixture.ProfileLoopClip})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); _ = stream.Close() }()
	var data []byte
	buf := make([]byte, 64<<10)
	var backs []float64
	for len(backs) < 2 {
		n, err := stream.Read(buf)
		if err == io.EOF || ctx.Err() != nil {
			t.Fatalf("the stream ended after %d bytes with %d jumps back", len(data), len(backs))
		}
		data = append(data, buf[:n]...)
		backs = backs[:0]
		samples := pcrs(data[:len(data)/188*188])
		for i := 1; i < len(samples); i++ {
			if d := samples[i] - samples[i-1]; d < -1 {
				backs = append(backs, -d)
			}
		}
	}
	if math.Abs(backs[0]-backs[1]) > 0.25 || backs[0] < 2 {
		t.Fatalf("jumps back of %v, want two of one size, the clip's length", backs)
	}
}

// The flagged repeating clip leads each round with a packet of its video
// stream that flags a discontinuity and carries no clock sample.
func TestTheFlaggedRepeatingClipFlagsEachSeamWithNoClock(t *testing.T) {
	open := ffmpegSource(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stream, err := open(ctx, tunerfixture.Channel{Index: 1, Profile: tunerfixture.ProfileLoopClipFlagged})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); _ = stream.Close() }()
	first := make([]byte, 188)
	if _, err := io.ReadFull(stream, first); err != nil {
		t.Fatal(err)
	}
	pid := int(first[1]&0x1F)<<8 | int(first[2])
	if first[0] != 0x47 || pid != 0x100 || first[3]&0x30 != 0x20 || first[5]&0x80 == 0 || first[5]&0x10 != 0 {
		t.Fatalf("the round begins % x", first[:8])
	}
}

// The long repeating clip runs ten seconds a round.
func TestTheLongRepeatingClipRunsTenSeconds(t *testing.T) {
	if p, err := tunerfixture.ParseProfile("loopcliplong"); err != nil || p != tunerfixture.ProfileLoopClipLong {
		t.Fatalf("parse: %q %v", p, err)
	}
	open := ffmpegSource(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stream, err := open(ctx, tunerfixture.Channel{Index: 1, Profile: tunerfixture.ProfileLoopClipLong})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); _ = stream.Close() }()
	// The first round is written at once.
	var data []byte
	buf := make([]byte, 64<<10)
	for {
		samples := pcrs(data[:len(data)/188*188])
		if len(samples) > 1 && samples[len(samples)-1]-samples[0] >= 9 {
			break
		}
		n, err := stream.Read(buf)
		if err != nil || ctx.Err() != nil {
			t.Fatalf("the stream ended after %d bytes: %v", len(data), err)
		}
		data = append(data, buf[:n]...)
	}
}
