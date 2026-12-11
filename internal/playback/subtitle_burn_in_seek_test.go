package playback

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/embeddedsub"
	"github.com/Silo-Server/silo-server/internal/mediacontainer"
)

type ffmpegInputArgScope struct {
	path string
	opts []string
}

func parseFFmpegInputScopes(t *testing.T, args []string) ([]ffmpegInputArgScope, []string) {
	t.Helper()
	var inputs []ffmpegInputArgScope
	start := 0
	for i := 0; i < len(args); i++ {
		if args[i] != "-i" {
			continue
		}
		if i+1 >= len(args) {
			t.Fatalf("dangling -i at end of args:\n%s", strings.Join(args, " "))
		}
		inputs = append(inputs, ffmpegInputArgScope{
			path: args[i+1],
			opts: args[start:i],
		})
		start = i + 2
		i++
	}
	return inputs, args[start:]
}

func hasArgSequence(args []string, seq ...string) bool {
	if len(seq) == 0 || len(seq) > len(args) {
		return false
	}
	for i := 0; i <= len(args)-len(seq); i++ {
		match := true
		for j := range seq {
			if args[i+j] != seq[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func assertLocalMediaGuards(t *testing.T, in ffmpegInputArgScope, wantPath string) {
	t.Helper()
	if in.path != wantPath {
		t.Fatalf("input path = %q, want %q (opts=%v)", in.path, wantPath, in.opts)
	}
	for _, seq := range [][]string{
		{"-protocol_whitelist", "file"},
		{"-format_whitelist", mediacontainer.FormatWhitelist()},
	} {
		if !hasArgSequence(in.opts, seq...) {
			t.Fatalf("input %q opts missing %v:\n%s", in.path, seq, strings.Join(in.opts, " "))
		}
	}
}

func assertPrimarySeekInput(t *testing.T, in ffmpegInputArgScope, wantPath, wantSeek string) {
	t.Helper()
	assertLocalMediaGuards(t, in, wantPath)
	if !hasArgSequence(in.opts, "-ss", wantSeek) {
		t.Fatalf("input 0 opts missing -ss %s:\n%s", wantSeek, strings.Join(in.opts, " "))
	}
	if hasArgSequence(in.opts, "-noaccurate_seek") {
		t.Fatalf("input 0 opts unexpectedly contain -noaccurate_seek:\n%s", strings.Join(in.opts, " "))
	}
}

func assertPrerollSubtitleInput(t *testing.T, in ffmpegInputArgScope, wantPath, wantSeek string) {
	t.Helper()
	if in.path != wantPath {
		t.Fatalf("input 1 path = %q, want %q", in.path, wantPath)
	}
	analyzeDuration, probeSize := inputProbeBudget(wantPath, false)
	if !hasArgSequence(in.opts, "-fflags", "+genpts+fastseek", "-analyzeduration", analyzeDuration, "-probesize", probeSize) {
		t.Fatalf("input 1 opts missing probe args:\n%s", strings.Join(in.opts, " "))
	}
	if wantSeek == "" {
		for _, forbidden := range []string{"-ss", "-noaccurate_seek"} {
			if hasArgSequence(in.opts, forbidden) {
				t.Fatalf("preroll clamped to 0 should omit %q on input 1:\n%s", forbidden, strings.Join(in.opts, " "))
			}
		}
		return
	}
	if !hasArgSequence(in.opts, "-ss", wantSeek, "-noaccurate_seek") {
		t.Fatalf("input 1 opts missing -ss %s -noaccurate_seek:\n%s", wantSeek, strings.Join(in.opts, " "))
	}
}

func assertStagedSubtitleInput(t *testing.T, in ffmpegInputArgScope, wantPath, wantSeek string) {
	t.Helper()
	if in.path != wantPath {
		t.Fatalf("input 1 path = %q, want %q", in.path, wantPath)
	}
	if !hasArgSequence(in.opts, "-f", "matroska") {
		t.Fatalf("staged input 1 opts missing -f matroska:\n%s", strings.Join(in.opts, " "))
	}
	if wantSeek == "" {
		for _, forbidden := range []string{"-seek_timestamp", "-ss", "-noaccurate_seek"} {
			if hasArgSequence(in.opts, forbidden) {
				t.Fatalf("staged no-seek input 1 unexpectedly contains %q:\n%s", forbidden, strings.Join(in.opts, " "))
			}
		}
		return
	}
	if !hasArgSequence(in.opts, "-seek_timestamp", "1", "-ss", wantSeek, "-noaccurate_seek") {
		t.Fatalf("staged input 1 opts missing -seek_timestamp 1 -ss %s -noaccurate_seek:\n%s", wantSeek, strings.Join(in.opts, " "))
	}
}

func assertOutputArgSubstrings(t *testing.T, outArgs, want, forbid []string) string {
	t.Helper()
	outJoined := strings.Join(outArgs, " ")
	for _, w := range want {
		if !strings.Contains(outJoined, w) {
			t.Fatalf("output args missing %q:\n%s", w, outJoined)
		}
	}
	for _, f := range forbid {
		if strings.Contains(outJoined, f) {
			t.Fatalf("output args unexpectedly contain %q:\n%s", f, outJoined)
		}
	}
	return outJoined
}

func TestBitmapSubtitleBurnInSeekPrerollArgs(t *testing.T) {
	const wantHeartbeat = "-map 1:v:0 -c:v copy -an -sn -dn -f null -"
	t.Run("seek within preroll starts subtitle input at zero", func(t *testing.T) {
		opts := TranscodeOpts{
			InputPath: "/media/movie.mkv", OutputDir: t.TempDir(), SessionID: "session-pgs-seek-early",
			SourceVideoCodec: "h264", TargetCodecVideo: "h264", TargetCodecAudio: "aac",
			SegmentDuration: 2, HWAccel: "none", TargetResolution: "1080p",
			SeekSeconds: 11.3, SubtitleTrackIndex: 2, SubtitleBurnIn: true, SubtitleCodec: "hdmv_pgs_subtitle",
		}
		args := buildFFmpegArgs(opts)
		inputs, outArgs := parseFFmpegInputScopes(t, args)
		if len(inputs) != 2 {
			t.Fatalf("expected 2 inputs, got %d:\n%s", len(inputs), strings.Join(args, " "))
		}
		assertPrimarySeekInput(t, inputs[0], "/media/movie.mkv", "11.300")
		assertPrerollSubtitleInput(t, inputs[1], "/media/movie.mkv", "")
		outJoined := assertOutputArgSubstrings(t, outArgs,
			[]string{"[1:s:2]premultiply=inplace=1", wantHeartbeat},
			[]string{"[0:s:2]"},
		)
		if strings.Index(outJoined, wantHeartbeat) <= strings.Index(outJoined, "stream.m3u8") {
			t.Fatalf("null heartbeat output must follow HLS manifest output:\n%s", outJoined)
		}
	})

	t.Run("seek beyond preroll seeks subtitle input earlier across GPU and tone-map graphs", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			opts TranscodeOpts
			want string
		}{
			{
				name: "VAAPI SDR PGS",
				opts: TranscodeOpts{
					InputPath: "/media/movie.mkv", SourceVideoCodec: "h264", TargetCodecVideo: "h264", TargetCodecAudio: "aac",
					SegmentDuration: 2, HWAccel: "vaapi", TargetResolution: "720p",
					SeekSeconds: 60.5, SubtitleTrackIndex: 1, SubtitleBurnIn: true, SubtitleCodec: "hdmv_pgs_subtitle",
				},
				want: "[1:s:1]split[bfg][bbg]",
			},
			{
				name: "software tone-map PGS",
				opts: func() TranscodeOpts {
					o := withSubtitle(toneMapSubtitleBase, "hdmv_pgs_subtitle")
					o.SeekSeconds = 60.5
					return o
				}(),
				want: "[1:s:0]premultiply=inplace=1",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				opts := tc.opts
				opts.OutputDir = t.TempDir()
				args := buildFFmpegArgs(opts)
				inputs, outArgs := parseFFmpegInputScopes(t, args)
				if len(inputs) != 2 {
					t.Fatalf("expected 2 inputs, got %d:\n%s", len(inputs), strings.Join(args, " "))
				}
				assertPrimarySeekInput(t, inputs[0], opts.InputPath, "60.500")
				assertPrerollSubtitleInput(t, inputs[1], opts.InputPath, fmt.Sprintf("%.3f", 60.5-bitmapSubtitleSeekPrerollSeconds))
				assertOutputArgSubstrings(t, outArgs, []string{tc.want, wantHeartbeat}, []string{"[0:s:"})
			})
		}
	})

	t.Run("text burn-in seek and prepared-file encode keep a single input", func(t *testing.T) {
		textArgs := buildFFmpegArgs(TranscodeOpts{
			InputPath: "/media/movie.mkv", OutputDir: t.TempDir(), TargetCodecVideo: "h264", TargetCodecAudio: "aac",
			SegmentDuration: 2, HWAccel: "none", SeekSeconds: 60.5,
			SubtitleTrackIndex: 0, SubtitleBurnIn: true, SubtitleCodec: "subrip",
		})
		textInputs, textOutArgs := parseFFmpegInputScopes(t, textArgs)
		if len(textInputs) != 1 {
			t.Fatalf("text burn-in seek unexpectedly opened %d inputs:\n%s", len(textInputs), strings.Join(textArgs, " "))
		}
		assertPrimarySeekInput(t, textInputs[0], "/media/movie.mkv", "60.500")
		assertOutputArgSubstrings(t, textOutArgs, nil, []string{"-map 1:v:0"})

		preparedArgs := buildPrepareFileArgs(TranscodeOpts{
			InputPath: "/media/movie.mkv", TargetCodecVideo: "h264", TargetCodecAudio: "aac",
			HWAccel: "none", SeekSeconds: 60.5,
			SubtitleTrackIndex: 0, SubtitleBurnIn: true, SubtitleCodec: "hdmv_pgs_subtitle",
		}, filepath.Join(t.TempDir(), "out.mp4"))
		preparedInputs, preparedOutArgs := parseFFmpegInputScopes(t, preparedArgs)
		if len(preparedInputs) != 1 {
			t.Fatalf("prepared-file encode unexpectedly opened %d inputs:\n%s", len(preparedInputs), strings.Join(preparedArgs, " "))
		}
		assertLocalMediaGuards(t, preparedInputs[0], "/media/movie.mkv")
		assertOutputArgSubstrings(t, preparedOutArgs, nil, []string{"[1:s:"})
	})
}

func TestBitmapSubtitleBurnInStagedArgs(t *testing.T) {
	staged := "/tmp/session/subtitle-stage/track.mks"
	t.Run("staged active cue at first packet omits seek and null heartbeat", func(t *testing.T) {
		noSeekArgs := buildFFmpegArgs(TranscodeOpts{
			InputPath: "/media/movie.mkv", OutputDir: t.TempDir(), SessionID: "session-pgs-staged-first",
			SourceVideoCodec: "h264", TargetCodecVideo: "h264", TargetCodecAudio: "aac",
			SegmentDuration: 2, HWAccel: "none", TargetResolution: "1080p",
			SeekSeconds: 22.0, SubtitleTrackIndex: 2, SubtitleBurnIn: true, SubtitleCodec: "hdmv_pgs_subtitle",
			bitmapSubtitleInputPath: staged,
		})
		inputs, outArgs := parseFFmpegInputScopes(t, noSeekArgs)
		if len(inputs) != 2 {
			t.Fatalf("expected 2 inputs, got %d:\n%s", len(inputs), strings.Join(noSeekArgs, " "))
		}
		assertPrimarySeekInput(t, inputs[0], "/media/movie.mkv", "22.000")
		assertStagedSubtitleInput(t, inputs[1], staged, "")
		for _, forbidden := range []string{"-seek_timestamp", "-noaccurate_seek"} {
			if hasArgSequence(noSeekArgs, forbidden) {
				t.Fatalf("staged no-seek args unexpectedly contain %q:\n%s", forbidden, strings.Join(noSeekArgs, " "))
			}
		}
		assertOutputArgSubstrings(t, outArgs,
			[]string{"[bsrefin]trim=end_frame=1,setpts=0[bsref]", "[1:s:0]premultiply=inplace=1"},
			[]string{"[0:s:", "[1:s:2]", "-map 1:v:0"},
		)
	})

	t.Run("staged seek past first packet uses absolute seek across CPU, VAAPI, and tone-map graphs", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			opts TranscodeOpts
			want string
		}{
			{
				name: "VAAPI SDR PGS staged",
				opts: TranscodeOpts{
					InputPath: "/media/movie.mkv", SourceVideoCodec: "h264", TargetCodecVideo: "h264", TargetCodecAudio: "aac",
					SegmentDuration: 2, HWAccel: "vaapi", TargetResolution: "720p",
					SeekSeconds: 60.5, SubtitleTrackIndex: 2, SubtitleBurnIn: true, SubtitleCodec: "hdmv_pgs_subtitle",
					bitmapSubtitleInputPath: staged, bitmapSubtitleInputSeek: 10 * time.Second, bitmapSubtitleInputSeekSet: true,
				},
				want: "[bsref]trim=end_frame=1,setpts=0,split[bsref1][bsref2];[1:s:0]split[bfg][bbg]",
			},
			{
				name: "software tone-map PGS staged",
				opts: func() TranscodeOpts {
					o := withSubtitle(toneMapSubtitleBase, "hdmv_pgs_subtitle")
					o.SeekSeconds = 60.5
					o.SubtitleTrackIndex = 2
					o.bitmapSubtitleInputPath = staged
					o.bitmapSubtitleInputSeek = 10 * time.Second
					o.bitmapSubtitleInputSeekSet = true
					return o
				}(),
				want: "[bsrefin]trim=end_frame=1,setpts=0[bsref];[1:s:0]premultiply=inplace=1",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				opts := tc.opts
				opts.OutputDir = t.TempDir()
				args := buildFFmpegArgs(opts)
				inputs, outArgs := parseFFmpegInputScopes(t, args)
				if len(inputs) != 2 {
					t.Fatalf("expected 2 inputs, got %d:\n%s", len(inputs), strings.Join(args, " "))
				}
				assertPrimarySeekInput(t, inputs[0], opts.InputPath, "60.500")
				assertStagedSubtitleInput(t, inputs[1], staged, "10.000000")
				assertOutputArgSubstrings(t, outArgs, []string{tc.want}, []string{"[0:s:", "[1:s:2]", "-map 1:v:0"})
			})
		}
	})
}

