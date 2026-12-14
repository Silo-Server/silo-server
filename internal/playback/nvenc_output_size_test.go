package playback

import (
	"strings"
	"testing"
)

// A CUDA-decoded NVENC graph must end at a fixed size with FFmpeg's automatic
// scale off, or a mid-stream frames-context change kills the transcode (or,
// with the scale off and no fixed size, crops a reshaped frame). CPU decode
// rotates frames by a display matrix the catalog does not record, so it keeps
// the automatic scale, as does any source whose size is unknown.
func TestNVENCOutputSizePin(t *testing.T) {
	base := TranscodeOpts{
		InputPath: "/media/movie.mkv", OutputDir: "/tmp/out", SessionID: "session-pin", SourceVideoCodec: "hevc",
		SourceVideoProfile: "main10", SourceVideoBitDepth: 10, SourceVideoProgressive: true,
		TargetCodecVideo: "h264", TargetCodecAudio: "aac", SegmentDuration: 2, HWAccel: transcodeHWNVENC,
		SourceVideoWidth: 3840, SourceVideoHeight: 1600, TargetResolution: "1080p",
	}
	tests := []struct {
		name   string
		edit   func(*TranscodeOpts)
		want   []string
		forbid []string
	}{
		{
			name:   "target height keeps the source aspect without a redundant second scale_cuda",
			want:   []string{"-vf scale_cuda=w=2592:h=1080:interp_algo=lanczos:format=nv12 ", "-noautoscale"},
			forbid: []string{"scale_cuda=w=-2:h=1080", ",scale_cuda=w=2592:h=1080"},
		},
		{
			name:   "no target keeps the source size without a redundant second scale_cuda",
			edit:   func(o *TranscodeOpts) { o.TargetResolution = "" },
			want:   []string{"-vf scale_cuda=w=3840:h=1600:interp_algo=lanczos:format=nv12 ", "-noautoscale"},
			forbid: []string{"scale_cuda=format=nv12", ",scale_cuda=w=3840:h=1600"},
		},
		{
			name:   "unknown source size keeps the automatic scale",
			edit:   func(o *TranscodeOpts) { o.SourceVideoWidth, o.SourceVideoHeight = 0, 0 },
			forbid: []string{"-noautoscale", "scale_cuda=w=2592"},
		},
		{
			name:   "CPU decode keeps the automatic scale",
			edit:   func(o *TranscodeOpts) { o.SoftwareVideoDecode = true },
			forbid: []string{"-noautoscale", "scale_cuda=w=2592"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := base
			if tt.edit != nil {
				tt.edit(&opts)
			}
			joined := strings.Join(buildFFmpegArgs(opts), " ")
			for _, token := range tt.want {
				if !strings.Contains(joined, token) {
					t.Errorf("args missing %q: %s", token, joined)
				}
			}
			for _, token := range tt.forbid {
				if strings.Contains(joined, token) {
					t.Errorf("args contain %q: %s", token, joined)
				}
			}
		})
	}

	t.Run("filter_complex pins before the encoder pad", func(t *testing.T) {
		args := pinNVENCOutputSize([]string{"-filter_complex", "[0:v:0][sub]overlay_cuda" + nvencFilterComplexOutput}, 0, base)
		want := []string{"-filter_complex", "[0:v:0][sub]overlay_cuda,scale_cuda=w=2592:h=1080[vout]", "-noautoscale"}
		if strings.Join(args, " ") != strings.Join(want, " ") {
			t.Fatalf("args = %q, want %q", args, want)
		}
	})
}
