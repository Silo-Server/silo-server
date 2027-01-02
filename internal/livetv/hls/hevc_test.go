//go:build unix

package hls

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"maps"
	"math"
	"math/bits"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/hub"
	"github.com/Silo-Server/silo-server/internal/livetv/internal/mpegts"
)

// hevcStream makes a transport stream of H.265 video, seconds long, with
// x265's own parameters.
func hevcStream(t *testing.T, ffmpeg, rate, seconds, x265 string, args ...string) []byte {
	t.Helper()
	encoders, err := exec.CommandContext(t.Context(), ffmpeg, "-hide_banner", "-encoders").Output()
	if err != nil || !bytes.Contains(encoders, []byte(" libx265 ")) {
		t.Skip("this FFmpeg cannot make H.265")
	}
	return syntheticStream(t, ffmpeg, append([]string{"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=" + rate, "-f", "lavfi", "-i", "sine=sample_rate=48000",
		"-t", seconds, "-c:v", "libx265", "-preset", "ultrafast",
		"-x265-params", "log-level=none:pools=2:scenecut=0:repeat-headers=1:" + x265}, args...)...)
}

// startHEVC packages the copy of a stream, as the hub would for a player that
// takes H.265.
func startHEVC(t *testing.T, ffmpeg string, stream []byte) (*rendition, livetv.Ring) {
	t.Helper()
	return startOutput(t, ffmpeg, stream, livetv.OutputHEVC)
}

func startOutput(t *testing.T, ffmpeg string, stream []byte, output livetv.Output) (*rendition, livetv.Ring) {
	t.Helper()
	info := inputInfo(t, stream)
	p, _ := testPackager(t, ffmpeg, 0)
	plan, ok := p.cfg.Planner.PlanHEVC(info)
	if !ok {
		t.Fatalf("no copy of %+v", info)
	}
	if output == livetv.OutputCommon {
		var err error
		if plan, err = p.cfg.Planner.Plan(info); err != nil {
			t.Fatal(err)
		}
	}
	// The hub's own ring: a run that begins again must find a keyframe from
	// after what ended the one before.
	ring := hub.NewRing()
	return startOn(t, p, plan, info, ring.Reader), ring
}

func startOn(t *testing.T, p *Packager, plan livetv.RenditionPlan, info livetv.StreamInfo, input func() livetv.RingReader) *rendition {
	t.Helper()
	got, err := p.Start(t.Context(), livetv.PackageRequest{IngestID: "ingest1", Plan: plan, Info: info, Input: input, Window: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	return got.(*rendition)
}

// joined is a file of a segment behind the init file the playlist gives it.
func joined(t *testing.T, r *rendition, epoch int64, init, name string) string {
	t.Helper()
	return joinedFiles(t, r, epoch, "video/mp4", init, name)
}

// joinedSound is joined for the sound that goes with the segment.
func joinedSound(t *testing.T, r *rendition, epoch int64, init, name string) string {
	t.Helper()
	return joinedFiles(t, r, epoch, "audio/mp4", "sound_"+init, "sound_"+name)
}

// opened is one of the files a player is given.
func opened(t *testing.T, r *rendition, epoch int64, contentType, file string) []byte {
	t.Helper()
	seg, err := r.OpenSegment(t.Context(), epoch, file)
	if err != nil {
		t.Fatalf("%s: %v", file, err)
	}
	defer func() { _ = seg.Close() }()
	data, err := io.ReadAll(seg)
	if err != nil || seg.ContentType != contentType || seg.Size != int64(len(data)) {
		t.Fatalf("%s: %s, %d of %d bytes, %v", file, seg.ContentType, len(data), seg.Size, err)
	}
	return data
}

func joinedFiles(t *testing.T, r *rendition, epoch int64, contentType string, files ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "whole.mp4")
	var whole []byte
	for _, file := range files {
		whole = append(whole, opened(t, r, epoch, contentType, file)...)
	}
	if err := os.WriteFile(path, whole, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func ffprobeMP4(t *testing.T, ffprobe, path string, args ...string) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), ffprobe, append(append([]string{"-v", "error"}, args...), path)...).CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe: %v\n%s", err, out)
	}
	return string(out)
}

// streamsOf is what ffprobe says of the streams in an MP4 file, a line each.
func streamsOf(t *testing.T, ffprobe, path string) []string {
	t.Helper()
	return strings.Fields(ffprobeMP4(t, ffprobe, path, "-show_entries", "stream=codec_name,codec_tag_string,pix_fmt,width,channels", "-of", "compact=p=0"))
}

// probeMP4 is what ffprobe says of a segment's picture, and the flags of its
// first frame. There is nothing else in the segment.
func probeMP4(t *testing.T, ffprobe string, r *rendition, epoch int64, init, name string) (stream, first string) {
	t.Helper()
	path := joined(t, r, epoch, init, name)
	streams := streamsOf(t, ffprobe, path)
	if len(streams) != 1 {
		t.Fatalf("%s holds %d streams beside each other:\n%v", name, len(streams), streams)
	}
	return streams[0], ffprobeMP4(t, ffprobe, path, "-select_streams", "v:0", "-read_intervals", "%+#1", "-show_entries", "packet=flags", "-of", "csv=p=0")
}

// pictureTimes are when a segment's pictures are shown, in decoding order, as
// the segment says it. Its init file must not say otherwise: players differ in
// whether they follow an edit list.
func pictureTimes(t *testing.T, r *rendition, epoch int64, init, name string) (times []float64) {
	t.Helper()
	head, file := opened(t, r, epoch, "video/mp4", init), opened(t, r, epoch, "video/mp4", name)
	if bytes.Contains(head, []byte("elst")) {
		t.Fatalf("%s has an edit list", init)
	}
	clock := float64(mp4Timescale(mp4Child(mp4Tracks(head)[0], "mdia", "mdhd")))
	at, _, err := trackFragment(bytes.NewReader(file), pictureTrack)
	if err != nil {
		t.Fatal(err)
	}
	moof, err := readMoof(bytes.NewReader(file), at)
	if err != nil {
		t.Fatal(err)
	}
	picture, err := readTrack(bytes.NewReader(file), pictureTrack)
	if err != nil {
		t.Fatal(err)
	}
	// Each picture's last field in the run is how far from its decoding time it
	// is shown.
	const hasOffset, hasFirstFlags, hasShown = 1, 4, 0x800
	trun := mp4Child(moof, "moof", "traf", "trun")
	flags := binary.BigEndian.Uint32(trun)
	perPicture := bits.OnesCount32(flags >> 8 & 0xF)
	if flags&hasShown == 0 {
		t.Fatalf("%s doesn't say when its pictures are shown", name)
	}
	fields := trun[8+4*bits.OnesCount32(flags&(hasOffset|hasFirstFlags)):]
	decoded := picture.from
	for i, sample := range picture.samples {
		shown := int32(binary.BigEndian.Uint32(fields[4*(perPicture*(i+1)-1):]))
		times = append(times, float64(decoded+int64(shown))/clock)
		decoded += int64(sample.length)
	}
	return times
}

// pictureUnits are the types of the units in the pictures of an MP4 file.
func pictureUnits(t *testing.T, ffprobe, path string) (types []byte) {
	t.Helper()
	file, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Fields(ffprobeMP4(t, ffprobe, path, "-select_streams", "v:0", "-show_entries", "packet=size,pos", "-of", "csv=p=0")) {
		size, at, _ := strings.Cut(line, ",")
		n, sizeErr := strconv.Atoi(size)
		from, atErr := strconv.Atoi(at)
		if err := errors.Join(sizeErr, atErr); err != nil {
			t.Fatal(err)
		}
		for picture := file[from : from+n]; len(picture) > 4; picture = picture[4+binary.BigEndian.Uint32(picture):] {
			types = append(types, picture[4]>>1&0x3F)
		}
	}
	return types
}

func isHEVCSet(unit byte) bool { return unit >= mpegts.HEVCVPS && unit <= mpegts.HEVCPPS }

// mapped is a playlist's segments, each with the init file in force for it.
func mapped(body []byte) (out [][2]string) {
	init := ""
	for line := range strings.Lines(string(body)) {
		line = strings.TrimSpace(line)
		if uri, ok := strings.CutPrefix(line, `#EXT-X-MAP:URI="`); ok {
			init = strings.TrimSuffix(uri, `"`)
		}
		if strings.HasPrefix(line, "seg_") {
			out = append(out, [2]string{init, line})
		}
	}
	return out
}