func makeTestPGSPCS(compState, numObjects byte) []byte {
	payload := []byte{0x07, 0x80, 0x04, 0x38, 0x10, 0x00, 0x01, compState, 0x00, 0x00, numObjects}
	return append([]byte{0x16, 0x00, byte(len(payload))}, payload...)
}

func TestInspectPGSPackets(t *testing.T) {
	for _, tc := range []struct {
		name           string
		data           []byte
		wantPCS        bool
		wantSelf       bool
		wantNumObjects byte
	}{
		{"epoch start", makeTestPGSPCS(0x80, 1), true, true, 1},
		{"epoch start clear", makeTestPGSPCS(0x80, 0), true, true, 0},
		{"acquisition point", makeTestPGSPCS(0x40, 1), true, true, 1},
		{"empty acquisition point", makeTestPGSPCS(0x40, 0), true, false, 0},
		{"normal case update", makeTestPGSPCS(0x00, 1), true, false, 1},
		{"clear display set", makeTestPGSPCS(0x00, 0), true, false, 0},
		{"truncated segment", []byte{0x16, 0x00, 0x50, 0x01}, false, false, 0},
	} {
		got := inspectPGSPackets([]embeddedsub.Packet{{Data: tc.data}})
		if got.hasPCS != tc.wantPCS || got.hasSelfContained != tc.wantSelf || got.lastNumObjects != tc.wantNumObjects {
			t.Fatalf("%s: inspectPGSPackets = %+v, want {hasPCS:%v hasSelfContained:%v lastNumObjects:%d}",
				tc.name, got, tc.wantPCS, tc.wantSelf, tc.wantNumObjects)
		}
	}
}

