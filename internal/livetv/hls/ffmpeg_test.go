//go:build unix

package hls

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/hub"
	"github.com/Silo-Server/silo-server/internal/livetv/ingest"
	"github.com/Silo-Server/silo-server/internal/livetv/livetvfake"
	"github.com/Silo-Server/silo-server/internal/livetv/livetvtest"
	"github.com/Silo-Server/silo-server/internal/tv"
)

func requireFFmpeg(t *testing.T) (ffmpeg, ffprobe string) {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	ffprobe, err = exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}
	return ffmpeg, ffprobe
}

// syntheticStream makes a transport stream with FFmpeg's test sources.
func syntheticStream(t *testing.T, ffmpeg string, args ...string) []byte {
	t.Helper()
	out := filepath.Join(t.TempDir(), "in.ts")
	cmd := exec.CommandContext(t.Context(), ffmpeg, append(append([]string{"-hide_banner", "-loglevel", "error", "-y"}, args...), "-f", "mpegts", out)...)
	if msg, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("making the stream: %v\n%s", err, msg)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return data[:len(data)/188*188]
}

// inputInfo plans from the same probe that opens a live channel.
func inputInfo(t *testing.T, data []byte) livetv.StreamInfo {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(data) }))
	defer srv.Close()
	livetvtest.AllowServers(t, srv)
	input, err := ingest.NewPlaylist("").Open(t.Context(), livetv.SourceRef{}, livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{}}, livetv.NewSecret(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = input.Close() }()
	return input.Info()
}

// writeStream writes a stream into a ring in blocks of 100 packets.
func writeStream(ring livetv.BlockWriter, data []byte) {
	for off := 0; off < len(data); off += 100 * 188 {
		_ = ring.WriteBlocks(data[off:min(off+100*188, len(data))])
		// A live source arrives over time; FFmpeg reads a stream written
		// all at once as one burst, which is not what is being tested.
		time.Sleep(time.Millisecond) //nolint:forbidigo // paces the input, waits on nothing
	}
}

// probe runs ffprobe on one segment of the rendition and returns its
// streams and whether its first video frame is a keyframe.
func probe(t *testing.T, ffprobe string, r *rendition, epoch int64, name string) (streams string, keyFirst bool) {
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
	out, err := exec.CommandContext(t.Context(), ffprobe, "-v", "error", "-show_entries",
		"stream=codec_name,profile,pix_fmt,field_order,sample_rate,channels,width,height", "-of", "compact=p=0", path).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", name, err)
	}
	frame, err := exec.CommandContext(t.Context(), ffprobe, "-v", "error", "-select_streams", "v:0",
		"-read_intervals", "%+#1", "-show_entries", "frame=key_frame", "-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", name, err)
	}
	return string(out), strings.HasPrefix(strings.TrimSpace(string(frame)), "1")
}

// segmentsOf lists the segment names of a playlist and checks that it is a
// live playlist whose segments fit its target duration.
func segmentsOf(t *testing.T, body []byte) []string {
	t.Helper()
	var names []string
	target := 0.0
	scanner := bufio.NewScanner(bytes.NewReader(body))
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "#EXT-X-TARGETDURATION:"):
			target, _ = strconv.ParseFloat(strings.TrimPrefix(line, "#EXT-X-TARGETDURATION:"), 64)
		case strings.HasPrefix(line, "#EXTINF:"):
			d, _ := strconv.ParseFloat(strings.TrimSuffix(strings.TrimPrefix(line, "#EXTINF:"), ","), 64)
			if d <= 0 || d > target+0.5 {
				t.Fatalf("a segment of %.3f s in a playlist whose target is %.0f s:\n%s", d, target, body)
			}
		case line == "#EXT-X-ENDLIST":
			t.Fatal("a live playlist ended")
		case strings.HasPrefix(line, "seg_"):
			names = append(names, line)
		}
	}
	return names
}