func TestRealFFmpegCopiesHEVC(t *testing.T) {
	ffmpeg, ffprobe := requireFFmpeg(t)
	for _, tc := range []struct {
		name, rate, x265 string
		args             []string
		master           []string
		pixels           string
	}{
		{
			// Open groups of pictures are how H.265 is broadcast.
			name: "HDR10, open groups of pictures, E-AC-3", rate: "50",
			x265:   "keyint=100:min-keyint=100:open-gop=1:colorprim=bt2020:transfer=smpte2084:colormatrix=bt2020nc",
			args:   []string{"-pix_fmt", "yuv420p10le", "-c:a", "eac3", "-ac", "6"},
			master: []string{`CODECS="hvc1.2.4.L`, `,mp4a.40.2"`, "RESOLUTION=640x360", "FRAME-RATE=50.000", "VIDEO-RANGE=PQ"},
			pixels: "yuv420p10le",
		},
		{
			name: "SDR, closed groups of pictures, AAC", rate: "60000/1001",
			x265:   "keyint=120:min-keyint=120:open-gop=0",
			args:   []string{"-pix_fmt", "yuv420p", "-c:a", "aac", "-ac", "2"},
			master: []string{`CODECS="hvc1.1.6.L`, `,mp4a.40.2"`, "RESOLUTION=640x360", "FRAME-RATE=59.940", "VIDEO-RANGE=SDR"},
			pixels: "yuv420p",
		},
		{
			// As broadcast in Europe: the parameter set names SDR for
			// receivers that know no other, and a message asks for HLG.
			name: "HLG asked for by a message", rate: "25",
			x265:   "keyint=50:min-keyint=50:open-gop=1:colorprim=bt2020:transfer=bt2020-10:atc-sei=18:colormatrix=bt2020nc",
			args:   []string{"-pix_fmt", "yuv420p10le", "-c:a", "aac", "-ac", "2"},
			master: []string{`CODECS="hvc1.2.4.L`, "FRAME-RATE=25.000", "VIDEO-RANGE=HLG"},
			pixels: "yuv420p10le",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := hevcStream(t, ffmpeg, tc.rate, "11", tc.x265, tc.args...)
			r, ring := startHEVC(t, ffmpeg, stream)
			writePaced(t, ring, stream, 11, 8)
			waitSegments(t, r, 1, 3)
			master := string(r.Master())
			for _, want := range append(tc.master, `,AUDIO="sound"`, `TYPE=AUDIO,GROUP-ID="sound"`, `CHANNELS="2",URI="`+livetv.SoundPath(r.Epoch())+`"`) {
				if !strings.Contains(master, want) {
					t.Errorf("the master lacks %s:\n%s", want, master)
				}
			}
			pl, err := r.Playlist(t.Context(), r.Epoch(), time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range mapped(pl.Body) {
				// hvc1 promises that the init file holds every parameter set.
				if units := pictureUnits(t, ffprobe, joined(t, r, r.Epoch(), s[0], s[1])); len(units) == 0 || slices.ContainsFunc(units, isHEVCSet) {
					t.Errorf("%s has units of types %v in its pictures", s[1], slices.Compact(slices.Sorted(slices.Values(units))))
				}
				streams, first := probeMP4(t, ffprobe, r, r.Epoch(), s[0], s[1])
				for _, want := range []string{"codec_name=hevc", "codec_tag_string=hvc1", "pix_fmt=" + tc.pixels, "width=640"} {
					if !strings.Contains(streams, want) {
						t.Errorf("%s lacks %s:\n%s", s[1], want, streams)
					}
				}
				// Chrome stops for good where the two share a file.
				if sound := streamsOf(t, ffprobe, joinedSound(t, r, r.Epoch(), s[0], s[1])); len(sound) != 1 || !strings.Contains(sound[0], "codec_name=aac") || !strings.Contains(sound[0], "channels=2") {
					t.Errorf("the sound of %s: %v", s[1], sound)
				}
				if !strings.HasPrefix(first, "K") {
					t.Errorf("%s does not start with a keyframe: %s", s[1], first)
				}
				decodedInOrder(t, ffprobe, joined(t, r, r.Epoch(), s[0], s[1]))
			}
		})
	}
}

// decodedInOrder checks what a segment of one group of pictures says of them: a
// player can begin at the first and at no other, and they are decoded one after
// another, at the times pictures are shown at.
func decodedInOrder(t *testing.T, ffprobe, path string) {
	t.Helper()
	var shown, decoded []float64
	for i, line := range strings.Fields(ffprobeMP4(t, ffprobe, path, "-select_streams", "v:0", "-show_entries", "packet=pts_time,dts_time,flags", "-of", "csv=p=0")) {
		fields := strings.Split(line, ",")
		shown, decoded = append(shown, timeOf(t, fields[0])), append(decoded, timeOf(t, fields[1]))
		if key := strings.HasPrefix(fields[2], "K"); key != (i == 0) {
			t.Errorf("picture %d says that a player can begin at it: %v", i, key)
		}
	}
	slices.Sort(shown)
	for i := range shown {
		// ffprobe moves all decoding times by the same.
		if math.Abs((decoded[i]-decoded[0])-(shown[i]-shown[0])) > 0.0001 {
			t.Fatalf("the pictures are decoded at %.5f s, and shown at %.5f", decoded, shown)
		}
	}
}

// A segment that can't be read yet is waited for. Were it passed over, players
// would find a hole that nothing tells them of.
func TestRealFFmpegWaitsForASegmentThatCantBeRead(t *testing.T) {
	ffmpeg, _ := requireFFmpeg(t)
	stream := hevcStream(t, ffmpeg, "25", "11", "keyint=50:min-keyint=50:open-gop=0", "-pix_fmt", "yuv420p", "-c:a", "aac", "-ac", "2")
	h264 := syntheticStream(t, ffmpeg, "-f", "lavfi", "-i", "testsrc2=size=640x360:rate=25", "-f", "lavfi", "-i", "sine=sample_rate=48000",
		"-t", "11", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-g", "50", "-keyint_min", "50", "-sc_threshold", "0", "-c:a", "aac", "-ac", "2")
	for _, tc := range []struct {
		name   string
		stream []byte
		damage func(root *os.Root, file string) error
	}{
		{"H.265, cut short", stream, func(root *os.Root, file string) error { return root.WriteFile(file, []byte("short"), 0o600) }},
		{"H.264, not there", h264, func(root *os.Root, file string) error { return root.Remove(file) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := testPackager(t, ffmpeg, 0)
			info := inputInfo(t, tc.stream)
			plan, ok := p.cfg.Planner.PlanHEVC(info)
			if !ok {
				var err error
				if plan, err = p.cfg.Planner.Plan(info); err != nil {
					t.Fatal(err)
				}
			}
			r := newRendition(t.Context(), p, livetv.PackageRequest{IngestID: "ingest1", Plan: plan, Info: info, Window: time.Hour})
			ep, err := r.newEpoch()
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), ffmpeg, ffmpegArgs(plan, info, Encoder{Backend: BackendNone}, "", ep.number, ep.dir)...)
			cmd.Stdin = bytes.NewReader(tc.stream)
			made, err := cmd.Output()
			if err != nil {
				t.Fatal(err)
			}
			if ep.cut != nil {
				if err := ep.cut.run(bytes.NewReader(made)); err != nil {
					t.Fatal(err)
				}
			}
			third := segmentFile(plan, 3)
			whole, err := ep.root.ReadFile(third)
			if err != nil {
				t.Fatal(err)
			}
			if err := tc.damage(ep.root, third); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if _, err := r.poll(ep); err != nil {
					t.Fatal(err)
				}
				if len(ep.segs) != 2 {
					t.Fatalf("%d segments are served while the third can't be read, want the 2 before it", len(ep.segs))
				}
			}
			if err := ep.root.WriteFile(third, whole, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := r.poll(ep); err != nil || len(ep.segs) < 5 {
				t.Fatalf("%d segments are served once it can be read, %v", len(ep.segs), err)
			}
		})
	}
}