func TestBuildBitmapSubtitleSeekIndexPGS(t *testing.T) {
	const scale = int64(time.Millisecond)
	t.Run("normal-case clear preserves epoch state for blank-gap and resumed-cue seeks", func(t *testing.T) {
		pkts := []embeddedsub.Packet{
			{PTS: 1 * time.Second, Data: makeTestPGSPCS(0x80, 1)},  // Epoch 1
			{PTS: 2 * time.Second, Data: makeTestPGSPCS(0x00, 0)},  // Epoch 1 trailing clear
			{PTS: 4 * time.Second, Data: makeTestPGSPCS(0x80, 1)},  // Epoch 2 start
			{PTS: 6 * time.Second, Data: makeTestPGSPCS(0x00, 0)},  // Normal Case clear preserving state
			{PTS: 8 * time.Second, Data: makeTestPGSPCS(0x00, 1)},  // Normal Case resumed cue
			{PTS: 10 * time.Second, Data: makeTestPGSPCS(0x00, 0)}, // Epoch 2 trailing clear
			{PTS: 14 * time.Second, Data: makeTestPGSPCS(0x80, 1)}, // Epoch 3 start
		}
		idx := buildBitmapSubtitleSeekIndex("hdmv_pgs_subtitle", scale, pkts)
		for _, tc := range []struct {
			name    string
			seek    time.Duration
			want    time.Duration
			wantUse bool
		}{
			{"before first cue", 500 * time.Millisecond, 0, false},
			{"inside first epoch", 1500 * time.Millisecond, 0, false},
			{"trailing clear before new epoch", 3 * time.Second, 2 * time.Second, true},
			{"blank gap before resumed normal-case cue", 7 * time.Second, 4 * time.Second, true},
			{"inside resumed normal-case cue", 9 * time.Second, 4 * time.Second, true},
			{"trailing clear after resumed cue before epoch 3", 12 * time.Second, 10 * time.Second, true},
			{"inside epoch 3", 15 * time.Second, 14 * time.Second, true},
		} {
			got, use := idx.resolve(tc.seek)
			if got != tc.want || use != tc.wantUse {
				t.Fatalf("%s (seek=%v): resolve = (%v, %v), want (%v, %v)", tc.name, tc.seek, got, use, tc.want, tc.wantUse)
			}
		}
	})

	t.Run("80+ normal-case updates resolve back to enclosing epoch without cap truncation", func(t *testing.T) {
		pkts := []embeddedsub.Packet{
			{PTS: 1 * time.Second, Data: makeTestPGSPCS(0x80, 1)},
			{PTS: 2 * time.Second, Data: makeTestPGSPCS(0x00, 0)},
			{PTS: 4 * time.Second, Data: makeTestPGSPCS(0x80, 1)},
		}
		for i := 1; i <= 80; i++ {
			pkts = append(pkts, embeddedsub.Packet{
				PTS:  4*time.Second + time.Duration(i)*200*time.Millisecond,
				Data: makeTestPGSPCS(0x00, 1),
			})
		}
		pkts = append(pkts, embeddedsub.Packet{PTS: 25 * time.Second, Data: makeTestPGSPCS(0x00, 0)})
		idx := buildBitmapSubtitleSeekIndex("hdmv_pgs_subtitle", scale, pkts)
		if got, use := idx.resolve(22 * time.Second); !use || got != 4*time.Second {
			t.Fatalf("80 normal-case updates resolve = (%v, %v), want (4s, true)", got, use)
		}
		if got, use := idx.resolve(26 * time.Second); !use || got != 25*time.Second {
			t.Fatalf("past trailing clear resolve = (%v, %v), want (25s, true)", got, use)
		}
	})

	t.Run("mid-epoch stream start replays from beginning instead of unsafe restart point", func(t *testing.T) {
		pkts := []embeddedsub.Packet{
			{PTS: 2 * time.Second, Data: makeTestPGSPCS(0x00, 1)},
			{PTS: 4 * time.Second, Data: makeTestPGSPCS(0x00, 0)},
			{PTS: 6 * time.Second, Data: makeTestPGSPCS(0x00, 1)},
			{PTS: 10 * time.Second, Data: makeTestPGSPCS(0x80, 1)},
		}
		idx := buildBitmapSubtitleSeekIndex("hdmv_pgs_subtitle", scale, pkts)
		for _, seek := range []time.Duration{3 * time.Second, 5 * time.Second, 7 * time.Second} {
			if got, use := idx.resolve(seek); use || got != 0 {
				t.Fatalf("mid-epoch seek %v = (%v, %v), want (0, false) to replay from start", seek, got, use)
			}
		}
		if got, use := idx.resolve(11 * time.Second); !use || got != 10*time.Second {
			t.Fatalf("post-epoch seek = (%v, %v), want (10s, true)", got, use)
		}
	})

	t.Run("non-monotonic timestamps preserve decoder order and conservatively replay from start", func(t *testing.T) {
		// Independent display sets stored out of PTS order (1s, 10s, then 5s):
		// seeking to 11s must not pick 5s and skip the earlier-in-file 10s display set.
		independent := []embeddedsub.Packet{
			{PTS: 1 * time.Second, Data: makeTestPGSPCS(0x80, 1)},
			{PTS: 10 * time.Second, Data: makeTestPGSPCS(0x80, 1)},
			{PTS: 5 * time.Second, Data: makeTestPGSPCS(0x80, 1)},
		}
		idx := buildBitmapSubtitleSeekIndex("hdmv_pgs_subtitle", scale, independent)
		if !idx.nonMonotonic {
			t.Fatal("expected nonMonotonic=true for 1s, 10s, 5s packet order")
		}
		if len(idx.pgs) != 3 || idx.pgs[0].cueTime != 1*time.Second || idx.pgs[1].cueTime != 10*time.Second || idx.pgs[2].cueTime != 5*time.Second {
			t.Fatalf("expected file/decoder order preserved, got %+v", idx.pgs)
		}
		for _, seek := range []time.Duration{2 * time.Second, 6 * time.Second, 11 * time.Second} {
			if got, use := idx.resolve(seek); use || got != 0 {
				t.Fatalf("non-monotonic seek %v = (%v, %v), want (0, false) to replay from start", seek, got, use)
			}
		}

		// Dependent Normal Case update before a backward timestamp keeps file-order
		// enclosing epoch analysis and still replays conservatively from the start.
		dependent := []embeddedsub.Packet{
			{PTS: 1 * time.Second, Data: makeTestPGSPCS(0x80, 1)},  // Epoch 1
			{PTS: 10 * time.Second, Data: makeTestPGSPCS(0x00, 1)}, // Normal Case referencing Epoch 1
			{PTS: 5 * time.Second, Data: makeTestPGSPCS(0x00, 0)},  // Backward-timestamp clear
			{PTS: 12 * time.Second, Data: makeTestPGSPCS(0x80, 1)}, // Epoch 2
		}
		depIdx := buildBitmapSubtitleSeekIndex("hdmv_pgs_subtitle", scale, dependent)
		if !depIdx.nonMonotonic {
			t.Fatal("expected nonMonotonic=true for dependent out-of-order stream")
		}
		if depIdx.pgs[1].cueTime != 10*time.Second || depIdx.pgs[1].recoverAt != 1*time.Second {
			t.Fatalf("expected file-order decoder analysis for 10s update, got %+v", depIdx.pgs[1])
		}
		for _, seek := range []time.Duration{11 * time.Second, 13 * time.Second} {
			if got, use := depIdx.resolve(seek); use || got != 0 {
				t.Fatalf("dependent non-monotonic seek %v = (%v, %v), want (0, false)", seek, got, use)
			}
		}
	})
}

