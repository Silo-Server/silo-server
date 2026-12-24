package chapterthumbs

import (
	"context"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/mediasample"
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