// A run begins at a keyframe, and the sound sent with it can belong to pictures
// from before or after: a second of it in some broadcasts. Players go by the
// segments' own times, so those must be the source's.
func TestRealFFmpegKeepsHEVCInStepWithItsSound(t *testing.T) {
	ffmpeg, ffprobe := requireFFmpeg(t)
	stream := hevcStream(t, ffmpeg, "25", "9", "keyint=25:min-keyint=25:open-gop=1", "-pix_fmt", "yuv420p", "-c:a", "aac", "-ac", "2")
	for name, input := range map[string][]byte{"as FFmpeg sends it": stream, "sound a second later": soundLater(stream, len(stream)/188/9)} {
		t.Run(name, func(t *testing.T) {
			r, ring := startHEVC(t, ffmpeg, stream)
			writePaced(t, ring, input[len(input)/188/3*188:], 6, 8)
			waitSegments(t, r, 1, 2)
			if same := soundInStep(t, ffmpeg, ffprobe, r, stream); same < 100 {
				t.Errorf("%d of the source's frames of sound are served", same)
			}
			// The first segments are cut at each keyframe. Players that start with two
			// or three wait for more when they are short.
			r.mu.Lock()
			defer r.mu.Unlock()
			for _, seg := range r.cur.segs[1:] {
				if seg.duration < openingCut-0.2 {
					t.Errorf("%s is %.2f s long", seg.name, seg.duration)
				}
			}
			select {
			case <-r.ready:
				if held := durationOf(r.cur.segs); held < 3800*time.Millisecond {
					t.Errorf("players are told to begin on %s", held)
				}
			default:
			}
		})
	}
}

// The first segment is cut early for the player that begins on one. The others are not
// let in then, nor with a second as short: they would have little to go on.
func TestRealFFmpegHEVCIsBegunOnWithItsFirstSegment(t *testing.T) {
	ffmpeg, _ := requireFFmpeg(t)
	stream := hevcStream(t, ffmpeg, "25", "12", "keyint=48:min-keyint=48:open-gop=0", "-pix_fmt", "yuv420p", "-c:a", "aac", "-ac", "2")
	r, ring := startHEVC(t, ffmpeg, stream)
	// The source stops at a keyframe. FFmpeg then has all segments but the one that ends there.
	third, fourth := untilKeyframe(stream, 3), untilKeyframe(stream, 4)
	segments := func() int {
		r.mu.Lock()
		defer r.mu.Unlock()
		return len(r.cur.segs)
	}
	writePaced(t, ring, stream[:third], 4, 8)
	select {
	case <-r.Opened():
	case <-time.After(20 * time.Second):
		t.Fatal("nobody can begin on the first segment")
	}
	if n := segments(); n != 1 || isClosed(r.Ready()) {
		t.Fatalf("with %d segments, players that start with more are let in: %t; want one segment, and that they wait", n, isClosed(r.Ready()))
	}
	writePaced(t, ring, stream[third:fourth], 2, 8)
	waitFor(t, "a second segment", func() bool { return segments() == 2 })
	if isClosed(r.Ready()) {
		t.Fatal("players that start with more are let in with less than a target duration")
	}
	writePaced(t, ring, stream[fourth:], 6, 8)
	select {
	case <-r.Ready():
	case <-time.After(20 * time.Second):
		t.Fatal("players that start with more still wait after twelve seconds")
	}
}

// untilKeyframe is how much of a stream there is when its nth keyframe begins.
func untilKeyframe(stream []byte, n int) int {
	at := 0
	for seen := 0; seen < n; at += 188 {
		if beginsKeyframe(stream[at:]) {
			seen++
		}
	}
	return at
}

// beginsKeyframe reports whether a keyframe of FFmpeg's first video stream begins with a packet.
func beginsKeyframe(pkt []byte) bool {
	return int(pkt[1]&0x1F)<<8|int(pkt[2]) == 0x100 && pkt[3]&0x20 != 0 && pkt[4] > 0 && pkt[5]&0x40 != 0
}

// The first segments of a run are cut early, for a channel to be on screen sooner,
// and those after them are longer. That is no reason to begin another epoch, which
// costs every viewer their place.
func TestRealFFmpegHEVCKeepsItsEpochWhenSegmentsGetLonger(t *testing.T) {
	ffmpeg, _ := requireFFmpeg(t)
	// Two gaps as wide, and then every fifth is wider.
	uneven := keyframeTimes(60, func(i int) float64 {
		if i%5 == 3 {
			return 1.96
		}
		return 1
	})
	for name, tc := range map[string]struct {
		seconds int
		x265    string
		args    []string
		target  int
	}{
		"even keyframes":   {seconds: 40, x265: "keyint=32:min-keyint=32", target: 3},
		"uneven keyframes": {seconds: 60, x265: "keyint=2000:min-keyint=1", args: []string{"-force_key_frames", uneven}, target: 4},
	} {
		t.Run(name, func(t *testing.T) {
			stream := hevcStream(t, ffmpeg, "25", strconv.Itoa(tc.seconds), tc.x265+":open-gop=0",
				append([]string{"-s", "160x90", "-pix_fmt", "yuv420p", "-c:a", "aac", "-ac", "2"}, tc.args...)...)
			r, ring := startHEVC(t, ffmpeg, stream)
			go func() {
				// From here on a player knows the target duration.
				<-r.Ready()
				if _, err := r.Playlist(t.Context(), r.Epoch(), time.Hour); err != nil {
					t.Error(err)
				}
			}()
			// The first segment is there before more of the keyframes is known.
			third := untilKeyframe(stream, 3)
			writePaced(t, ring, stream[:third], 2, 16)
			<-r.Opened()
			writePaced(t, ring, stream[third:], float64(tc.seconds-2), 16)
			waitFor(t, "all of it", func() bool {
				r.mu.Lock()
				defer r.mu.Unlock()
				return r.nextRun > 1 || r.cur != nil && r.cur.media > float64(tc.seconds-6)
			})
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.nextRun > 1 || r.cur.target != tc.target {
				t.Errorf("run %d, with a target duration of %d s; want the first, and %d", r.nextRun, r.cur.target, tc.target)
			}
		})
	}
}

// soundLater sends a stream's sound so many packets behind its place, as
// broadcast multiplexes do.
func soundLater(stream []byte, by int) []byte {
	type sent struct {
		at  int
		pkt []byte
	}
	var packets []sent
	for i := range len(stream) / 188 {
		p := sent{at: i, pkt: stream[i*188 : i*188+188]}
		if pid := int(p.pkt[1]&0x1F)<<8 | int(p.pkt[2]); pid == 0x101 {
			p.at += by
		}
		packets = append(packets, p)
	}
	slices.SortStableFunc(packets, func(a, b sent) int { return cmp.Compare(a.at, b.at) })
	out := make([]byte, 0, len(stream))
	for _, p := range packets {
		out = append(out, p.pkt...)
	}
	return out
}

// A source leaves holes in its sound: before it begins, or when its encoder
// fails for a while. Players take the sound by itself and go no further than it
// does, so each segment has some, with silence in the holes, and what the source
// sends is heard when it is there.
func TestRealFFmpegFillsTheHolesInHEVCSound(t *testing.T) {
	ffmpeg, ffprobe := requireFFmpeg(t)
	for _, tc := range []struct {
		name     string
		channels string
		from, to int // tenths of a second without sound
	}{{"at the start", "2", 0, 8}, {"for six seconds", "1", 50, 110}, {"to just before a segment's end", "2", 55, 100}, {"inside a segment", "2", 107, 112}} {
		t.Run(tc.name, func(t *testing.T) {
			stream := hevcStream(t, ffmpeg, "25", "17", "keyint=50:min-keyint=50:open-gop=1", "-pix_fmt", "yuv420p", "-c:a", "aac", "-ac", tc.channels)
			tenth := len(stream) / 188 / 170
			stream = without(stream, 0x101, tc.from*tenth, tc.to*tenth)
			r, ring := startHEVC(t, ffmpeg, stream)
			writePaced(t, ring, stream, 17, 8)
			waitSegments(t, r, 1, 7)
			pl, err := r.Playlist(t.Context(), r.Epoch(), time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			listed := mapped(pl.Body)
			files := []string{"sound_" + listed[0][0]}
			end := slices.Min(pictureTimes(t, r, r.Epoch(), listed[0][0], listed[0][1]))
			for _, s := range listed {
				files = append(files, "sound_"+s[1])
				times := soundTimes(t, ffprobe, joinedSound(t, r, r.Epoch(), s[0], s[1]))
				if len(times) == 0 {
					t.Fatalf("%s has no sound", s[1])
				}
				for _, from := range times {
					// Two frames, which is what a player bridges.
					if hole := from - end; math.Abs(hole) > 0.043 {
						t.Fatalf("the sound of %s goes on at %.3f s, %.3f s from where it was", s[1], from, hole)
					}
					end = from + aacFrame/48000.0
				}
			}
			whole := joinedFiles(t, r, r.Epoch(), "audio/mp4", files...)
			if same := soundInStep(t, ffmpeg, ffprobe, r, stream); same < 400 {
				t.Errorf("%d of the source's frames of sound are served", same)
			}
			if out, err := exec.CommandContext(t.Context(), ffmpeg, "-v", "error", "-i", whole, "-f", "null", "-").CombinedOutput(); err != nil || len(out) > 0 {
				t.Errorf("the sound doesn't decode: %v\n%s", err, out)
			}
			channels := strings.Fields(ffprobeMP4(t, ffprobe, whole, "-show_entries", "frame=channels", "-of", "csv=p=0"))
			if slices.ContainsFunc(channels, func(n string) bool { return strings.Trim(n, ",") != tc.channels }) {
				t.Errorf("not every frame has the track's %s channels", tc.channels)
			}
			// A player, or the server that holds the channel, may ask for the
			// rest of a file from anywhere.
			seg, err := r.OpenSegment(t.Context(), r.Epoch(), files[3])
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = seg.Close() }()
			all, _ := io.ReadAll(seg)
			for _, at := range []int{0, 5, len(all) / 2, len(all) - 1} {
				if _, err := seg.Seek(int64(at), io.SeekStart); err != nil {
					t.Fatal(err)
				}
				if rest, err := io.ReadAll(seg); err != nil || !bytes.Equal(rest, all[at:]) {
					t.Errorf("from byte %d of %d: %d bytes, %v", at, len(all), len(rest), err)
				}
			}
		})
	}
}