func TestBuildBitmapSubtitleSeekIndexTimed(t *testing.T) {
	const scale = int64(time.Millisecond)
	idx := buildBitmapSubtitleSeekIndex("dvd_subtitle", scale, []embeddedsub.Packet{
		{PTS: 2 * time.Second, Duration: 21 * time.Second},
		{PTS: 25 * time.Second, Duration: 3 * time.Second},
		{PTS: 40 * time.Second, Duration: 4 * time.Second},
	})
	for _, tc := range []struct {
		name    string
		seek    time.Duration
		want    time.Duration
		wantUse bool
	}{
		{"active first duration cue", 22 * time.Second, 0, false},
		{"active second duration cue", 26 * time.Second, 25 * time.Second, true},
		{"expired duration cues advance to next", 30 * time.Second, 40 * time.Second, true},
		{"past last duration cue", 50 * time.Second, 40 * time.Second, true},
	} {
		got, use := idx.resolve(tc.seek)
		if got != tc.want || use != tc.wantUse {
			t.Fatalf("%s = (%v, %v), want (%v, %v)", tc.name, got, use, tc.want, tc.wantUse)
		}
	}

	openIdx := buildBitmapSubtitleSeekIndex("dvb_subtitle", scale, []embeddedsub.Packet{
		{PTS: 2 * time.Second, Duration: 0},
		{PTS: 10 * time.Second, Duration: 0},
	})
	if got, use := openIdx.resolve(22 * time.Second); !use || got != 10*time.Second {
		t.Fatalf("open-ended cue = (%v, %v), want (10s, true)", got, use)
	}
}