// waitSegments waits until run is the one that writes, with n segments of
// its own served.
func waitSegments(t *testing.T, r *rendition, run int64, n int) {
	t.Helper()
	waitFor(t, "segments", func() bool { return servedRun(r) == run && len(segmentsOfRun(r, run)) >= n })
}

func TestRealFFmpegMakesTheRenditionEveryClientPlays(t *testing.T) {
	ffmpeg, ffprobe := requireFFmpeg(t)
	for _, tc := range []struct {
		name string
		copy bool
		late bool
		rate string
		args []string
	}{
		{
			name: "progressive 8-bit 4:2:0 H.264 and AAC-LC stereo are copied",
			copy: true, rate: "25.000",
			args: []string{"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=25", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
				"-t", "17", "-c:v", "libx264", "-preset", "ultrafast", "-g", "50", "-pix_fmt", "yuv420p", "-c:a", "aac", "-ac", "2"},
		},
		{
			name: "interlaced MPEG-2 with 5.1 AC-3 is transcoded",
			rate: "29.970",
			args: []string{"-f", "lavfi", "-i", "testsrc2=size=720x480:rate=30000/1001", "-f", "lavfi", "-i", "anullsrc=channel_layout=5.1:sample_rate=48000",
				"-t", "17", "-vf", "setfield=tff", "-c:v", "mpeg2video", "-flags", "+ilme+ildct", "-top", "1", "-b:v", "4M", "-c:a", "ac3"},
		},
		{
			name: "a late join before the next SPS still scales the picture",
			late: true, rate: "25.000",
			args: []string{"-f", "lavfi", "-i", "color=size=2048x128:rate=25", "-f", "lavfi", "-i", "sine=sample_rate=48000",
				"-t", "12", "-c:v", "libx264", "-threads", "2", "-preset", "ultrafast", "-g", "50", "-c:a", "aac", "-ac", "2", "-muxrate", "9000000"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := syntheticStream(t, ffmpeg, tc.args...)
			if tc.late {
				stream = stream[2000*188:]
			}
			known := stream
			if tc.late {
				// All that came before the probe stopped waiting: no SPS yet.
				known = stream[:1000*188]
			}
			info := inputInfo(t, known)
			plan, err := NewPlanner().Plan(info)
			if err != nil {
				t.Fatal(err)
			}
			p, _ := testPackager(t, ffmpeg, 0)
			ring := newBoundedRing(len(stream) + 1)
			if plan.VideoCopy != tc.copy || tc.late && info.Width != 0 {
				t.Fatalf("unexpected plan %+v for %+v", plan, info)
			}
			got, err := p.Start(t.Context(), livetv.PackageRequest{IngestID: "ingest1", Plan: plan, Info: info, Input: ring.Reader, Window: time.Hour})
			if err != nil {
				t.Fatal(err)
			}
			r := got.(*rendition)
			writeStream(ring, stream)
			waitSegments(t, r, 1, 3)

			master := string(r.Master())
			if !strings.Contains(master, `CODECS="avc1.`) || !strings.Contains(master, `,mp4a.40.2"`) {
				t.Fatalf("master:\n%s", master)
			}
			// The frame rate the master declares is the output's.
			if want := "FRAME-RATE=" + tc.rate; !strings.Contains(master, want) {
				t.Fatalf("master lacks %s:\n%s", want, master)
			}
			pl, err := r.Playlist(t.Context(), 1, time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			// The target duration is the segments' own, so a player sits as
			// close to live as they allow: two seconds for a transcode, and
			// for a copy of two-second groups, each cut on its own.
			if want := "2"; !strings.Contains(string(pl.Body), "#EXT-X-TARGETDURATION:"+want+"\n") {
				t.Fatalf("target duration is not %s:\n%s", want, pl.Body)
			}
			for _, name := range segmentsOf(t, pl.Body) {
				streams, keyFirst := probe(t, ffprobe, r, 1, name)
				for _, want := range []string{"codec_name=h264", "pix_fmt=yuv420p", "codec_name=aac", "profile=LC", "channels=2"} {
					if !strings.Contains(streams, want) {
						t.Fatalf("%s lacks %s:\n%s", name, want, streams)
					}
				}
				if tc.late && (!strings.Contains(master, "RESOLUTION=1920x120") || !strings.Contains(streams, "width=1920|height=120")) {
					t.Fatalf("the master and output must agree on the scaled size:\n%s\n%s", master, streams)
				}
				if strings.Contains(streams, "field_order=tt") || strings.Contains(streams, "field_order=bb") {
					t.Fatalf("%s is interlaced:\n%s", name, streams)
				}
				if !keyFirst {
					t.Fatalf("%s does not start with a keyframe", name)
				}
			}
		})
	}
}

// h264Stream is a stream every player takes as it is: H.264 with a keyframe
// every two seconds, and AAC.
func h264Stream(t *testing.T, ffmpeg, seconds string) []byte {
	t.Helper()
	return syntheticStream(t, ffmpeg, "-f", "lavfi", "-i", "testsrc2=size=320x240:rate=25", "-f", "lavfi", "-i", "sine=sample_rate=48000", "-t", seconds,
		"-c:v", "libx264", "-preset", "veryfast", "-g", "50", "-keyint_min", "50", "-sc_threshold", "0", "-pix_fmt", "yuv420p", "-c:a", "aac", "-ac", "2")
}

// FFmpeg gathers sound that is a few bytes a frame, as silence is. A part that
// has pictures and no sound is the last that hls.js plays.
func TestRealFFmpegEveryPartHasItsSound(t *testing.T) {
	ffmpeg, ffprobe := requireFFmpeg(t)
	stream := syntheticStream(t, ffmpeg, "-f", "lavfi", "-i", "testsrc2=size=320x240:rate=25", "-f", "lavfi", "-i", "anullsrc=r=48000:cl=stereo", "-t", "9",
		"-c:v", "libx264", "-preset", "veryfast", "-g", "50", "-keyint_min", "50", "-sc_threshold", "0", "-pix_fmt", "yuv420p", "-c:a", "aac", "-ac", "2")
	r, ring := packageAsPlanned(t, ffmpeg, stream)
	writePaced(t, ring, stream, 9, 6)
	waitSegments(t, r, 1, 2)
	r.mu.Lock()
	segs := slices.Clone(r.cur.segs)
	r.mu.Unlock()
	for _, s := range segs {
		for i := range s.parts {
			seg, err := r.OpenSegment(t.Context(), 1, partName(s.seq, i))
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), ffprobe, "-v", "error", "-f", "mpegts", "-show_entries", "packet=codec_type,dts_time", "-of", "csv=p=0", "-i", "pipe:0")
			cmd.Stdin = seg
			out, err := cmd.Output()
			_ = seg.Close()
			if err != nil {
				t.Fatal(err)
			}
			last := map[string]float64{}
			for line := range strings.Lines(string(out)) {
				kind, at, _ := strings.Cut(strings.TrimSpace(line), ",")
				last[kind], _ = strconv.ParseFloat(strings.Trim(at, ","), 64)
			}
			if behind := last["video"] - last["audio"]; last["audio"] == 0 || behind > 0.15 {
				t.Errorf("the sound of part %d of segment %d ends %.2f s before its picture", i, s.seq, behind)
			}
		}
	}
}