// FFmpeg would take a sound that was gone for more than ten seconds for one whose
// clock jumped, and put it where the sound stopped. And a copy without sound to
// begin with fails.
func TestRealFFmpegBringsHEVCSoundBackInStep(t *testing.T) {
	ffmpeg, ffprobe := requireFFmpeg(t)
	const seconds = 80
	// A tone that is as loud all the time would repeat its frames.
	stream := hevcStream(t, ffmpeg, "25", strconv.Itoa(seconds), "keyint=50:min-keyint=50:open-gop=1", "-pix_fmt", "yuv420p",
		"-af", "volume=0.5+random(0)/2:eval=frame", "-c:a", "aac", "-ac", "2")
	second := len(stream) / 188 / seconds
	for _, tc := range []struct {
		name     string
		from, to int // seconds without sound
	}{{"after a minute", 5, 67}, {"when the run began without it", 0, 40}} {
		t.Run(tc.name, func(t *testing.T) {
			r, ring := startHEVC(t, ffmpeg, stream)
			writePaced(t, ring, without(stream, 0x101, tc.from*second, tc.to*second), seconds, 16)
			waitSegments(t, r, 1, seconds/copyCut-2)
			if same := soundInStep(t, ffmpeg, ffprobe, r, stream); same < 600 {
				t.Errorf("%d of the source's frames of sound are served", same)
			}
		})
	}
}

// No silence is at hand for AAC in LATM. FFmpeg would put it where it stopped when it
// is back after more than ten seconds. So a new run begins with it.
func TestRealFFmpegBeginsAnewWithOtherSoundThatIsBack(t *testing.T) {
	ffmpeg, _ := requireFFmpeg(t)
	const seconds = 32
	stream := hevcStream(t, ffmpeg, "25", strconv.Itoa(seconds), "keyint=50:min-keyint=50:open-gop=0", "-pix_fmt", "yuv420p", "-c:a", "aac", "-ac", "2", "-mpegts_flags", "latm")
	second := len(stream) / 188 / seconds
	r, ring := startHEVC(t, ffmpeg, stream)
	writePaced(t, ring, without(stream, 0x101, 5*second, 17*second), seconds, 8)
	waitSegments(t, r, 2, 5)
	run := []string{"sound_" + initName(2)}
	for _, name := range segmentsOfRun(r, 2) {
		run = append(run, "sound_"+name)
	}
	path := joinedFiles(t, r, r.Epoch(), "audio/mp4", run...)
	// A run's sound begins where the one before it ended.
	if silent := silencesIn(t, ffmpeg, path); len(silent) > 1 || len(silent) == 1 && silent[0] > 1.5 {
		t.Errorf("silence of %.1f s after the sound is back", silent)
	}
}

// The runs that begin with a sound that is back are counted over two minutes.
func TestRunsForASoundThatIsBackAreForgotten(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &rendition{}
		for i := range 4 * maxReturns {
			if began := r.takeReturn(); began != (i%(2*maxReturns) < maxReturns) {
				t.Fatalf("return %d: a run begins %v", i, began)
			}
			if i == 2*maxReturns-1 {
				time.Sleep(restartWindow + time.Second) //nolint:forbidigo // the bubble's clock
			}
		}
	})
}

// A hole is measured by the program's clock. Where that runs faster than time, no
// more runs begin than for a channel at its own speed.
func TestRealFFmpegBeginsFewRunsForAClockThatRaces(t *testing.T) {
	ffmpeg, _ := requireFFmpeg(t)
	const seconds, each = 216, 12 // with sound for the first two seconds
	stream := hevcStream(t, ffmpeg, "5", strconv.Itoa(seconds), "keyint=5:min-keyint=5:open-gop=0", "-pix_fmt", "yuv420p", "-c:a", "aac", "-ac", "2", "-mpegts_flags", "latm")
	second := len(stream) / 188 / seconds
	for from := seconds - each; from >= 0; from -= each { // from the end, as it gets shorter
		stream = without(stream, 0x101, (from+2)*second, (from+each)*second)
	}
	r, ring := startHEVC(t, ffmpeg, stream)
	writePaced(t, ring, stream, seconds, 36)
	ring.Close()
	waitDone(t, r)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.nextRun != maxReturns+1 {
		t.Errorf("%d runs for %d holes in six seconds, want %d", r.nextRun, seconds/each-1, maxReturns+1)
	}
}

// soundInStep checks that the sound and the pictures of each run are as far
// apart as in its source, and those of the first run begin together. It returns
// how many of the source's frames of sound there are.
func soundInStep(t *testing.T, ffmpeg, ffprobe string, r *rendition, stream []byte) (same int) {
	t.Helper()
	pl, err := r.Playlist(t.Context(), r.Epoch(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), "source.ts")
	if err := os.WriteFile(source, stream, 0o600); err != nil {
		t.Fatal(err)
	}
	var keyframes []float64
	for line := range strings.Lines(ffprobeMP4(t, ffprobe, source, "-select_streams", "v:0", "-show_entries", "packet=pts_time,flags", "-of", "csv=p=0")) {
		if at, flags, _ := strings.Cut(line, ","); strings.HasPrefix(flags, "K") {
			keyframes = append(keyframes, timeOf(t, at))
		}
	}
	sent := soundFrames(t, ffmpeg, source)
	runs := map[string][]string{}
	begins := map[string]float64{}
	listed := mapped(pl.Body)
	for _, s := range listed {
		if runs[s[0]] == nil {
			runs[s[0]] = []string{"sound_" + s[0]}
			begins[s[0]] = slices.Min(pictureTimes(t, r, r.Epoch(), s[0], s[1]))
		}
		runs[s[0]] = append(runs[s[0]], "sound_"+s[1])
	}
	for run, files := range runs {
		// When the source had the run's first picture, by each frame of sound.
		var began []float64
		// A frame of sound: FFmpeg 6 puts all it copies that much too early.
		const near = 0.024
		for frame, heard := range soundFrames(t, ffmpeg, joinedFiles(t, r, r.Epoch(), "audio/mp4", files...)) {
			if run == listed[0][0] && heard < begins[run]-near {
				t.Fatalf("the first run has sound of %.3f s, before its first picture of %.3f s", heard, begins[run])
			}
			if at, ok := sent[frame]; ok {
				began = append(began, at-heard+begins[run])
			}
		}
		same += len(began)
		slices.Sort(began)
		if len(began) == 0 {
			t.Errorf("the run of %s has none of the source's sound", run)
		} else if first, last := began[0], began[len(began)-1]; last-first > near ||
			!slices.ContainsFunc(keyframes, func(at float64) bool { return math.Abs(at-first) <= near }) {
			t.Errorf("the first picture of the run of %s belongs to sound of %.3f to %.3f s, and the source has keyframes at %.3f", run, first, last, keyframes)
		}
	}
	return same
}