func TestPrepareBitmapSubtitleCleanup(t *testing.T) {
	t.Run("abandoned staging directory is removed when staged track is missing", func(t *testing.T) {
		outDir := t.TempDir()
		abandonedDir := filepath.Join(outDir, stagedSubtitleDirPrefix+"abandoned")
		if err := os.Mkdir(abandonedDir, 0o700); err != nil {
			t.Fatal(err)
		}
		opts := TranscodeOpts{
			InputPath:                   filepath.Join(outDir, "missing.mkv"),
			OutputDir:                   outDir,
			TargetCodecVideo:            "h264",
			TargetCodecAudio:            "aac",
			SeekSeconds:                 22.0,
			SubtitleBurnIn:              true,
			SubtitleTrackIndex:          0,
			SubtitleCodec:               "hdmv_pgs_subtitle",
			bitmapSubtitleStageDir:      abandonedDir,
			bitmapSubtitleInputPath:     filepath.Join(abandonedDir, stagedSubtitleTrackName),
			bitmapSubtitleStageUnusable: true,
		}
		if err := prepareBitmapSubtitleInput(t.Context(), &opts, stageSubtitleTimeout); err != nil {
			t.Fatalf("prepareBitmapSubtitleInput: %v", err)
		}
		if opts.bitmapSubtitleInputPath != "" || opts.bitmapSubtitleStageDir != "" || opts.bitmapSubtitleSeekIndex != nil {
			t.Fatalf("expected staged fields cleared on fallback, got path=%q dir=%q idx=%v",
				opts.bitmapSubtitleInputPath, opts.bitmapSubtitleStageDir, opts.bitmapSubtitleSeekIndex)
		}
		if _, err := os.Stat(abandonedDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected abandoned staging dir %q removed, stat err = %v", abandonedDir, err)
		}
	})

	t.Run("canceled caller context returns error and removes abandoned staging dir", func(t *testing.T) {
		outDir := t.TempDir()
		abandonedDir := filepath.Join(outDir, stagedSubtitleDirPrefix+"canceled")
		if err := os.Mkdir(abandonedDir, 0o700); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		opts := TranscodeOpts{
			InputPath:               filepath.Join(outDir, "missing.mkv"),
			OutputDir:               outDir,
			TargetCodecVideo:        "h264",
			TargetCodecAudio:        "aac",
			SeekSeconds:             22.0,
			SubtitleBurnIn:          true,
			SubtitleTrackIndex:      0,
			SubtitleCodec:           "hdmv_pgs_subtitle",
			bitmapSubtitleStageDir:  abandonedDir,
			bitmapSubtitleInputPath: filepath.Join(abandonedDir, stagedSubtitleTrackName),
		}
		if err := prepareBitmapSubtitleInput(ctx, &opts, stageSubtitleTimeout); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if opts.bitmapSubtitleInputPath != "" || opts.bitmapSubtitleStageDir != "" {
			t.Fatalf("expected stale staged fields cleared on cancel, got path=%q dir=%q",
				opts.bitmapSubtitleInputPath, opts.bitmapSubtitleStageDir)
		}
		if _, err := os.Stat(abandonedDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected abandoned staging dir %q removed on cancel, stat err = %v", abandonedDir, err)
		}
	})
}

