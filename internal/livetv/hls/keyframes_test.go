//go:build unix

package hls

import (
	"errors"
	"io"
	"math"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// keyframeTimes lists a stream's keyframe times, in seconds, from gaps that
// next gives, up to length seconds.
func keyframeTimes(length float64, next func(i int) float64) string {
	times := []string{"0"}
	for t, i := 0.0, 1; ; i++ {
		t += next(i)
		if t >= length {
			return strings.Join(times, ",")
		}
		times = append(times, strconv.FormatFloat(t, 'f', 2, 64))
	}
}

// writePaced writes a stream into a ring at speed times its own rate, in
// blocks of 100 packets, as a source arrives over time.
func writePaced(t *testing.T, ring livetv.BlockWriter, data []byte, seconds, speed float64) {
	t.Helper()
	const block = 100 * 188
	perBlock := time.Duration(float64(time.Second) * seconds / speed * block / float64(len(data)))
	began := time.Now()
	for off, n := 0, 0; off < len(data); off, n = off+block, n+1 {
		_ = ring.WriteBlocks(data[off:min(off+block, len(data))])
		if wait := time.Until(began.Add(time.Duration(n+1) * perBlock)); wait > 0 {
			time.Sleep(wait) //nolint:forbidigo // paces the input, waits on nothing
		}
	}
}

// Five minutes of a copied stream whose keyframes are not evenly spaced. A
// copy is cut at the stream's own keyframes, the first after each multiple
// of the segment length, so one keyframe gap longer than the others gives a
// longer segment. A target duration that only the first segment set is
// outgrown by one of those, and each time that ends the epoch: players
// reload the master and lose their place. An epoch that sees uneven
// keyframes before its first playlist declares room for them, up to the
// cap; a stream that needs more than the cap is planned again as a
// transcode, once, instead of restarting its copy over and over.
func TestRealFFmpegUnevenKeyframesKeepTheirEpoch(t *testing.T) {
	if testing.Short() {
		t.Skip("five minutes of stream at twenty times its rate")
	}
	ffmpeg, _ := requireFFmpeg(t)
	const length = 300.0
	for _, tc := range unevenCases(length) {
		t.Run(tc.name, func(t *testing.T) {
			stream := syntheticStream(t, ffmpeg, "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=25",
				"-f", "lavfi", "-i", "sine=sample_rate=48000", "-t", strconv.Itoa(int(length)),
				"-c:v", "libx264", "-preset", "ultrafast", "-g", "1000", "-keyint_min", "1000", "-sc_threshold", "0",
				"-force_key_frames", tc.keyframes, "-pix_fmt", "yuv420p", "-c:a", "aac", "-ac", "2")
			info := inputInfo(t, stream)
			plan, err := NewPlanner().Plan(info)
			if err != nil || !plan.VideoCopy {
				t.Fatalf("plan %+v, %v", plan, err)
			}
			p, _ := testPackager(t, ffmpeg, 0)
			ring := newBoundedRing(len(stream) + 1)
			// The first epoch reads the stream from its start, whenever the
			// rendition asks for its reader; later epochs read from the
			// newest program tables, as the hub's ring gives them.
			first := ring.Reader()
			input := func() livetv.RingReader {
				if reader := first; reader != nil {
					first = nil
					return reader
				}
				return ring.Reader()
			}
			got, err := p.Start(t.Context(), livetv.PackageRequest{IngestID: "ingest1", Plan: plan, Info: info, Input: input, Window: time.Hour})
			if err != nil {
				t.Fatal(err)
			}
			r := got.(*rendition)
			began := time.Now()
			fed := make(chan struct{})
			go func() {
				defer close(fed)
				writePaced(t, ring, stream, length, 20)
			}()
			var firstSegment time.Duration
			targets := map[int64]string{}
			for done := false; !done; {
				select {
				case <-fed:
					done = true
				case <-r.Done():
					done = true
				case <-time.After(50 * time.Millisecond):
				}
				epoch := r.Epoch()
				if target, ok := servedTarget(t, r, epoch); ok {
					if firstSegment == 0 {
						firstSegment = time.Since(began)
					}
					targets[epoch] = target
				}
			}
			// What FFmpeg still holds of the stream's end is not waited for.
			r.mu.Lock()
			epochs := r.nextRun
			r.mu.Unlock()
			t.Logf("epochs %d, targets by epoch %v, first segment after %s", epochs, targets, firstSegment.Round(time.Millisecond))
			if tc.givenUp {
				if !isClosed(r.Done()) || !errors.Is(r.Err(), livetv.ErrStreamChanged) || !errors.Is(r.Err(), errKeyframesTooFar) {
					t.Fatalf("the copy was not given up: %v (targets %v)", r.Err(), targets)
				}
				if epochs != int64(tc.epochs) {
					t.Fatalf("given up after %d epochs, want %d", epochs, tc.epochs)
				}
				return
			}
			if isClosed(r.Done()) {
				t.Fatalf("the rendition ended: %v", r.Err())
			}
			if epochs != int64(tc.epochs) {
				t.Fatalf("%d epochs in five minutes, want %d (targets %v)", epochs, tc.epochs, targets)
			}
		})
	}
}

// packetTimes are the presentation times of one kind of packet in a
// segment of the rendition, in order.
func packetTimes(t *testing.T, ffprobe string, r *rendition, epoch int64, name string) map[string][]float64 {
	t.Helper()
	seg, err := r.OpenSegment(t.Context(), epoch, name)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	path := filepath.Join(t.TempDir(), name)
	data, err := io.ReadAll(seg)
	_ = seg.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.CommandContext(t.Context(), ffprobe, "-v", "error", "-show_entries", "packet=codec_type,pts_time",
		"-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", name, err)
	}
	times := map[string][]float64{}
	for line := range strings.Lines(string(out)) {
		// codec_type,pts_time, with a trailing comma on some lines
		fields := strings.Split(strings.TrimSpace(line), ",")
		if len(fields) < 2 {
			continue
		}
		if pts, err := strconv.ParseFloat(fields[1], 64); err == nil {
			times[fields[0]] = append(times[fields[0]], pts)
		}
	}
	return times
}

