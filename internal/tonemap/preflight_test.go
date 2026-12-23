package tonemap

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

// TestValidateSourceCacheInvalidatesExecutorAndSourceFacts verifies cache keys bind every frozen input.
func TestValidateSourceCacheInvalidatesExecutorAndSourceFacts(t *testing.T) {
	resetSourcePreflightCache(t)
	request := sourcePreflightTestRequest(t)
	version := "ffmpeg version 1"
	conversions := 0
	runner := sourcePreflightTestRunner(&conversions, func() string { return version }, nil)
	validate := func(label string, request SourcePreflightRequest) {
		t.Helper()
		before := conversions
		if err := ValidateSourceWithRunner(context.Background(), request, runner); err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		if conversions != before+3 {
			t.Fatalf("%s conversion calls = %d, want %d", label, conversions, before+3)
		}
	}

	validate("initial", request)
	request.RecipeVersion = "2"
	validate("recipe", request)
	replacementFFmpeg := request.FFmpegPath + "-replacement"
	if err := os.WriteFile(replacementFFmpeg, []byte("replacement"), 0o700); err != nil {
		t.Fatal(err)
	}
	request.FFmpegPath = replacementFFmpeg
	validate("binary", request)
	version = "ffmpeg version 2"
	info, err := os.Stat(request.FFmpegPath)
	if err != nil {
		t.Fatal(err)
	}
	changed := info.ModTime().Add(2 * time.Second)
	if err := os.Chtimes(request.FFmpegPath, changed, changed); err != nil {
		t.Fatal(err)
	}
	validate("version", request)
	request.HardwareDevice = "/dev/dri/renderD129"
	validate("device", request)
	request.DriverFingerprint = "driver-2"
	validate("driver", request)
	request.SourceRevision.FileHash = "replacement-hash"
	validate("file revision", request)
	request.SourceRevision.ProbeUpdatedUnixNano++
	validate("rescan", request)
	request.SourceRevision.StreamSignature = "replacement-stream"
	validate("stream signature", request)
	request.SoftwareVideoDecode = true
	validate("software decode", request)
}

func TestValidateSourceClassifiesDeterministicRejection(t *testing.T) {
	resetSourcePreflightCache(t)
	request := sourcePreflightTestRequest(t)
	runner := func(_ context.Context, name string, args ...string) ([]byte, error) {
		if len(args) == 1 && args[0] == "-version" {
			return []byte("ffmpeg version deterministic"), nil
		}
		if strings.Contains(name, "ffprobe") {
			return []byte(`{"frames":[{"color_range":"tv","color_space":"bt709","color_transfer":"bt709","color_primaries":"bt709"}]}`), nil
		}
		return nil, nil
	}
	err := ValidateSourceWithRunner(context.Background(), request, runner)
	if !errors.Is(err, ErrSourcePreflightRejected) || errors.Is(err, ErrSourcePreflightUnavailable) {
		t.Fatalf("deterministic mismatch = %v, want ErrSourcePreflightRejected only", err)
	}
}

// TestValidateSourceChecksEverySampleOutput verifies every representative conversion is inspected.
func TestValidateSourceChecksEverySampleOutput(t *testing.T) {
	resetSourcePreflightCache(t)
	request := sourcePreflightTestRequest(t)
	conversions := 0
	outputInspections := 0
	runner := func(_ context.Context, name string, args ...string) ([]byte, error) {
		joined := strings.Join(args, " ")
		if len(args) == 1 && args[0] == "-version" {
			return []byte("ffmpeg version 1"), nil
		}
		if strings.Contains(name, "ffprobe") {
			if !strings.Contains(joined, "stream=codec_name") {
				return []byte(`{"frames":[{"color_range":"tv","color_space":"bt2020nc","color_transfer":"smpte2084","color_primaries":"bt2020"}]}`), nil
			}
			outputInspections++
			sideData := "[]"
			if outputInspections == 2 {
				sideData = `[{"side_data_type":"Mastering display metadata"}]`
			}
			return []byte(`{"streams":[{"codec_name":"h264","pix_fmt":"yuv420p","color_range":"tv","color_space":"bt709","color_transfer":"bt709","color_primaries":"bt709","side_data_list":[]}],"frames":[{"color_range":"tv","color_space":"bt709","color_transfer":"bt709","color_primaries":"bt709","side_data_list":` + sideData + `}]}`), nil
		}
		conversions++
		return nil, nil
	}
	if err := ValidateSourceWithRunner(context.Background(), request, runner); err == nil {
		t.Fatal("preflight accepted HDR metadata in a later sample")
	}
	if conversions != 2 || outputInspections != 2 {
		t.Fatalf("conversions=%d output inspections=%d, want two of each", conversions, outputInspections)
	}
}

// sourcePreflightTestRequest returns a stable request fixture.
func sourcePreflightTestRequest(t *testing.T) SourcePreflightRequest {
	t.Helper()
	dir := t.TempDir()
	path := dir + "/source.mkv"
	if err := os.WriteFile(path, []byte("source"), 0o600); err != nil {
		t.Fatal(err)
	}
	ffmpegPath := dir + "/ffmpeg"
	if err := os.WriteFile(ffmpegPath, []byte("ffmpeg"), 0o700); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return SourcePreflightRequest{
		FFmpegPath: ffmpegPath, FFprobePath: "/usr/bin/ffprobe", InputPath: path,
		DurationSeconds: 100, SourceBitDepth: 10, Mode: ModeSoftware, Backend: BackendSoftware,
		Filter: SoftwareFilterHable, Kind: SourcePQ, RecipeVersion: "1", DriverFingerprint: "driver-1",
		SourceRevision: SourceRevision{
			MediaFileID: 1, FileSize: info.Size(), FileModifiedUnixNano: normalizeRevisionTime(info.ModTime()).UnixNano(),
			FileHash: "hash", ProbeUpdatedUnixNano: 1, StreamSignature: "stream",
		},
	}
}