// packageAsPlanned starts what the planner makes of a stream for every player.
func packageAsPlanned(t *testing.T, ffmpeg string, stream []byte) (*rendition, livetv.Ring) {
	t.Helper()
	p, _ := testPackager(t, ffmpeg, 0)
	return packageBy(t, p, stream)
}

// packageUnmended is packageAsPlanned, where a loss begins a new run.
func packageUnmended(t *testing.T, ffmpeg string, stream []byte) (*rendition, livetv.Ring) {
	t.Helper()
	p, _ := testPackager(t, ffmpeg, 0)
	p.unmended = true
	return packageBy(t, p, stream)
}

func packageBy(t *testing.T, p *Packager, stream []byte) (*rendition, livetv.Ring) {
	t.Helper()
	info := inputInfo(t, stream)
	plan, err := p.cfg.Planner.Plan(info)
	if err != nil || !plan.VideoCopy {
		t.Fatalf("not planned as a copy: %+v, %v", plan, err)
	}
	ring := hub.NewRing()
	got, err := p.Start(t.Context(), livetv.PackageRequest{IngestID: "ingest1", Plan: plan, Info: info, Input: ring.Reader, Window: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	return got.(*rendition), ring
}

// A source can leave its sound out for a few seconds while the picture goes on.
// hls.js loads nothing after a segment without sound, and the picture stands
// for good. So every segment has sound, without a hole.
func TestRealFFmpegFillsTheHolesInTheSound(t *testing.T) {
	ffmpeg, ffprobe := requireFFmpeg(t)
	const seconds = 24
	stream := h264Stream(t, ffmpeg, strconv.Itoa(seconds))
	second := len(stream) / 188 / seconds
	stream = without(stream, 0x101, 13*second, 20*second)
	stream = without(stream, 0x101, 5*second, 8*second)
	r, ring := packageAsPlanned(t, ffmpeg, stream)
	writePaced(t, ring, stream, seconds, 8)
	waitSegments(t, r, 1, 10)
	requireAudioThroughout(t, ffprobe, r, 1, segmentsOfRun(r, 1)[:10])
}

// FFmpeg encodes a run at the rate of the first sound it has, and closes no hole
// where another rate begins. HE-AAC has half its rate in its headers, and nothing
// there tells it from AAC-LC. So silence ahead of either changes nothing for it.
func TestRealFFmpegKeepsTheRateOfASoundAfterSilence(t *testing.T) {
	ffmpeg, ffprobe := requireFFmpeg(t)
	// A frame of HE-AAC, silent: FFmpeg doesn't encode it.
	frame, err := hex.DecodeString("fff958a004200021000340681bc137ec04f021000000000000000000001a340038")
	if err != nil {
		t.Fatal(err)
	}
	he := filepath.Join(t.TempDir(), "he.aac")
	if err := os.WriteFile(he, bytes.Repeat(frame, 600), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, sound := range map[string][]string{
		"HE-AAC":           {"-i", he, "-c:a", "copy", "-pes_payload_size", "400"},
		"AAC-LC at 24 kHz": {"-f", "lavfi", "-i", "sine=sample_rate=24000", "-c:a", "aac", "-pes_payload_size", "4000"},
	} {
		t.Run(name, func(t *testing.T) {
			const seconds = 24
			stream := syntheticStream(t, ffmpeg, slices.Concat([]string{"-f", "lavfi", "-i", "testsrc2=size=320x240:rate=25"}, sound,
				[]string{"-t", strconv.Itoa(seconds), "-c:v", "libx264", "-preset", "veryfast", "-g", "50", "-keyint_min", "50", "-sc_threshold", "0", "-pix_fmt", "yuv420p"})...)
			second := len(stream) / 188 / seconds
			r, ring := packageUnmended(t, ffmpeg, stream)
			// The first run begins between two packets of the sound, the second in a hole.
			input := without(withLoss(stream, 10*second), 0x101, 6*second, 16*second)
			writePaced(t, ring, input[second*188:], seconds-1, 8)
			waitSegments(t, r, 2, 5)
			for run := range int64(2) {
				segments := segmentsOfRun(r, run+1)
				requireAudioThroughout(t, ffprobe, r, 1, segments)
				for _, name := range segments {
					if streams, _ := probe(t, ffprobe, r, 1, name); !strings.Contains(streams, "sample_rate=48000") {
						t.Errorf("run %d, %s: %s", run+1, name, streams)
					}
				}
			}
		})
	}
}

// However long the sound was gone, there is silence, and it is heard again when it
// is back at the source.
func TestRealFFmpegBringsTheSoundBackInStep(t *testing.T) {
	ffmpeg, ffprobe := requireFFmpeg(t)
	const seconds = 34
	stream := h264Stream(t, ffmpeg, strconv.Itoa(seconds))
	second := len(stream) / 188 / seconds
	r, ring := packageAsPlanned(t, ffmpeg, stream)
	writePaced(t, ring, without(stream, 0x101, 5*second, 20*second), seconds, 8)
	waitSegments(t, r, 1, 15)
	requireAudioThroughout(t, ffprobe, r, 1, segmentsOfRun(r, 1))
	if silent := silentFor(t, ffmpeg, r, segmentsOfRun(r, 1)); len(silent) != 1 || math.Abs(silent[0]-15) > 0.5 {
		t.Errorf("silence of %.2f s, and the source has no sound for 15 s", silent)
	}
}

// Sound that comes late is played, and nothing else changes for the viewer. What is
// more than eight seconds late has given way to silence.
func TestRealFFmpegWaitsForLateSound(t *testing.T) {
	ffmpeg, ffprobe := requireFFmpeg(t)
	const seconds = 32
	stream := h264Stream(t, ffmpeg, strconv.Itoa(seconds))
	second := len(stream) / 188 / seconds
	blocks := stream
	for from := 0; from < seconds; from += 3 {
		blocks = withLate(blocks, 0x101, from*second, (from+3)*second)
	}
	for _, tc := range []struct {
		name   string
		input  []byte
		silent []float64 // for how long, in seconds
	}{
		{"by four seconds", withLate(stream, 0x101, 9*second, 13*second), nil},
		{"by seven seconds, twice", withLate(withLate(stream, 0x101, 5*second, 12*second), 0x101, 18*second, 25*second), nil},
		{"always, in blocks of three seconds", blocks, nil},
		{"by twelve seconds", withLate(stream, 0x101, 9*second, 21*second), []float64{4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, ring := packageAsPlanned(t, ffmpeg, stream)
			writePaced(t, ring, tc.input, seconds, 8)
			waitSegments(t, r, 1, seconds/copyCut-2)
			if r.Epoch() != 1 {
				t.Errorf("a player is sent to epoch %d", r.Epoch())
			}
			requireAudioThroughout(t, ffprobe, r, 1, segmentsOfRun(r, 1))
			silent := silentFor(t, ffmpeg, r, segmentsOfRun(r, 1))
			if !slices.EqualFunc(silent, tc.silent, func(a, b float64) bool { return math.Abs(a-b) < 0.5 }) {
				t.Errorf("silence of %.2f s, want %.2f", silent, tc.silent)
			}
		})
	}
}

// A run that begins in the hole doesn't wait for the sound anew. Pictures are lost
// again seven seconds on, and what was between is served.
func TestRealFFmpegRemembersAHoleOverLostPictures(t *testing.T) {
	ffmpeg, ffprobe := requireFFmpeg(t)
	const seconds = 32
	stream := h264Stream(t, ffmpeg, strconv.Itoa(seconds))
	second := len(stream) / 188 / seconds
	r, ring := packageUnmended(t, ffmpeg, stream)
	writePaced(t, ring, without(withLoss(withLoss(stream, 19*second), 12*second), 0x101, 5*second, 30*second), seconds, 8)
	waitSegments(t, r, 3, 2)
	between := segmentsOfRun(r, 2)
	if len(between) == 0 {
		t.Fatal("nothing is served of the run between two losses")
	}
	requireAudioThroughout(t, ffprobe, r, 1, between)
}

// withLate is a stream that has one of its parts from one packet to another only
// when the other is reached.
func withLate(stream []byte, part, from, to int) []byte {
	to = min(to, len(stream)/188)
	var late []byte
	for pkt := range slices.Chunk(stream[from*188:to*188], 188) {
		if int(pkt[1]&0x1F)<<8|int(pkt[2]) == part {
			late = append(late, pkt...)
		}
	}
	rest := without(stream[from*188:to*188], part, 0, to-from)
	return slices.Concat(stream[:from*188], rest, late, stream[to*188:])
}

// silentFor is how long each silence of more than a second lasts in segments of
// the first epoch.
func silentFor(t *testing.T, ffmpeg string, r *rendition, segments []string) []float64 {
	t.Helper()
	var run []byte
	for _, name := range segments {
		run = append(run, bytesOf(t, r, 1, name)...)
	}
	path := filepath.Join(t.TempDir(), "run")
	if err := os.WriteFile(path, run, 0o600); err != nil {
		t.Fatal(err)
	}
	return silencesIn(t, ffmpeg, path)
}

func silencesIn(t *testing.T, ffmpeg, path string) (silent []float64) {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), ffmpeg, "-hide_banner", "-nostats", "-i", path, "-af", "silencedetect=noise=-50dB:duration=1", "-f", "null", "-").CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, found := range regexp.MustCompile(`silence_duration: ([0-9.]+)`).FindAllSubmatch(out, -1) {
		silent = append(silent, timeOf(t, string(found[1])))
	}
	return silent
}

// Decoders can stop at a picture that refers to one that was lost, as after a source
// that reconnects at once. So all that refers to it is replaced by the last whole
// picture (mender), and the copy goes on in the same run: nothing is missing of the
// sound, also when it was a keyframe that was lost. A source that merely counts anew
// at each keyframe lacks nothing.
func TestRealFFmpegGoesOnWithoutPicturesThatLackAnother(t *testing.T) {
	ffmpeg, ffprobe := requireFFmpeg(t)
	const seconds, video = 20, 0x100
	stream := h264Stream(t, ffmpeg, strconv.Itoa(seconds))
	second := len(stream) / 188 / seconds
	fifth, keys := 0, 0
	anew, by := slices.Clone(stream), byte(0)
	for at := range len(stream) / 188 {
		pkt := anew[at*188 : at*188+188]
		if beginsKeyframe(pkt) {
			if by, keys = by+5, keys+1; keys == 5 {
				fifth = at
			}
		}
		if int(pkt[1]&0x1F)<<8|int(pkt[2]) == video {
			pkt[3] = pkt[3]&0xF0 | (pkt[3]+by)&0x0F
		}
	}
	half := func(from int) []byte { // half a second of everything is missing
		return slices.Concat(stream[:from*188], stream[(from+second/2)*188:])
	}
	for _, tc := range []struct {
		name  string
		input []byte
		runs  int64
	}{
		{"three packets of a picture", withLoss(stream, 9*second), 1},
		{"three packets of a keyframe", withLoss(stream, fifth+1), 1},
		{"a source that is back at once", half(9 * second), 1},
		{"it counts anew at each keyframe", anew, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, ring := packageAsPlanned(t, ffmpeg, stream)
			writePaced(t, ring, tc.input, seconds, 8)
			waitSegments(t, r, tc.runs, 3)
			if r.Epoch() != 1 {
				t.Errorf("a player is sent to epoch %d", r.Epoch())
			}
			// This fails on a decoder's error.
			requirePlaysAcross(t, ffmpeg, r, r.Epoch())
			// They begin together: a player takes the first sample for the beginning.
			// The sound has one frame of the encoder's before it.
			times := packetTimes(t, ffprobe, r, r.Epoch(), segmentsOfRun(r, tc.runs)[0])
			if ahead := slices.Min(times["video"]) - slices.Min(times["audio"]); math.Abs(ahead) > 0.03 {
				t.Errorf("the sound of run %d begins %.2f s before its picture", tc.runs, ahead)
			}
		})
	}
}