// requireAudioThroughout fails unless every segment of an epoch carries
// audio, and the epoch's audio and video each run without a hole and over
// the same time. A stretch of video with no audio is a hole a player's
// buffer cannot cross: playback stops there for good.
func requireAudioThroughout(t *testing.T, ffprobe string, r *rendition, epoch int64, names []string) {
	t.Helper()
	all := map[string][]float64{}
	for _, name := range names {
		times := packetTimes(t, ffprobe, r, epoch, name)
		if len(times["audio"]) == 0 || len(times["video"]) == 0 {
			t.Fatalf("epoch %d %s: %d video and %d audio packets", epoch, name, len(times["video"]), len(times["audio"]))
		}
		for kind, pts := range times {
			all[kind] = append(all[kind], pts...)
		}
	}
	span := map[string][2]float64{}
	for _, kind := range []string{"video", "audio"} {
		pts := all[kind]
		slices.Sort(pts)
		for i := 1; i < len(pts); i++ {
			if gap := pts[i] - pts[i-1]; gap > holeMax {
				t.Fatalf("epoch %d: a hole of %.3f s in the %s at %.3f s", epoch, gap, kind, pts[i-1])
			}
		}
		span[kind] = [2]float64{pts[0], pts[len(pts)-1]}
	}
	t.Logf("epoch %d: video %.3f to %.3f s, audio %.3f to %.3f s", epoch, span["video"][0], span["video"][1], span["audio"][0], span["audio"][1])
	if math.Abs(span["video"][1]-span["audio"][1]) > avOffsetMax {
		t.Fatalf("epoch %d: video ends at %.3f s and audio at %.3f s", epoch, span["video"][1], span["audio"][1])
	}
}

// avOffsetMax bounds how far an epoch's audio may end from its video.
const avOffsetMax = 0.5

// holeMax is the widest gap allowed in an epoch's audio or video: a jump of
// the clock under a second is not taken for one (pcrJumpMax) and is played
// through, and a copied stream keeps its gap; players cross that.
const holeMax = float64(pcrJumpMax) / pcrHz

