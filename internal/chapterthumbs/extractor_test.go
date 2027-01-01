package chapterthumbs

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/mediasample"
	"github.com/Silo-Server/silo-server/internal/tonemap"
)

// capabilitiesFromListing loads capabilities from the ffmpeg -filters listing
// probe returns.
func capabilitiesFromListing(probe func(ffmpegPath string) ([]byte, error)) func(context.Context, string) (mediasample.Capabilities, error) {
	return func(_ context.Context, ffmpegPath string) (mediasample.Capabilities, error) {
		output, err := probe(ffmpegPath)
		if err != nil {
			return mediasample.Capabilities{}, err
		}
		return mediasample.FilterCapabilities(output), nil
	}
}

func capabilitiesWithFilters(t *testing.T, filters ...string) func(context.Context, string) (mediasample.Capabilities, error) {
	t.Helper()
	lines := make([]string, 0, len(filters))
	for _, filter := range filters {
		lines = append(lines, " .S. "+filter+" V->V")
	}
	output := strings.Join(lines, "\n")
	return capabilitiesFromListing(func(string) ([]byte, error) {
		return []byte(output), nil
	})
}

// TestExtractFrameWithoutRPUWhenOnlyTheGPUCanConvert covers a GPU that converts
// HDR10 but fails the Profile 8.1 RPU. With software tone mapping off, nothing
// else would give the chapter an image.
func TestExtractFrameWithoutRPUWhenOnlyTheGPUCanConvert(t *testing.T) {
	const rpu, base, software = "silo_tonemap_cuda+rpu", "silo_tonemap_cuda", "silo_tonemap+rpu"
	for _, tt := range []struct {
		name          string
		allowSoftware bool
		gpuError      string
		want          []string
		wantImage     bool
	}{
		{name: "software off", gpuError: "Conversion failed!", want: []string{rpu, base}, wantImage: true},
		{name: "software on", allowSoftware: true, gpuError: "Conversion failed!", want: []string{rpu, software}, wantImage: true},
		{name: "damaged file", gpuError: "Invalid data found when processing input", want: []string{rpu}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var ran []string
			image, _, err := ExtractFrame(t.Context(), FrameExtractOptions{
				FFmpegPath: "/test/ffmpeg", InputPath: "/media/hdr.mkv", HWAccel: "nvenc", VideoBitDepth: 10,
				ToneMap: true, ToneMapSource: tonemap.SourcePQ, Profile81RPU: true, AllowSoftwareToneMap: tt.allowSoftware,
				loadCapabilities: capabilitiesWithFilters(t, "silo_tonemap", "silo_tonemap_cuda", "scale_cuda", "hwdownload", "zscale"),
				RunFunc: func(_ context.Context, _ string, args []string) ([]byte, error) {
					graph := args[slices.Index(args, "-vf")+1]
					filter := "silo_tonemap"
					if strings.Contains(graph, "silo_tonemap_cuda=") {
						filter = "silo_tonemap_cuda"
					}
					if strings.Contains(graph, "apply_dovi=1") {
						filter += "+rpu"
					}
					ran = append(ran, filter)
					if filter == rpu {
						return nil, errors.New(tt.gpuError)
					}
					return []byte("jpeg"), nil
				},
			})
			if !slices.Equal(ran, tt.want) || (err == nil) != tt.wantImage || (len(image) > 0) != tt.wantImage {
				t.Fatalf("ran %q with %d image bytes and error %v, want %q and an image %t", ran, len(image), err, tt.want, tt.wantImage)
			}
		})
	}
}