// soundTimes are the times of the packets in an MP4 file of sound.
func soundTimes(t *testing.T, ffprobe, path string) (times []float64) {
	t.Helper()
	for _, line := range strings.Fields(ffprobeMP4(t, ffprobe, path, "-show_entries", "packet=pts_time", "-of", "csv=p=0")) {
		times = append(times, timeOf(t, line))
	}
	return times
}

func timeOf(t *testing.T, s string) float64 {
	t.Helper()
	at, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

// soundFrames are the frames of a file's sound by their content, and when each is
// heard. Those there are more of are left out.
func soundFrames(t *testing.T, ffmpeg, path string) map[string]float64 {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), ffmpeg, "-v", "error", "-copyts", "-i", path, "-map", "0:a", "-c", "copy", "-bsf:a", "aac_adtstoasc", "-f", "framehash", "-").Output()
	if err != nil {
		t.Fatal(err)
	}
	var clock float64
	at, seen := map[string]float64{}, map[string]int{}
	for line := range strings.Lines(string(out)) {
		if rate, ok := strings.CutPrefix(line, "#tb 0: 1/"); ok {
			clock = timeOf(t, rate)
		}
		// The stream, two times, a length, a size, the hash, and side data.
		if fields := strings.Split(line, ","); len(fields) >= 6 && line[0] != '#' {
			frame := strings.TrimSpace(fields[5])
			at[frame] = timeOf(t, fields[2]) / clock
			seen[frame]++
		}
	}
	maps.DeleteFunc(at, func(frame string, _ float64) bool { return seen[frame] > 1 })
	return at
}

// inOne puts streams together as a source sends one, with counters that go on.
func inOne(streams ...[]byte) []byte {
	out := slices.Concat(streams...)
	counters := map[uint16]byte{}
	for i := range len(out) / 188 {
		pkt := out[i*188:]
		if pid := uint16(pkt[1]&0x1F)<<8 | uint16(pkt[2]); pkt[3]&0x10 != 0 {
			pkt[3] = pkt[3]&0xF0 | counters[pid]&0x0F
			counters[pid]++
		}
	}
	return out
}

// withLoss is a stream that lacks three packets of its video from a packet on.
func withLoss(stream []byte, from int) []byte {
	const video = 0x100
	to := from
	for seen := 0; seen < 3; to++ {
		if pkt := stream[to*188:]; int(pkt[1]&0x1F)<<8|int(pkt[2]) == video {
			seen++
		}
	}
	return without(stream, video, from, to)
}

// without is a stream that lacks one of its parts from one packet to another.
func without(stream []byte, part, from, to int) []byte {
	var out []byte
	for i := range len(stream) / 188 {
		pkt := stream[i*188 : i*188+188]
		if pid := int(pkt[1]&0x1F)<<8 | int(pkt[2]); pid == part && i >= from && i < to {
			continue
		}
		out = append(out, pkt...)
	}
	return out
}

// Players are given an H.265 copy's parameter sets once, in the init file. A
// set that changes under them needs a new file, and so does a run after a
// drop: the same playlist goes on with it, and what was before keeps its own.
func TestRealFFmpegGivesEachHEVCRunItsInitFile(t *testing.T) {
	ffmpeg, ffprobe := requireFFmpeg(t)
	audio := []string{"-pix_fmt", "yuv420p", "-c:a", "aac", "-ac", "2"}
	// A length no millisecond gives exactly.
	const rate = "30000/1001"
	one := hevcStream(t, ffmpeg, rate, "9", "keyint=62:min-keyint=62:open-gop=1:ctu=32", audio...)
	// Another block size and nothing else, on a clock that runs on.
	two := hevcStream(t, ffmpeg, rate, "9", "keyint=62:min-keyint=62:open-gop=1:ctu=16", append(audio, "-output_ts_offset", "9")...)
	both := inOne(one, two)
	one, two = both[:len(one)], both[len(one):]
	r, ring := startHEVC(t, ffmpeg, one)
	epoch := r.firstEpoch
	writePaced(t, ring, one, 9, 8)
	waitSegments(t, r, 1, 2)
	writePaced(t, ring, two, 9, 8)
	waitSegments(t, r, 2, 2)
	// The same again from early in a group of pictures: the clock goes back
	// and the parameter sets are still to come, as after a redial. FFmpeg
	// alone gives up on them after a second.
	writePaced(t, ring, two[len(two)/188/45*188:], 8.8, 8)
	waitSegments(t, r, 3, 3)

	pl, err := r.Playlist(t.Context(), epoch, time.Hour)
	if err != nil {
		t.Fatalf("the rewind window was lost: %v", err)
	}
	inits := map[string]int{} // each with the segments seen of its run
	for _, s := range mapped(pl.Body) {
		// The pictures an open group shows before its first one refer to frames
		// that are gone, at a run's start. A decoder that is not set up anew for
		// the run fails on them: Chrome stops there. Behind a drop Chrome can lose
		// the first group as well, so the second has none either. All others are
		// kept.
		times := pictureTimes(t, r, epoch, s[0], s[1])
		whole := slices.Min(times) != times[0]
		if want := inits[s[0]] > 0 && (len(inits) == 1 || inits[s[0]] > 1); whole != want {
			t.Errorf("%s, number %d of run %d, has pictures shown before its first: %v, want %v", s[1], inits[s[0]]+1, max(len(inits), 1), whole, want)
		}
		inits[s[0]]++
		if streams, first := probeMP4(t, ffprobe, r, epoch, s[0], s[1]); !strings.Contains(streams, "codec_name=hevc") || !strings.HasPrefix(first, "K") {
			t.Errorf("%s after %s: %s %s", s[1], s[0], streams, first)
		}
	}
	joinsExactly(t, r, epoch, pl.Body, 1001/30000.0)
	if len(inits) != 3 || strings.Count(string(pl.Body), "#EXT-X-DISCONTINUITY\n") != 2 {
		t.Errorf("three runs need three init files:\n%s", pl.Body)
	}

	// A player still at the oldest segments when they leave the playlist
	// gets their init file as well as them.
	oldest := mapped(pl.Body)[0]
	r.mu.Lock()
	r.leaveLocked(r.cur, inits[oldest[0]])
	r.mu.Unlock()
	if pl, err = r.Playlist(t.Context(), epoch, time.Hour); err != nil || bytes.Contains(pl.Body, []byte(oldest[0])) {
		t.Fatalf("the first run is still listed, %v:\n%s", err, pl.Body)
	}
	joined(t, r, epoch, oldest[0], oldest[1])
}

// joinsExactly checks that each segment begins where the one before it in its run
// ends, for the decoder and for the viewer, and is as long as the playlist says.
// hls.js goes by all three. What it is off by adds up with every jump, until it
// lays one part of a run over another, which ends playback in Chrome. picture is
// how long one is shown.
//
// Runs are played end to end, and so must their sound be. Chrome plays on over a
// gap in it without waiting, and is out of step from there.
func joinsExactly(t *testing.T, r *rendition, epoch int64, playlist []byte, picture float64) {
	t.Helper()
	const exact = 0.00002 // a tick of the picture's clock, and what the playlist rounds by
	var lengths []float64
	for line := range strings.Lines(string(playlist)) {
		if length, ok := strings.CutPrefix(line, "#EXTINF:"); ok {
			lengths = append(lengths, timeOf(t, strings.TrimSuffix(strings.TrimSpace(length), ",")))
		}
	}
	run, end, soundEnd := "", 0.0, 0.0
	for i, s := range mapped(playlist) {
		file := opened(t, r, epoch, "video/mp4", s[1])
		track, err := readTrack(bytes.NewReader(file), pictureTrack)
		if err != nil {
			t.Fatal(err)
		}
		clock := float64(mp4Timescale(mp4Child(mp4Tracks(opened(t, r, epoch, "video/mp4", s[0]))[0], "mdia", "mdhd")))
		shown := pictureTimes(t, r, epoch, s[0], s[1])
		begins, last := float64(track.from)/clock, slices.Max(shown)+picture
		sound, err := readTrack(bytes.NewReader(opened(t, r, epoch, "audio/mp4", "sound_"+s[1])), soundTrack)
		if err != nil {
			t.Fatal(err)
		}
		if s[0] != run {
			ahead, missing := slices.Min(shown)-float64(sound.from)/48000, end-soundEnd
			if run != "" && math.Abs(ahead-missing) > exact {
				t.Errorf("the sound of %s begins %.5f s before its picture, and in the run before it lacked %.5f s", s[0], ahead, missing)
			}
			run, end = s[0], slices.Min(shown)
		}
		soundEnd = float64(sound.end()) / 48000
		if math.Abs(begins-end) > exact || slices.Min(shown) < begins-exact {
			t.Errorf("%s begins at %.5f s with a picture of %.5f s, and the one before it ended at %.5f s", s[1], begins, slices.Min(shown), end)
		}
		end = begins + lengths[i]
		if decoded := float64(track.end()) / clock; math.Abs(decoded-end) > exact || math.Abs(last-end) > exact {
			t.Errorf("%s is %.5f s long in the playlist, and from %.5f s it is decoded to %.5f s and shown to %.5f s", s[1], lengths[i], begins, decoded, last)
		}
	}
}

