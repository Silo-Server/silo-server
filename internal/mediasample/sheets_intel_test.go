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

// TestRunSheetsCopiesFramesOnIntel: without the copy, scale_vaapi passes a
// frame that needs no scaling through, and Intel's driver crashes when the
// decoder closes while its own surface is being downloaded (#6738).
func TestRunSheetsCopiesFramesOnIntel(t *testing.T) {
	for _, tt := range []struct {
		name, accel string
		amd, want   bool
	}{
		{"Intel VAAPI", hwAccelVAAPI, false, true},
		{"QSV", hwAccelQSV, false, true},
		{"AMD VAAPI", hwAccelVAAPI, true, false},
	} {
		for _, inputAspect := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/input aspect %v", tt.name, inputAspect), func(t *testing.T) {
				list := &fakeSheets{format: "matroska,webm", frames: []fakeSheetFrame{tagged(10, 5), tagged(20, 15)}}
				var graph string
				exec := func(ctx context.Context, name string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
					if i := slices.Index(args, videoFilterOption); i >= 0 {
						graph = args[i+1]
					}
					return list.exec(ctx, name, args, stdin, stdout, stderr)
				}
				req := sheetsRequest(secondsFrom(5, 10, 2), 2, 1)
				req.Sheets.UseInputAspect = inputAspect
				req.Attempts = []Attempt{{Hardware: true}}
				runner := Runner{Exec: exec, HWAccel: tt.accel, HWDevice: "/dev/dri/renderD128", IsIntelVAAPI: func(device string) bool { return device == "/dev/dri/renderD128" && !tt.amd }}
				if _, err := runner.Run(t.Context(), req); err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(graph, "scale_vaapi=") || strings.Contains(graph, ":out_chroma_location=") != tt.want {
					t.Fatalf("graph %q, want the frame copy: %v", graph, tt.want)
				}
			})
		}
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