func TestPrepareBitmapSubtitleTimeoutFallback(t *testing.T) {
	t.Run("explicit staging timeout falls back without leaving staged path or directory", func(t *testing.T) {
		outDir := t.TempDir()
		fakeInput := filepath.Join(outDir, "dummy.mkv")
		if err := os.WriteFile(fakeInput, []byte("not-a-real-mkv"), 0o600); err != nil {
			t.Fatal(err)
		}
		opts := TranscodeOpts{
			InputPath:          fakeInput,
			OutputDir:          outDir,
			TargetCodecVideo:   "h264",
			TargetCodecAudio:   "aac",
			SeekSeconds:        22.0,
			SubtitleBurnIn:     true,
			SubtitleTrackIndex: 0,
			SubtitleCodec:      "hdmv_pgs_subtitle",
		}
		// 1ns internal stage timeout with a live caller context exercises the
		// explicit timeout fallback path (same as restart detached context).
		if err := prepareBitmapSubtitleInput(t.Context(), &opts, time.Nanosecond); err != nil {
			t.Fatalf("expected explicit fallback (nil error) on internal stage timeout, got %v", err)
		}
		if opts.bitmapSubtitleInputPath != "" || opts.bitmapSubtitleStageDir != "" || opts.bitmapSubtitleInputSeekSet {
			t.Fatalf("expected clean preroll fallback after timeout, got path=%q dir=%q seekSet=%v",
				opts.bitmapSubtitleInputPath, opts.bitmapSubtitleStageDir, opts.bitmapSubtitleInputSeekSet)
		}
		if opts.bitmapSubtitleStageUnusable {
			t.Fatal("transient staging timeout must not permanently disable future staging attempts")
		}
		entries, err := os.ReadDir(outDir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), stagedSubtitleDirPrefix) {
				t.Fatalf("unexpected leftover staging dir %q", e.Name())
			}
		}
	})

	t.Run("contextBoundWriter aborts WriteKept writes when staging context is canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		var buf bytes.Buffer
		n, err := contextBoundWriter(ctx, &buf).Write([]byte("payload"))
		if !errors.Is(err, context.Canceled) || n != 0 || buf.Len() != 0 {
			t.Fatalf("contextBoundWriter.Write = (%d, %v), buf=%d; want (0, context.Canceled), buf=0", n, err, buf.Len())
		}
	})
}