// A stream whose parameter sets change again and again would start the copy
// anew each time. After a few it is no copy, for the next viewer either.
func TestRealFFmpegGivesUpACopyWhoseSetsKeepChanging(t *testing.T) {
	ffmpeg, _ := requireFFmpeg(t)
	var parts [][]byte
	for i := range maxNewSets + 2 {
		block := []string{"16", "32"}[i%2]
		parts = append(parts, hevcStream(t, ffmpeg, "25", "2", "keyint=50:min-keyint=50:ctu="+block,
			"-pix_fmt", "yuv420p", "-c:a", "aac", "-ac", "2", "-output_ts_offset", strconv.Itoa(2*i)))
	}
	stream := inOne(parts...)
	r, ring := startHEVC(t, ffmpeg, stream)
	writePaced(t, ring, stream, 2*(maxNewSets+2), 4)
	waitDone(t, r)
	r.mu.Lock()
	runs := r.nextRun
	r.mu.Unlock()
	if _, again := r.p.cfg.Planner.PlanHEVC(r.req.Info); !errors.Is(r.Err(), livetv.ErrStreamChanged) || runs != maxNewSets+1 || again {
		t.Errorf("ended with %v after %d runs, copied again: %v", r.Err(), runs, again)
	}
}

// Captions are in the video itself: the copy keeps them, a conversion carries
// them over, and both say which there are.
func TestRealFFmpegKeepsTheCaptionsOfHEVC(t *testing.T) {
	ffmpeg, _ := requireFFmpeg(t)
	stream := captionedHEVC(t, ffmpeg)
	for _, output := range []livetv.Output{livetv.OutputHEVC, livetv.OutputCommon} {
		t.Run(string(output), func(t *testing.T) {
			r, ring := startOutput(t, ffmpeg, stream, output)
			writePaced(t, ring, stream, 7, 8)
			waitSegments(t, r, 1, 2)
			pl, err := r.Playlist(t.Context(), r.Epoch(), time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			if master := string(r.Master()); !slices.Equal(r.Inventory().Captions, []string{"CC1"}) || !strings.Contains(master, `INSTREAM-ID="CC1"`) {
				t.Errorf("captions %v, master:\n%s", r.Inventory().Captions, master)
			}
			for _, s := range mapped(pl.Body) {
				seg, err := r.OpenSegment(t.Context(), r.Epoch(), s[1])
				if err != nil {
					t.Fatal(err)
				}
				data, err := io.ReadAll(seg)
				_ = seg.Close()
				if n := bytes.Count(data, []byte("GA94\x03")); err != nil || n < 20 {
					t.Errorf("%s has captions on %d pictures, %v", s[1], n, err)
				}
			}
		})
	}
}

// A conversion at half the rate makes half the pictures, evenly, whether the
// stream states its rate or not. It says it has no captions: what is left of
// them on the pictures that stay is text with letters missing, so none is.
func TestRealFFmpegConvertsAtHalfTheRate(t *testing.T) {
	ffmpeg, ffprobe := requireFFmpeg(t)
	// What a server needs for a picture that is really 4K.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(max(runtime.GOMAXPROCS(0), lightProcessors)))
	stream := captionedHEVC(t, ffmpeg)
	for name, stated := range map[string]float64{"stated": 25, "not stated": 0} {
		t.Run(name, func(t *testing.T) {
			info := inputInfo(t, stream)
			p, _ := testPackager(t, ffmpeg, 0)
			plan, err := p.cfg.Planner.Plan(info)
			if err != nil {
				t.Fatal(err)
			}
			// As a 4K picture is planned.
			plan.Light, plan.HalfRate, plan.FrameRate = true, true, stated/2
			ring := hub.NewRing()
			got, err := p.Start(t.Context(), livetv.PackageRequest{IngestID: "ingest1", Info: info, Plan: plan, Input: ring.Reader, Window: time.Hour})
			if err != nil {
				t.Fatal(err)
			}
			r := got.(*rendition)
			writePaced(t, ring, stream, 7, 8)
			waitSegments(t, r, 1, 2)
			seg, err := r.OpenSegment(t.Context(), r.Epoch(), segmentsOfRun(r, 1)[1])
			if err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(seg)
			_ = seg.Close()
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "segment.ts")
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			// Two seconds of 25 pictures a second.
			if n := len(strings.Fields(ffprobeMP4(t, ffprobe, path, "-select_streams", "v:0", "-show_entries", "packet=pts_time", "-of", "csv=p=0"))); n != 25 {
				t.Errorf("%d pictures in a segment of two seconds, want 25", n)
			}
			if bytes.Contains(data, []byte("GA94\x03")) || len(r.Inventory().Captions) > 0 || strings.Contains(string(r.Master()), "CLOSED-CAPTIONS=\"") {
				t.Errorf("captions: in the video %t, listed %v, master:\n%s", bytes.Contains(data, []byte("GA94\x03")), r.Inventory().Captions, r.Master())
			}
		})
	}
}

// captionedHEVC is seven seconds of H.265 video with a CEA-608 command on CC1
// before every picture, as a broadcast carries captions.
func captionedHEVC(t *testing.T, ffmpeg string) []byte {
	t.Helper()
	// Nothing is reordered: a bare video file has no times to say so.
	stream := hevcStream(t, ffmpeg, "25", "7", "keyint=50:min-keyint=50:bframes=0", "-pix_fmt", "yuv420p", "-c:a", "aac")
	bare := exec.CommandContext(t.Context(), ffmpeg, "-v", "error", "-i", "-", "-map", "0:v", "-c", "copy", "-f", "hevc", "-")
	bare.Stdin = bytes.NewReader(stream)
	pictures, err := bare.Output()
	if err != nil {
		t.Fatal(err)
	}
	caption := []byte{0, 0, 1, 39 << 1, 1, 4, 14, 0xb5, 0, 0x31, 'G', 'A', '9', '4', 3, 0xc1, 0xff, 0xfc, 0x94, 0x20, 0xff, 0x80}
	start := []byte{0, 0, 1}
	var out []byte
	for i, unit := range bytes.Split(pictures, start) {
		if i == 0 {
			out = append(out, unit...)
			continue
		}
		if unit[0]>>1 < 32 && unit[2]&0x80 != 0 { // the first slice of a picture
			out = append(out, caption...)
		}
		out = append(append(out, start...), unit...)
	}
	captioned := filepath.Join(t.TempDir(), "captioned.hevc")
	if err := os.WriteFile(captioned, out, 0o600); err != nil {
		t.Fatal(err)
	}
	return syntheticStream(t, ffmpeg, "-r", "25", "-i", captioned, "-f", "lavfi", "-i", "sine=sample_rate=48000", "-t", "7", "-c:v", "copy", "-c:a", "aac")
}

// The copy may start while a channel has long been running, in the middle of
// an open group of pictures, and a player may join it at any segment. Each
// segment on its own shows pictures of the channel, none of them damaged and
// each at its time, and the first of all begins with one that needs no other.
func TestRealFFmpegStartsHEVCInTheMiddleOfAChannel(t *testing.T) {
	ffmpeg, _ := requireFFmpeg(t)
	stream := hevcStream(t, ffmpeg, "25", "12", "keyint=50:min-keyint=50:open-gop=1", "-pix_fmt", "yuv420p", "-c:a", "aac", "-ac", "2")
	path := filepath.Join(t.TempDir(), "channel.ts")
	if err := os.WriteFile(path, stream, 0o600); err != nil {
		t.Fatal(err)
	}
	channel := pictures(t, ffmpeg, path)
	began := slices.IndexFunc(channel, func(p shownPicture) bool { return p.at >= channel[0].at+4-0.01 })
	stream = stream[len(stream)/188/4*188:] // from its third second on, so that the first keyframe is in its fourth
	t.Run("while it plays", func(t *testing.T) {
		r, ring := startHEVC(t, ffmpeg, stream)
		writePaced(t, ring, stream, 9, 8)
		beginsAt(t, ffmpeg, r, channel, began)
	})
	t.Run("opened with all of it", func(t *testing.T) {
		// The source sent it when it was dialed, before the packager began.
		ring := hub.NewRingOf(livetv.RingBytes)
		writeStream(ring, stream)
		p, _ := testPackager(t, ffmpeg, 0)
		info := inputInfo(t, stream)
		plan, _ := p.cfg.Planner.PlanHEVC(info)
		beginsAt(t, ffmpeg, startOn(t, p, plan, info, ring.OpeningReader), channel, began)
	})
}

