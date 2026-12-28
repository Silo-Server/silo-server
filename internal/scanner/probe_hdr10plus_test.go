package scanner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// hdr10PlusStreamsJSON is a stream-level probe of an HDR10+ HEVC file: like
// real FFmpeg output, the video stream carries no HDR10+ side data. Stream 0
// is the audio track so the frame probe must select the video by its index.
const hdr10PlusStreamsJSON = `{"streams":[` +
	`{"index":0,"codec_name":"eac3","codec_type":"audio","channels":6,"disposition":{"default":1}},` +
	`{"index":1,"codec_name":"hevc","codec_type":"video","profile":"Main 10","width":3840,"height":1600,` +
	`"color_range":"tv","color_transfer":"smpte2084","color_primaries":"bt2020","pix_fmt":"yuv420p10le",` +
	`"disposition":{"default":1}}],` +
	`"format":{"filename":"movie.mkv","format_name":"matroska,webm","duration":"5400.0"}}`

// hdr10PlusFrameJSON is FFmpeg 8.1.3's answer to the scanner's frame probe
// for the first frame of the same file.
const hdr10PlusFrameJSON = `{"frames":[{"media_type":"video","side_data_list":[` +
	`{"side_data_type":"Mastering display metadata"},` +
	`{"side_data_type":"Content light level metadata"},` +
	`{"side_data_type":"HDR Dynamic Metadata SMPTE2094-40 (HDR10+)"}]}]}`

// writeHDR10PlusFFprobe writes a fake ffprobe that logs each invocation's
// arguments to the returned log file, answers the stream probe with
// streamsJSON, and runs frameScript for the frame probe.
func writeHDR10PlusFFprobe(t *testing.T, streamsJSON, frameScript string) (ffprobe, argsLog string) {
	t.Helper()
	dir := t.TempDir()
	ffprobe = filepath.Join(dir, "ffprobe")
	argsLog = filepath.Join(dir, "args.log")
	writeFakeTool(t, ffprobe, "#!/bin/sh\n"+
		"echo \"$*\" >> '"+argsLog+"'\n"+
		"case \" $* \" in\n"+
		"*\" -show_frames \"*)\n"+frameScript+"\n;;\n"+
		// The read of the file's end that checks it is whole.
		"*\" -read_intervals \"*) printf '%s' '{\"packets\":[{\"stream_index\":1,\"pts_time\":\"5399.9\"}]}' ;;\n"+
		"*) printf '%s' '"+streamsJSON+"' ;;\n"+
		"esac\n")
	return ffprobe, argsLog
}

func frameProbeInvocations(t *testing.T, argsLog string) []string {
	t.Helper()
	data, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	var frames []string
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if strings.Contains(line, "-show_frames") {
			frames = append(frames, line)
		}
	}
	return frames
}

func TestProbeFileKeepsStreamFactsWhenFrameProbeFails(t *testing.T) {
	tests := []struct {
		name          string
		frameScript   string
		wantUnchecked bool
	}{
		{name: "storage error", frameScript: "echo 'movie.mkv: Input/output error' >&2; exit 1", wantUnchecked: true},
		{name: "no frame decoded", frameScript: `printf '{"frames":[]}'`, wantUnchecked: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ffprobe, _ := writeHDR10PlusFFprobe(t, hdr10PlusStreamsJSON, tt.frameScript)

			probe, err := ProbeFile(context.Background(), ffprobe, filepath.Join(t.TempDir(), "movie.mkv"))
			if err != nil {
				t.Fatalf("ProbeFile: %v", err)
			}
			track := probe.VideoTracks[0]
			if track.HDR10Plus || track.VideoRangeType != "HDR10" || probe.CodecVideo != "hevc" {
				t.Fatalf("track = %+v, codec = %q; want the stream-level HDR10 facts", track, probe.CodecVideo)
			}
			if track.HDR10PlusUnchecked != tt.wantUnchecked {
				t.Fatalf("HDR10PlusUnchecked = %v, want %v", track.HDR10PlusUnchecked, tt.wantUnchecked)
			}
		})
	}
}

// A first packet that does not decode on its own is read again over longer
// windows before the file counts as having no frame. A stream that starts
// mid-GOP decodes nothing until its first keyframe, which a long GOP puts past
// the 24-packet read. The last read stops at the first frame: its fake writes
// one frame and then hangs, as ffprobe would while it decodes the rest.
func TestProbeFileRereadsWhenTheFirstPacketDecodesNoFrame(t *testing.T) {
	firstFrame := strings.TrimSuffix(hdr10PlusFrameJSON, "]}") + ","
	tests := []struct {
		name        string
		noFrameArgs string
		wantLast    string
		wantReads   int
	}{
		{name: "keyframe within 24 packets", noFrameArgs: `*" %+#1 "*`, wantLast: "-read_intervals %+#24 ", wantReads: 2},
		{name: "keyframe past 24 packets", noFrameArgs: `*" %+#1 "*|*" %+#24 "*`, wantLast: "-read_intervals %+#300 ", wantReads: 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ffprobe, argsLog := writeHDR10PlusFFprobe(t, hdr10PlusStreamsJSON,
				"case \" $* \" in "+tt.noFrameArgs+") printf '{\"frames\":[]}' ;;\n"+
					"*\" %+#300 \"*) printf '%s' '"+firstFrame+"'; exec sleep 60 ;;\n"+
					"*) printf '%s' '"+hdr10PlusFrameJSON+"' ;; esac")

			probe, err := ProbeFile(context.Background(), ffprobe, filepath.Join(t.TempDir(), "movie.mkv"))
			if err != nil {
				t.Fatalf("ProbeFile: %v", err)
			}
			// A last read that waited for ffprobe to exit would time out
			// and leave the track unchecked.
			if track := probe.VideoTracks[0]; !track.HDR10Plus || track.HDR10PlusUnchecked {
				t.Fatalf("track = %+v, want HDR10+ found by a later read", track)
			}
			frames := frameProbeInvocations(t, argsLog)
			if len(frames) != tt.wantReads || !strings.Contains(frames[len(frames)-1], tt.wantLast) {
				t.Fatalf("frame probes = %q, want %d reads ending with %q", frames, tt.wantReads, tt.wantLast)
			}
		})
	}
}