func TestStartTranscodeBitmapStageLifecycleCleanup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fake ffprobe/ffmpeg")
	}
	src := writeLifecycleTestPGSMKV(t)
	t.Run("initial launch failure removes staged .mks without deleting shared segments", func(t *testing.T) {
		runBitmapStageLaunchFailureCleanup(t, src)
	})
	t.Run("reconstruct retry and CloseProcess remove staged .mks while preserving shared segments", func(t *testing.T) {
		runBitmapStageReconstructCloseProcessCleanup(t, src)
	})
}

func writeLifecycleTestPGSMKV(t *testing.T) string {
	t.Helper()
	src := filepath.Join(t.TempDir(), "movie.mkv")
	f, err := os.Create(src)
	if err != nil {
		t.Fatal(err)
	}
	idx := &embeddedsub.Index{
		Container:      embeddedsub.ContainerMatroska,
		TimestampScale: int64(time.Millisecond),
	}
	track := &embeddedsub.Track{
		Number:  1,
		CodecID: "S_HDMV/PGS",
	}
	pkts := []embeddedsub.Packet{
		{PTS: 2 * time.Second, Data: makeTestPGSPCS(0x80, 1)},
		{PTS: 23 * time.Second, Data: makeTestPGSPCS(0x00, 0)},
	}
	if err := embeddedsub.WriteKept(f, idx, track, pkts); err != nil {
		_ = f.Close()
		t.Fatalf("WriteKept fixture: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return src
}

func writeLifecycleFakeFFprobe(t *testing.T, binDir string) {
	t.Helper()
	probe := filepath.Join(binDir, "ffprobe")
	if err := os.WriteFile(probe, []byte("#!/bin/sh\necho 0.000000\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func listBitmapStageDirs(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), stagedSubtitleDirPrefix) {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out
}

func seedBitmapStageSharedSegments(t *testing.T, outDir string) (string, string) {
	t.Helper()
	initPath := filepath.Join(outDir, "init.mp4")
	segPath := filepath.Join(outDir, "segment_00000.m4s")
	if err := os.WriteFile(initPath, []byte("init"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(segPath, []byte("segment"), 0o600); err != nil {
		t.Fatal(err)
	}
	return initPath, segPath
}

func assertBitmapStageSharedSegmentsIntact(t *testing.T, initPath, segPath string) {
	t.Helper()
	for _, p := range []string{initPath, segPath} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected shared segment %q preserved, stat err = %v", p, err)
		}
	}
}

func bitmapStageLifecycleOpts(src, outDir, sessionID, ffmpegPath string) TranscodeOpts {
	return TranscodeOpts{
		InputPath:          src,
		OutputDir:          outDir,
		SessionID:          sessionID,
		FFmpegPath:         ffmpegPath,
		HWAccel:            HWAccelNone,
		SourceVideoCodec:   "h264",
		TargetCodecVideo:   "h264",
		TargetCodecAudio:   "aac",
		SegmentDuration:    2,
		SeekSeconds:        22.0,
		SubtitleBurnIn:     true,
		SubtitleTrackIndex: 0,
		SubtitleCodec:      "hdmv_pgs_subtitle",
	}
}

func runBitmapStageLaunchFailureCleanup(t *testing.T, src string) {
	t.Helper()
	binDir := t.TempDir()
	writeLifecycleFakeFFprobe(t, binDir)
	// Missing ffmpeg binary forces cmd.Start() to fail right after staging succeeds.
	missingFFmpeg := filepath.Join(binDir, "ffmpeg")

	outDir := t.TempDir()
	initPath, segPath := seedBitmapStageSharedSegments(t, outDir)

	var logBuf bytes.Buffer
	prevWriter := log.Writer()
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(prevWriter) })

	opts := bitmapStageLifecycleOpts(src, outDir, "stage-launch-fail", missingFFmpeg)
	if s, err := StartTranscode(t.Context(), opts); err == nil {
		_ = s.CloseProcess()
		t.Fatal("expected StartTranscode to fail with missing ffmpeg binary")
	}
	if !strings.Contains(logBuf.String(), stagedSubtitleDirPrefix) || !strings.Contains(logBuf.String(), stagedSubtitleTrackName) {
		t.Fatalf("expected staging to succeed before launch failure; ffmpeg log:\n%s", logBuf.String())
	}
	if leftovers := listBitmapStageDirs(t, outDir); len(leftovers) != 0 {
		t.Fatalf("launch failure leaked staged dirs: %v", leftovers)
	}
	assertBitmapStageSharedSegmentsIntact(t, initPath, segPath)
}

func runBitmapStageReconstructCloseProcessCleanup(t *testing.T, src string) {
	t.Helper()
	binDir := t.TempDir()
	writeLifecycleFakeFFprobe(t, binDir)
	counterFile := filepath.Join(t.TempDir(), "attempts")
	fakeFFmpeg := filepath.Join(binDir, "ffmpeg")
	// Attempt 1 exits immediately without writing stream.m3u8 so reconstruct
	// advances via CloseProcess; Attempt 2 writes a manifest and stays alive.
	script := fmt.Sprintf(`#!/bin/sh
n=0
if [ -f %q ]; then
	n=$(cat %q)
fi
n=$((n + 1))
echo "$n" > %q
if [ "$n" -eq 1 ]; then
	exit 1
fi
printf '#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:2.0,\nsegment_00000.ts\n' > stream.m3u8
exec sleep 30
`, counterFile, counterFile, counterFile)
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	outDir := t.TempDir()
	initPath, segPath := seedBitmapStageSharedSegments(t, outDir)

	var stagedDirs []string
	pipeline := &AutoTranscodePipeline{
		base:    bitmapStageLifecycleOpts(src, outDir, "stage-reconstruct-retry", fakeFFmpeg),
		stages:  []autoTranscodeStage{autoTranscodeMixed, autoTranscodeSoftware},
		enabled: true,
	}
	session, err := StartReconstructTranscode(t.Context(), pipeline, TranscodeStartup{
		Timeout: 5 * time.Second,
		Start: func(ctx context.Context, attempt TranscodeOpts) (*TranscodeSession, error) {
			s, err := StartTranscode(ctx, attempt)
			if err == nil {
				stagedDirs = append(stagedDirs, s.Opts().bitmapSubtitleStageDir)
			}
			return s, err
		},
	})
	if err != nil {
		t.Fatalf("StartReconstructTranscode: %v", err)
	}
	if len(stagedDirs) != 2 || stagedDirs[0] == "" || stagedDirs[1] == "" || stagedDirs[0] == stagedDirs[1] {
		t.Fatalf("expected 2 distinct staged dirs across reconstruct retry, got %v", stagedDirs)
	}
	if _, err := os.Stat(stagedDirs[0]); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed reconstruct attempt stage dir %q leaked, stat err = %v", stagedDirs[0], err)
	}
	if _, err := os.Stat(filepath.Join(stagedDirs[1], stagedSubtitleTrackName)); err != nil {
		t.Fatalf("winning reconstruct attempt staged track missing: %v", err)
	}
	if dirs := listBitmapStageDirs(t, outDir); len(dirs) != 1 || dirs[0] != stagedDirs[1] {
		t.Fatalf("expected only winning stage dir %q in output dir, got %v", stagedDirs[1], dirs)
	}
	assertBitmapStageSharedSegmentsIntact(t, initPath, segPath)

	if err := session.CloseProcess(); err != nil {
		t.Fatalf("CloseProcess: %v", err)
	}
	if leftovers := listBitmapStageDirs(t, outDir); len(leftovers) != 0 {
		t.Fatalf("CloseProcess leaked staged dirs: %v", leftovers)
	}
	assertBitmapStageSharedSegmentsIntact(t, initPath, segPath)
}