// beginsAt checks that a copy shows a channel's pictures, each at its time, from
// one of them on, and so from a keyframe.
func beginsAt(t *testing.T, ffmpeg string, r *rendition, channel []shownPicture, first int) {
	t.Helper()
	behind := math.NaN() // the copy's clock against the channel's
	waitSegments(t, r, 1, 3)
	pl, err := r.Playlist(t.Context(), r.Epoch(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for i, s := range mapped(pl.Body) {
		shown := pictures(t, ffmpeg, joined(t, r, r.Epoch(), s[0], s[1]))
		if len(shown) == 0 {
			t.Fatalf("%s shows nothing", s[1])
		}
		for n, p := range shown {
			was := slices.IndexFunc(channel, func(c shownPicture) bool { return c.sum == p.sum })
			if was < 0 {
				t.Errorf("%s: picture %d of %d is not the channel's", s[1], n, len(shown))
				break
			}
			if math.IsNaN(behind) {
				if was != first {
					t.Errorf("it begins with the channel's picture %d, want %d", was, first)
				}
				behind = channel[was].at - p.at
			}
			if off := p.at + behind - channel[was].at; math.Abs(off) > 0.002 {
				t.Errorf("%s: picture %d of %d is shown %.3f s from its time", s[1], n, len(shown), off)
				break
			}
		}
		if times := pictureTimes(t, r, r.Epoch(), s[0], s[1]); i == 0 && slices.Min(times) != times[0] {
			t.Errorf("%s begins with pictures that need earlier ones: %v", s[1], times[:4])
		}
	}
}

// Chrome can stop for good at a picture that refers to one that was lost. So
// when packets of the video are missing, all that refers to them is left out,
// and the copy goes on in a new run. A source with too many losses would only
// jump from one to the next, and one that merely counts anew lacks nothing.
func TestRealFFmpegLeavesOutHEVCPicturesThatLackAnother(t *testing.T) {
	ffmpeg, _ := requireFFmpeg(t)
	stream := hevcStream(t, ffmpeg, "25", "25", "keyint=50:min-keyint=50:open-gop=1", "-pix_fmt", "yuv420p", "-c:a", "aac", "-ac", "2")
	const video = 0x100
	pid := func(at int) int { return int(stream[at*188+1]&0x1F)<<8 | int(stream[at*188+2]) }
	// lossy has a loss in the middle of each of so many groups.
	lossy := func(times int) []byte {
		out := stream
		for n := times; n > 0; n-- {
			out = withLoss(out, len(stream)/188*(2+3*n)/25)
		}
		return out
	}
	anew, by := slices.Clone(stream), byte(0)
	for at := range len(stream) / 188 {
		if pkt := anew[at*188:]; pid(at) == video {
			if pkt[3]&0x20 != 0 && pkt[4] > 0 && pkt[5]&0x40 != 0 {
				by += 5 // a picture a decoder can begin at
			}
			pkt[3] = pkt[3]&0xF0 | (pkt[3]+by)&0x0F
		}
	}
	for _, tc := range []struct {
		name  string
		input []byte
		runs  int64
		whole bool
	}{
		{"one loss", lossy(1), 2, true},
		{"six losses", lossy(6), maxLosses + 1, false},
		{"it counts anew at each keyframe", anew, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, ring := startHEVC(t, ffmpeg, stream)
			writePaced(t, ring, tc.input, 25, 8)
			waitSegments(t, r, tc.runs, 2)
			pl, err := r.Playlist(t.Context(), r.Epoch(), time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			runs := map[string][]string{}
			for _, s := range mapped(pl.Body) {
				runs[s[0]] = append(runs[s[0]], s[1])
			}
			r.mu.Lock()
			began := r.nextRun
			r.mu.Unlock()
			if began != tc.runs {
				t.Errorf("%d runs, want %d", began, tc.runs)
			}
			for run, files := range runs {
				if !tc.whole {
					break
				}
				// This fails on a decoder's error.
				if shown := pictures(t, ffmpeg, joinedFiles(t, r, r.Epoch(), "video/mp4", append([]string{run}, files...)...)); len(shown) < 48*len(files) {
					t.Errorf("%d pictures in the %d segments of the run of %s", len(shown), len(files), run)
				}
			}
		})
	}
}

// Bad reception loses something every minute or so, for as long as somebody
// watches. The hub ends an output that began again more than 20 times in an hour,
// and the packager one that did so more than eight times in two minutes. The runs
// for lost pictures have a limit of their own, and count for neither.
func TestRealFFmpegGoesOnThroughHEVCLossesForLong(t *testing.T) {
	ffmpeg, _ := requireFFmpeg(t)
	const seconds, losses = 90, 22
	stream := hevcStream(t, ffmpeg, "10", strconv.Itoa(seconds), "keyint=10:min-keyint=10:open-gop=0", "-pix_fmt", "yuv420p", "-c:a", "aac", "-ac", "2")
	second := len(stream) / 188 / seconds
	lossy := stream
	for n := losses; n > 0; n-- {
		// In the middle of every fourth group: each run has the time for a segment.
		lossy = withLoss(lossy, second*(4*n-2)+second/2)
	}
	r, ring := startHEVC(t, ffmpeg, stream)
	oldBudget, oldWindow := restartBudget, restartWindow
	// Any restart that counts ends it, and the losses are far apart.
	restartBudget, restartWindow = 0, time.Millisecond
	t.Cleanup(func() { restartBudget, restartWindow = oldBudget, oldWindow })
	writePaced(t, ring, lossy, seconds, 10)
	if err := r.Err(); err != nil {
		t.Fatalf("it ended: %v", err)
	}
	waitFor(t, "a segment from after more than 20 losses", func() bool { return servedRun(r) > 21 })
	if starts := r.Stats().Epochs; starts != 1 {
		t.Errorf("%d of the runs count as restarts", starts-1)
	}
}

// shownPicture is the checksum of a picture, and when it is shown.
type shownPicture struct {
	sum string
	at  float64
}

// pictures are what a decoder shows of a file, which it must decode without
// an error.
func pictures(t *testing.T, ffmpeg, path string) (shown []shownPicture) {
	t.Helper()
	var out, said bytes.Buffer
	cmd := exec.CommandContext(t.Context(), ffmpeg, "-v", "error", "-copyts", "-i", path, "-map", "0:v",
		"-fps_mode", "passthrough", "-enc_time_base", "1:90000", "-f", "framemd5", "-")
	cmd.Stdout, cmd.Stderr = &out, &said
	if err := cmd.Run(); err != nil || said.Len() > 0 {
		t.Fatalf("decode %s: %v\n%s", filepath.Base(path), err, said.String())
	}
	for line := range strings.Lines(out.String()) {
		if strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(strings.TrimSpace(line), ",") // stream, dts, pts, duration, size, checksum
		at, err := strconv.ParseFloat(strings.TrimSpace(fields[2]), 64)
		if err != nil {
			t.Fatal(err)
		}
		shown = append(shown, shownPicture{sum: fields[len(fields)-1], at: at / 90000})
	}
	return shown
}

// A player that moves between a channel's outputs still holds an address of
// the one it left: it is told to load the master again, never that the address
// is unknown, which ends playback.
func TestAnEpochOfTheOtherOutputIsRetired(t *testing.T) {
	for _, tc := range []struct {
		plan  livetv.RenditionPlan
		other int64
	}{
		{plan: livetv.RenditionPlan{VideoCodec: codecH264}, other: livetv.OutputHEVC.EpochsAfter(0) + 1},
		{plan: livetv.RenditionPlan{VideoCodec: codecHEVC, VideoCopy: true}, other: 1},
	} {
		r := &rendition{req: livetv.PackageRequest{Plan: tc.plan}}
		r.firstEpoch = tc.plan.Output().EpochsAfter(0) + 1
		r.cur = &epochState{n: r.firstEpoch}
		if _, err := r.servedLocked(tc.other); !errors.Is(err, livetv.ErrEpochRetired) {
			t.Errorf("%s asked for epoch %d: %v", tc.plan.Output(), tc.other, err)
		}
	}
}

// The gate opens at the first picture that brings its parameter sets, HDR or
// not, and gives FFmpeg the program tables and that picture whole. What comes
// before it is dropped; a stream without such a picture is not waited for.
func TestTheKeyGateOpensAtAWholePicture(t *testing.T) {
	ffmpeg, _ := requireFFmpeg(t)
	for name, color := range map[string]string{"SDR": "", "HDR10": ":colorprim=bt2020:transfer=smpte2084:colormatrix=bt2020nc"} {
		t.Run(name, func(t *testing.T) {
			stream := hevcStream(t, ffmpeg, "25", "4", "keyint=50:min-keyint=50:open-gop=1"+color, "-pix_fmt", "yuv420p10le", "-c:a", "aac")
			// From the second picture on: the next one to begin at is two seconds in.
			_, late, _ := bytes.Cut(stream, []byte{0, 0, 1, 1 << 1, 1})
			late = stream[(len(stream)-len(late))/188*188:]
			for _, from := range [][]byte{stream, late} {
				gate := newKeyGate()
				var out []byte
				for block := range slices.Chunk(from, 7*188) {
					out = append(out, gate.pass(block)...)
				}
				first := newTSWatcher()
				first.checkCopy, first.video.picture = true, inputInfo(t, stream)
				if ev, off := first.inspect(out[:min(len(out), 40*188)]); !gate.open || ev != tsNothing || !first.video.hasSets() {
					t.Fatalf("open %v with %d of %d bytes; read %v at %d", gate.open, len(out), len(from), ev, off)
				}
			}
			if out := len(late); out >= len(stream) {
				t.Fatal("the late stream is not cut")
			}
		})
	}
}

// A stream that brings no keyframe for long enough is not copied. One that is
// away for longer than that, and away again, has not shown it has none.
func TestTheKeyGateWaitsForAStreamAndNotForAClock(t *testing.T) {
	const each = 100 * time.Millisecond // between two blocks
	for _, tc := range []struct {
		name    string
		streams []time.Duration // with half a minute of silence between them
		overdue bool
	}{
		{"nearly as long as it may take", []time.Duration{11 * time.Second}, false},
		{"longer", []time.Duration{13 * time.Second}, true},
		{"away twice", []time.Duration{time.Second / 3, time.Second / 3, time.Second / 3}, false},
	} {
		gate, overdue := newKeyGate(), false
		now := time.Now()
		for _, stream := range tc.streams {
			for end := now.Add(stream); now.Before(end); now = now.Add(each) {
				overdue = gate.overdue(now)
			}
			now = now.Add(30 * time.Second)
		}
		if overdue != tc.overdue {
			t.Errorf("%s: overdue %v", tc.name, overdue)
		}
	}
}

// HDR video is coded on another scale than SDR: converted as it is, it comes
// out dull. A conversion that is tone mapped is clearly brighter where the
// picture is bright.
func TestRealFFmpegToneMapsHDR(t *testing.T) {
	ffmpeg, ffprobe := requireFFmpeg(t)
	for _, tc := range []struct{ name, transfer, luma string }{
		{"HDR10", "smpte2084", "723"},  // a highlight of 1000 cd/m2
		{"HLG", "arib-std-b67", "721"}, // reference white
		{"HLG asked for by a message", "bt2020-10:atc-sei=18", "721"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := hevcStream(t, ffmpeg, "25", "9", "keyint=50:min-keyint=50:colorprim=bt2020:colormatrix=bt2020nc:transfer="+tc.transfer,
				"-pix_fmt", "yuv420p10le", "-vf", "format=yuv420p10le,geq=lum="+tc.luma+":cb=512:cr=512", "-c:a", "aac")
			info := inputInfo(t, stream)
			filter := ResolveToneMap(t.Context(), info.DynamicRange, ffmpeg)
			if filter == "" {
				t.Skip("this FFmpeg has no tone mapping filter")
			}
			p, _ := testPackager(t, ffmpeg, 0)
			brightness := func(toneMap string) int {
				p.cfg.ToneMap = func(context.Context, string) string { return toneMap }
				plan, err := p.cfg.Planner.Plan(info)
				if err != nil || plan.ToneMap != info.DynamicRange {
					t.Fatalf("plan %+v, %v", plan, err)
				}
				ring := newBoundedRing(1 << 30)
				got, err := p.Start(t.Context(), livetv.PackageRequest{IngestID: "ingest1", Plan: plan, Info: info, Input: ring.Reader, Window: time.Hour})
				if err != nil {
					t.Fatal(err)
				}
				r := got.(*rendition)
				writeStream(ring, stream)
				waitSegments(t, r, 1, 2)
				seg, err := r.OpenSegment(t.Context(), r.Epoch(), segmentsOfRun(r, 1)[1])
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = seg.Close() }()
				// Tone mapped or not, a player must not take 8-bit H.264 for HDR.
				label := exec.CommandContext(t.Context(), ffprobe, "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=color_transfer,color_primaries", "-of", "csv=p=0", "-")
				label.Stdin = seg
				if out, err := label.Output(); err != nil || !strings.HasPrefix(string(out), "bt709,bt709\n") {
					t.Errorf("tone mapping %q leaves a video marked as %s (%v)", toneMap, out, err)
				}
				if _, err := seg.Seek(0, io.SeekStart); err != nil {
					t.Fatal(err)
				}
				cmd := exec.CommandContext(t.Context(), ffmpeg, "-v", "error", "-i", "pipe:0", "-frames:v", "1", "-pix_fmt", "gray", "-f", "rawvideo", "pipe:1")
				cmd.Stdin = seg
				picture, err := cmd.Output()
				if err != nil || len(picture) == 0 {
					t.Fatalf("no picture: %v", err)
				}
				return int(picture[len(picture)/2])
			}
			mapped, plain := brightness(filter), brightness("")
			t.Logf("%d with %s, %d without", mapped, filter, plain)
			if mapped < plain+15 {
				t.Errorf("no brighter than a plain conversion: %d against %d of 255", mapped, plain)
			}
		})
	}
}