func TestRealFFmpegFollowsTheChannelAcrossClockAndAudioChanges(t *testing.T) {
	ffmpeg, ffprobe := requireFFmpeg(t)
	stream := syntheticStream(t, ffmpeg, "-f", "lavfi", "-i", "testsrc2=size=320x240:rate=25", "-f", "lavfi", "-i", "sine=sample_rate=48000",
		"-t", "13", "-c:v", "libx264", "-preset", "ultrafast", "-g", "25", "-pix_fmt", "yuv420p", "-c:a", "aac")
	p, _ := testPackager(t, ffmpeg, 0)
	store := livetvfake.NewSourceStore()
	source, err := store.CreateSource(t.Context(), tv.SourceKindPlaylist, livetv.SourceEdit{})
	if err != nil {
		t.Fatal(err)
	}
	// The single open reports facts only once. All subsequent changes
	// must come from the bytes written to this same ring.
	ring := hub.NewRing()
	parts := &livetv.Parts{Sources: store, Feeder: &livetvfake.Feeder{Info: inputInfo(t, stream)}, Planner: p.cfg.Planner, Packager: p}
	h := hub.New(hub.Config{Parts: parts, Owners: hub.NewOwners(), NewRing: func() livetv.Ring { return ring },
		Settings: func(context.Context) (tv.Settings, error) { return tv.DefaultSettings(), nil }})
	defer func() { _ = h.Close(t.Context()) }()
	written := make(chan struct{})
	go func() {
		writeStream(ring, stream)
		close(written)
	}()
	att, err := h.Join(t.Context(), livetv.JoinRequest{SessionID: "s1", UserID: 1, SourceID: source.ID, ChannelID: "ch"})
	<-written
	if err != nil {
		t.Fatal(err)
	}
	first, err := h.Rendition(att.IngestID)
	if err != nil || !first.Plan().VideoCopy {
		t.Fatalf("expected a copy of the video at tune, error %v", err)
	}
	r := first.(*rendition)
	// The same stream again: its clock goes back to where it began, as an
	// upstream that was redialed does.
	writeStream(ring, stream)
	waitSegments(t, r, 2, 2)
	pl, err := r.Playlist(t.Context(), 1, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	resumes := segmentsOfRun(r, 2)[0]
	if names := segmentsOf(t, pl.Body); names[0] != "seg_000001.ts" || strings.Count(string(pl.Body), "#EXT-X-DISCONTINUITY\n") != 1 {
		t.Fatalf("the playlist does not go on after a discontinuity:\n%s", pl.Body)
	}
	if streams, keyFirst := probe(t, ffprobe, r, 1, resumes); !keyFirst || !strings.Contains(streams, "codec_name=h264") {
		t.Fatalf("the first segment after the discontinuity:\n%s (keyframe first: %v)", streams, keyFirst)
	}
	if !strings.Contains(string(r.Master()), "e/1/index.m3u8") {
		t.Fatalf("the master points elsewhere:\n%s", r.Master())
	}
	requirePlaysAcross(t, ffmpeg, r, 1)

	// The PMT changes under the same viewer, this time to AC-3.
	next := syntheticStream(t, ffmpeg, "-f", "lavfi", "-i", "testsrc2=size=320x240:rate=25", "-f", "lavfi", "-i", "sine=sample_rate=48000",
		"-t", "12", "-c:v", "libx264", "-preset", "ultrafast", "-g", "25", "-c:a", "ac3", "-tables_version", "1")
	// It comes over some time, as from a source that goes on: the next packager
	// begins at the newest keyframe.
	writePaced(t, ring, next, 12, 4)
	waitFor(t, "the first segment after the audio change", func() bool {
		active, err := h.Rendition(att.IngestID)
		if err != nil {
			t.Fatalf("lost the ingest: %v", err)
		}
		r = active.(*rendition)
		return r.Epoch() > 1
	})
	if streams, _ := probe(t, ffprobe, r, r.Epoch(), "seg_000001.ts"); r.Plan().AudioCopy || !strings.Contains(streams, "codec_name=aac") {
		t.Fatalf("expected converted audio, got %+v and %s", r.Plan(), streams)
	}
}
