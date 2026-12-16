package chapterthumbs

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"math"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/tonemap"
)

var updateExtractGolden = flag.Bool("update-extract-golden", false, "rewrite testdata/extract_argv_golden.json")

// goldenExtraction is one recorded extraction: the arguments and timeout of
// each attempt, and the final reason, when every attempt fails.
type goldenExtraction struct {
	Name     string     `json:"name"`
	Attempts [][]string `json:"attempts"`
	Timeouts []float64  `json:"timeouts"`
	Reason   string     `json:"reason"`
}

// TestExtractFrameArgumentsMatchGolden pins every hardware, tone-map, SDR,
// and HDR case to its ffmpeg arguments, attempt timeouts, and reasons
// (testdata/extract_argv_golden.json). Every attempt fails with a generic
// error so that each planned fallback runs.
func TestExtractFrameArgumentsMatchGolden(t *testing.T) {
	bt2390 := []string{"zscale", "tonemapx", "tonemap"}
	hable := []string{"zscale", "tonemap"}
	cudaFull := []string{"zscale", "tonemapx", "tonemap", "scale_cuda", "tonemap_cuda", "hwdownload"}
	cudaStock := []string{"zscale", "tonemap", "scale_cuda", "hwdownload"}
	intelOpenCL := []string{"zscale", "tonemapx", "tonemap", "scale_vaapi", "hwmap", "tonemap_opencl", "hwdownload"}
	vtScale := []string{"zscale", "tonemapx", "tonemap", "scale_vt", "hwdownload"}

	sdr := func(input string, seek float64, accel, device string, width int) FrameExtractOptions {
		return FrameExtractOptions{InputPath: input, SeekSeconds: seek, HWAccel: accel, HWDevice: device, Width: width}
	}
	hdr := func(accel, device string, source tonemap.SourceKind, allowSoftware bool, width int) FrameExtractOptions {
		return FrameExtractOptions{
			InputPath:            "/media/hdr.mkv",
			SeekSeconds:          42.5,
			HWAccel:              accel,
			HWDevice:             device,
			ToneMap:              true,
			ToneMapSource:        source,
			AllowSoftwareToneMap: allowSoftware,
			Width:                width,
			VideoBitDepth:        10,
		}
	}

	type goldenCase struct {
		name       string
		opts       FrameExtractOptions
		filters    []string
		intelVAAPI bool
	}
	ordered := []goldenCase{
		{name: "none sdr", opts: sdr("/media/movie.mkv", 42.5, "none", "", 0)},
		{name: "none sdr rounding", opts: sdr("/media/a b/movie's.mkv", 1234.56789, "none", "", 0)},
		{name: "none sdr zero", opts: sdr("/media/movie.mkv", 0, "none", "", 0)},
		{name: "none sdr width 300", opts: sdr("/media/movie.mkv", 42.5, "none", "", 300)},
		{name: "none hdr pq bt2390", opts: hdr("none", "", tonemap.SourcePQ, true, 0), filters: bt2390},
		{name: "none hdr hlg hable", opts: hdr("none", "", tonemap.SourceHLG, true, 300), filters: hable},
		{name: "none hdr dv5 bt2390", opts: hdr("none", "", tonemap.SourceDolbyVision, true, 0), filters: bt2390},
		{name: "none hdr legacy unclassified bt2390", opts: hdr("none", "", "", true, 0), filters: bt2390},
		{name: "none hdr disabled", opts: hdr("none", "", tonemap.SourcePQ, false, 0), filters: bt2390},
		{name: "empty accel sdr", opts: sdr("/media/movie.mkv", 42.5, "", "", 0)},
		{name: "nvenc sdr", opts: sdr("/media/movie.mkv", 42.5, "nvenc", "0", 0)},
		{name: "nvenc sdr width 300", opts: sdr("/media/movie.mkv", 42.5, "nvenc", "0", 300)},
		{name: "nvenc hdr pq tonemap_cuda", opts: hdr("nvenc", "0", tonemap.SourcePQ, true, 300), filters: cudaFull},
		{name: "nvenc hdr dv5 tonemap_cuda hardware only", opts: hdr("nvenc", "", tonemap.SourceDolbyVision, false, 0), filters: cudaFull},
		{name: "nvenc hdr hlg stock hable width 300", opts: hdr("nvenc", "", tonemap.SourceHLG, true, 300), filters: cudaStock},
		{name: "nvenc hdr stock disabled", opts: hdr("nvenc", "", tonemap.SourcePQ, false, 0), filters: cudaStock},
		{name: "vaapi sdr", opts: sdr("/media/movie.mkv", 42.5, "vaapi", "/dev/dri/renderD128", 0)},
		{name: "vaapi intel hdr pq opencl", opts: hdr("vaapi", "/dev/dri/renderD128", tonemap.SourcePQ, true, 0), filters: intelOpenCL, intelVAAPI: true},
		{name: "vaapi intel hdr hlg opencl hardware only", opts: hdr("vaapi", "/dev/dri/renderD128", tonemap.SourceHLG, false, 300), filters: intelOpenCL, intelVAAPI: true},
		{name: "vaapi non-intel hdr pq software download width 300", opts: hdr("vaapi", "/dev/dri/renderD128", tonemap.SourcePQ, true, 300), filters: intelOpenCL, intelVAAPI: false},
		{name: "vaapi non-intel hdr pq hardware only", opts: hdr("vaapi", "/dev/dri/renderD128", tonemap.SourcePQ, false, 0), filters: intelOpenCL, intelVAAPI: false},
		{name: "qsv sdr", opts: sdr("/media/movie.mkv", 42.5, "qsv", "/dev/dri/renderD129", 0)},
		{name: "qsv hdr dv5 opencl width 300", opts: hdr("qsv", "/dev/dri/renderD129", tonemap.SourceDolbyVision, true, 300), filters: intelOpenCL},
		{name: "qsv hdr hlg no opencl hable", opts: hdr("qsv", "/dev/dri/renderD129", tonemap.SourceHLG, true, 0), filters: hable},
		{name: "videotoolbox sdr", opts: sdr("/media/movie.mkv", 42.5, "videotoolbox", "", 0)},
		{name: "videotoolbox hdr pq scale_vt hardware only", opts: hdr("videotoolbox", "", tonemap.SourcePQ, false, 0), filters: vtScale},
		{name: "videotoolbox hdr dv5 bt2390", opts: hdr("videotoolbox", "", tonemap.SourceDolbyVision, true, 0), filters: vtScale},
		{name: "videotoolbox hdr no scale_vt hable", opts: hdr("videotoolbox", "", tonemap.SourceHLG, true, 0), filters: hable},
		{name: "videotoolbox hdr disabled", opts: hdr("videotoolbox", "", tonemap.SourcePQ, false, 0), filters: bt2390},
	}

	runCase := func(t *testing.T, tc goldenCase) goldenExtraction {
		t.Helper()
		got := goldenExtraction{Name: tc.name, Attempts: [][]string{}, Timeouts: []float64{}}
		opts := tc.opts
		opts.FFmpegPath = "/test/ffmpeg"
		opts.loadCapabilities = capabilitiesWithFilters(t, tc.filters...)
		opts.isIntelVAAPI = func(string) bool { return tc.intelVAAPI }
		opts.RunFunc = func(ctx context.Context, _ string, args []string) ([]byte, error) {
			deadline, ok := ctx.Deadline()
			if !ok {
				t.Fatal("attempt has no deadline")
			}
			// Before -i, -threads caps the decoder, and a capped decoder
			// misses the extraction budgets on an ordinary mid-file seek.
			// Checked here so regenerating the golden file cannot bless it.
			if threads := slices.Index(args, "-threads"); threads >= 0 && threads < slices.Index(args, "-i") {
				t.Fatalf("attempt %d caps decoder threads (-threads before -i): %q", len(got.Attempts), args)
			}
			got.Attempts = append(got.Attempts, append([]string(nil), args...))
			got.Timeouts = append(got.Timeouts, math.Round(time.Until(deadline).Seconds()))
			return nil, errors.New("boom")
		}
		_, reason, err := ExtractFrame(context.Background(), opts)
		if err == nil {
			t.Fatal("ExtractFrame() succeeded, want every attempt to fail")
		}
		got.Reason = reason
		return got
	}

	if *updateExtractGolden {
		updated := make([]goldenExtraction, 0, len(ordered))
		for _, tc := range ordered {
			updated = append(updated, runCase(t, tc))
		}
		raw, err := json.MarshalIndent(updated, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile("testdata/extract_argv_golden.json", append(raw, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}

	data, err := os.ReadFile("testdata/extract_argv_golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var golden []goldenExtraction
	if err := json.Unmarshal(data, &golden); err != nil {
		t.Fatal(err)
	}
	cases := make(map[string]goldenCase, len(ordered))
	for _, tc := range ordered {
		cases[tc.name] = tc
	}
	if len(golden) != len(cases) {
		t.Fatalf("golden file has %d cases, test has %d", len(golden), len(cases))
	}
	for _, want := range golden {
		t.Run(want.Name, func(t *testing.T) {
			tc, ok := cases[want.Name]
			if !ok {
				t.Fatalf("no options for golden case %q", want.Name)
			}
			got := runCase(t, tc)
			// An extraction refused before ffmpeg starts has no attempts.
			if len(got.Attempts)+len(want.Attempts) > 0 && !reflect.DeepEqual(got.Attempts, want.Attempts) {
				t.Fatalf("attempt args\n got %q\nwant %q", got.Attempts, want.Attempts)
			}
			if len(got.Timeouts)+len(want.Timeouts) > 0 && !reflect.DeepEqual(got.Timeouts, want.Timeouts) {
				t.Fatalf("attempt timeouts %v, want %v", got.Timeouts, want.Timeouts)
			}
			if got.Reason != want.Reason {
				t.Fatalf("reason %q, want %q", got.Reason, want.Reason)
			}
		})
	}
}