// A player that begins on the first segment of an H.265 copy reads a playlist before
// anybody knows how far apart the keyframes are. What it is told must not be what the
// others are held to: a longer segment would begin the packager again for all of them.
func TestRealFFmpegAnEarlyPlayerSettlesNoTarget(t *testing.T) {
	ffmpeg, _ := requireFFmpeg(t)
	stream := hevcStream(t, ffmpeg, "25", "17", "keyint=2000:min-keyint=1:open-gop=0",
		"-s", "160x90", "-pix_fmt", "yuv420p", "-c:a", "aac", "-ac", "2", "-force_key_frames", "0,1,2,5,8,11,14")
	r, ring := startHEVC(t, ffmpeg, stream)
	early := make(chan string, 1)
	go func() {
		<-r.Opened()
		out, _ := r.QuickPlaylist(t.Context(), r.Epoch(), 0, livetv.Await{})
		// And it loads the segment.
		_, _ = livetv.Session{Quick: true}.Listing(t.Context(), r, r.Epoch())
		early <- string(out.Body)
	}()
	writePaced(t, ring, stream, 17, 3)
	waitFor(t, "the last segments", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.cur != nil && r.cur.media > 12
	})
	if body := <-early; !strings.Contains(body, "#EXT-X-TARGETDURATION:6\n") || !strings.Contains(body, "CAN-BLOCK-RELOAD=YES,HOLD-BACK=6.0\n") {
		t.Errorf("it is told:\n%s", body)
	}
	late, err := r.QuickPlaylist(t.Context(), r.Epoch(), 0, livetv.Await{})
	if err != nil || !strings.Contains(string(late.Body), "#EXT-X-TARGETDURATION:6\n") {
		t.Errorf("the target duration changed: %v\n%s", err, late.Body)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.nextRun != 1 || r.cur.target < 3 {
		t.Errorf("%d runs and a target duration of %d s, want 1 and room for 3", r.nextRun, r.cur.target)
	}
}