// A splice made like a redial's, on each plan: one timeline where FFmpeg
// rebases the clock itself (a transcode's jump back, or far ahead), a new
// run where it would not, audio in every segment either way. A jump ahead under
// a second is not one (the clock of some streams moves that far between
// samples): FFmpeg plays it through, and a copy goes on with its picture standing still.
func TestRealFFmpegTranscodeRidesThroughASplice(t *testing.T) {
	ffmpeg, ffprobe := requireFFmpeg(t)
	for _, plan := range []struct {
		name  string
		video []string
		audio string
		copy  bool
	}{
		{name: "MP2 encoded", video: []string{"-c:v", "mpeg2video", "-g", "25", "-b:v", "1M"}, audio: "mp2"},
		{name: "AAC encoded", video: []string{"-c:v", "mpeg2video", "-g", "25", "-b:v", "1M"}, audio: "aac"},
		{name: "copied", video: []string{"-c:v", "libx264", "-preset", "ultrafast", "-g", "50", "-pix_fmt", "yuv420p"}, audio: "aac", copy: true},
	} {
		part := func(offset string) []byte {
			args := append([]string{"-f", "lavfi", "-i", "testsrc2=size=320x240:rate=25", "-f", "lavfi", "-i", "sine=sample_rate=48000", "-t", "12"}, plan.video...)
			return syntheticStream(t, ffmpeg, append(args, "-c:a", plan.audio, "-ac", "2", "-output_ts_offset", offset)...)
		}
		first := part("100")
		info := inputInfo(t, first)
		rplan, err := NewPlanner().Plan(info)
		if err != nil || rplan.VideoCopy != plan.copy || rplan.AudioCopy {
			t.Fatalf("plan %+v, %v", rplan, err)
		}
		for _, tc := range []struct {
			name   string
			offset string // where the second stream's clock starts; the first ends at 112
			run    int64  // the transcode's run after it; a copy always starts another
		}{
			{name: "0.6 s ahead", offset: "111.1", run: 1},
			{name: "2 s ahead", offset: "112.5", run: 2},
			{name: "4.5 s ahead", offset: "115", run: 2},
			{name: "4.9 s ahead", offset: "115.4", run: 2},
			{name: "7 s ahead", offset: "117.5", run: 2},
			{name: "40 s ahead", offset: "150.5", run: 1},
			{name: "3 s back", offset: "107.5", run: 1},
		} {
			t.Run(plan.name+", "+tc.name, func(t *testing.T) {
				second := part(tc.offset)
				// Cut 1.5 s in, mid-group, as a redialed upstream starts.
				cut := len(second) * 3 / 24 / 188 * 188
				p, _ := testPackager(t, ffmpeg, 0)
				ring := newBoundedRing(3*len(first) + 1)
				got, err := p.Start(t.Context(), livetv.PackageRequest{IngestID: "ingest1", Plan: rplan, Info: info, Input: ring.Reader, Window: time.Hour})
				if err != nil {
					t.Fatal(err)
				}
				r := got.(*rendition)
				writeStream(ring, first)
				waitSegments(t, r, 1, 2)
				writeStream(ring, second[cut:])
				run, segments := tc.run, map[int64]int{1: 10, 2: 4}[tc.run]
				if plan.copy {
					run, segments = 2, 1
					if tc.name == "0.6 s ahead" {
						run, segments = 1, 7 // the pictures that are missing are mended
					}
				}
				waitSegments(t, r, run, segments)
				// The stream kept its shape: its playlist goes on either way. A
				// copy tells a splice too small for the clock by the packets'
				// counters.
				const epoch = int64(1)
				if got := r.Epoch(); got != epoch {
					t.Fatalf("epoch %d, want %d", got, epoch)
				}
				if _, err := r.Playlist(t.Context(), epoch, time.Hour); err != nil {
					t.Fatal(err)
				}
				target, _ := servedTarget(t, r, epoch)
				if want := strconv.Itoa(transcodeTarget); !plan.copy && target != want {
					t.Fatalf("target %s, want %s", target, want)
				}
				names := segmentsOfRun(r, run)
				for _, name := range names {
					if _, keyFirst := probe(t, ffprobe, r, epoch, name); !keyFirst {
						t.Fatalf("%s does not start with a keyframe", name)
					}
				}
				requireAudioThroughout(t, ffprobe, r, epoch, names)
			})
		}
	}
}

// unevenCase is a stream of keyframes and what copying it gives.
type unevenCase struct {
	name      string
	keyframes string
	epochs    int  // a copy that keeps this many epochs, or is given up after them
	givenUp   bool // the copy is given up for a transcode
}

func unevenCases(length float64) []unevenCase {
	rng := rand.New(rand.NewPCG(7, 7))
	return []unevenCase{
		{
			// Uneven from the start: the first segment holds two gaps that
			// differ, so the first playlist already has room for them.
			name: "every 1 to 2 seconds",
			keyframes: keyframeTimes(length, func(i int) float64 {
				return map[int]float64{1: 1.2, 2: 1.9}[i] + map[bool]float64{true: 1 + rng.Float64()}[i > 2]
			}),
			epochs: 1,
		},
		{
			// Each segment is one gap: the first, of 2.4 s, cannot say the
			// gaps vary, so the first wider one ends that epoch, and the
			// next declares the cap, which every later gap fits.
			name: "every 2 to 6 seconds",
			keyframes: keyframeTimes(length, func(i int) float64 {
				return map[int]float64{1: 2.4, 2: 3.6}[i] + map[bool]float64{true: 2 + 4*rng.Float64()}[i > 2]
			}),
			epochs: 2,
		},
		{
			name:      "every 2 seconds, and 5 now and then",
			keyframes: keyframeTimes(length, func(i int) float64 { return map[bool]float64{true: 5, false: 2}[i%7 == 0 || i%11 == 0] }),
			epochs:    2,
		},
		{
			// Gaps of eight seconds, past the cap, measured in the first
			// epoch: given up then, not after a second copy epoch.
			name:      "every 8 seconds",
			keyframes: keyframeTimes(length, func(int) float64 { return 8 }),
			epochs:    1,
			givenUp:   true,
		},
	}
}
