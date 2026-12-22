package mediasample

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
)

// TestRunSheetsDecodesSmallVideosInSoftwareOnIntel: scale_vaapi passes a frame
// that needs no scaling through, so the download would wait on the decoder's
// own surface while the decoder closes, which crashes Intel's driver (#6738).
func TestRunSheetsDecodesSmallVideosInSoftwareOnIntel(t *testing.T) {
	maxW, maxH := gpuScaleFactor*testTileW, gpuScaleFactor*testTileH
	size := func(w, h int) string { return fmt.Sprintf(", %dx%d", w, h) }
	for _, tt := range []struct {
		name, accel, size string
		amd               bool
		want              string
	}{
		{"fits", hwAccelVAAPI, size(maxW, maxH), false, softwareDecoder},
		{"fits on QSV", hwAccelQSV, size(maxW, maxH), false, softwareDecoder},
		{"wider", hwAccelVAAPI, size(maxW+2, maxH), false, "hardware:vaapi"},
		{"taller", hwAccelVAAPI, size(maxW, maxH+2), false, "hardware:vaapi"},
		{"fits on another vendor", hwAccelVAAPI, size(maxW, maxH), true, "hardware:vaapi"},
		{"unknown size", hwAccelVAAPI, "", false, "hardware:vaapi"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			list := &fakeSheets{format: "matroska,webm", frames: []fakeSheetFrame{tagged(10, 5), tagged(20, 15)}}
			hardwareDecodes := 0
			exec := func(ctx context.Context, name string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
				err := list.exec(ctx, name, args, stdin, stdout, stderr)
				if !slices.Contains(args, "concat") {
					_, _ = io.WriteString(stderr, "  Stream #0:0: Video: h264 (High), yuv420p(progressive)"+tt.size+", 25 fps\n")
				} else if slices.Contains(args, hwaccelOption) {
					hardwareDecodes++
				}
				return err
			}
			req := sheetsRequest(secondsFrom(5, 10, 2), 2, 1)
			req.Attempts = []Attempt{{Hardware: true}, {}}
			runner := Runner{Exec: exec, HWAccel: tt.accel, HWDevice: "/dev/dri/renderD128", IsIntelVAAPI: func(string) bool { return !tt.amd }}
			result, err := runner.Run(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			if result.Decoder != tt.want || (hardwareDecodes > 0) != (tt.want != softwareDecoder) {
				t.Fatalf("decoder %q after %d hardware decodes, want %q", result.Decoder, hardwareDecodes, tt.want)
			}
		})
	}
}

// TestRunSheetsLogsACrashedRepair keeps the sheets when ffmpeg crashes in a
// repair, but says so: the run still counts as a success.
func TestRunSheetsLogsACrashedRepair(t *testing.T) {
	var log bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	list := &fakeSheets{format: "matroska,webm", frames: []fakeSheetFrame{tagged(10, 5)}}
	exec, _ := runSequence([]*fakeSheets{list, {}}, map[int]error{1: errors.New("signal: segmentation fault")})
	if _, err := (Runner{Exec: exec}).Run(t.Context(), sheetsRequest(secondsFrom(5, 10, 2), 2, 1)); err != nil {
		t.Fatal(err)
	}
	if got := log.String(); !strings.Contains(got, "level=WARN") || !strings.Contains(got, "segmentation fault") {
		t.Fatalf("log %q, want a warning naming the crash", got)
	}
}