// sourcePreflightTestRunner returns a deterministic injectable command runner.
func sourcePreflightTestRunner(conversions *int, version func() string, conversionErr error) CommandRunner {
	return func(_ context.Context, name string, args ...string) ([]byte, error) {
		joined := strings.Join(args, " ")
		if len(args) == 1 && args[0] == "-version" {
			return []byte(version()), nil
		}
		if strings.Contains(name, "ffprobe") {
			if !strings.Contains(joined, "stream=codec_name") {
				return []byte(`{"frames":[{"color_range":"tv","color_space":"bt2020nc","color_transfer":"smpte2084","color_primaries":"bt2020"}]}`), nil
			}
			return []byte(`{"streams":[{"codec_name":"h264","pix_fmt":"yuv420p","color_range":"tv","color_space":"bt709","color_transfer":"bt709","color_primaries":"bt709","side_data_list":[]}],"frames":[{"color_range":"tv","color_space":"bt709","color_transfer":"bt709","color_primaries":"bt709","side_data_list":[]}]}`), nil
		}
		*conversions++
		return nil, conversionErr
	}
}

// resetSourcePreflightCache clears shared preflight state between tests.
func resetSourcePreflightCache(t *testing.T) {
	t.Helper()
	sourcePreflightCache.Lock()
	sourcePreflightCache.entries = make(map[string]sourcePreflightCacheEntry)
	sourcePreflightCache.nextAccess = 0
	sourcePreflightCache.Unlock()
	ffmpegVersionCache.Lock()
	ffmpegVersionCache.entries = make(map[string][]byte)
	ffmpegVersionCache.Unlock()
}

// TestValidateSourceRequiresRPUForDolbyVisionKind verifies that a Dolby
// Vision base is accepted only when the decoded frames carry the RPU the
// executor applies and the PQ transfer that admitted the source.
func TestValidateSourceRequiresRPUForDolbyVisionKind(t *testing.T) {
	tests := []struct {
		name     string
		frame    string
		accepted bool
	}{
		{name: "RPU present", frame: `{"color_range":"tv","color_space":"bt2020nc","color_transfer":"smpte2084","color_primaries":"bt2020","side_data_list":[{"side_data_type":"Dolby Vision RPU Data"},{"side_data_type":"Dolby Vision Metadata"}]}`, accepted: true},
		{name: "RPU with untagged transfer", frame: `{"color_range":"tv","color_space":"bt2020nc","color_transfer":"unknown","color_primaries":"bt2020","side_data_list":[{"side_data_type":"Dolby Vision RPU Data"},{"side_data_type":"Dolby Vision Metadata"}]}`},
		{name: "PQ tags without RPU", frame: `{"color_range":"tv","color_space":"bt2020nc","color_transfer":"smpte2084","color_primaries":"bt2020","side_data_list":[]}`},
		{name: "raw RPU buffer only", frame: `{"color_range":"tv","color_space":"bt2020nc","color_transfer":"smpte2084","color_primaries":"bt2020","side_data_list":[{"side_data_type":"Dolby Vision RPU Data"}]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resetSourcePreflightCache(t)
			request := sourcePreflightTestRequest(t)
			request.Kind, request.Filter = SourceDolbyVision, SoftwareFilterBT2390
			var conversionFilters []string
			runner := func(_ context.Context, name string, args ...string) ([]byte, error) {
				joined := strings.Join(args, " ")
				if len(args) == 1 && args[0] == "-version" {
					return []byte("ffmpeg version dv"), nil
				}
				if strings.Contains(name, "ffprobe") {
					if strings.Contains(joined, "format=start_time") {
						return []byte(`{"format":{"start_time":"0.000000"}}`), nil
					}
					if !strings.Contains(joined, "stream=codec_name") {
						if !strings.Contains(joined, "frame_side_data=side_data_type") {
							t.Fatalf("frame inspection does not request side data: %q", joined)
						}
						return []byte(`{"frames":[` + tt.frame + `]}`), nil
					}
					return []byte(`{"streams":[{"codec_name":"h264","pix_fmt":"yuv420p","color_range":"tv","color_space":"bt709","color_transfer":"bt709","color_primaries":"bt709","side_data_list":[]}],"frames":[{"color_range":"tv","color_space":"bt709","color_transfer":"bt709","color_primaries":"bt709","side_data_list":[]}]}`), nil
				}
				conversionFilters = append(conversionFilters, joined)
				return nil, nil
			}
			err := ValidateSourceWithRunner(context.Background(), request, runner)
			if tt.accepted {
				if err != nil {
					t.Fatalf("ValidateSource() = %v, want accepted", err)
				}
				for _, filter := range conversionFilters {
					if !strings.Contains(filter, "apply_dovi=1") {
						t.Fatalf("conversion %q does not apply the RPU", filter)
					}
				}
				return
			}
			if !errors.Is(err, ErrSourcePreflightRejected) {
				t.Fatalf("ValidateSource() = %v, want rejection", err)
			}
		})
	}
}
