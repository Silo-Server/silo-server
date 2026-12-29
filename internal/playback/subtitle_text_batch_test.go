package playback

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"testing"
)

// writeBatchOutputs is a fake batch that labels each rendition's contents.
func writeBatchOutputs(calls *atomic.Int32, empty map[TextSubtitleTrack]bool) TextSubtitleBatchFunc {
	return func(_ context.Context, _ string, outputs []TextSubtitleOutput) error {
		calls.Add(1)
		for _, output := range outputs {
			body := fmt.Sprintf("track %d %s", output.Ordinal, output.Format)
			if empty[output.TextSubtitleTrack] {
				body = ""
			}
			if err := os.WriteFile(output.Path, []byte(body), 0o600); err != nil {
				return err
			}
		}
		return nil
	}
}

func failSingle(t *testing.T) func(context.Context) ([]byte, error) {
	return func(context.Context) ([]byte, error) {
		t.Error("the requested track was extracted on its own")
		return nil, errors.New("unexpected single extract")
	}
}

func TestExtractTextTracksFillsEveryUncachedTrackInOneDemux(t *testing.T) {
	cache, source := newTestCache(t)
	tracks := TextSubtitleTracks([]string{"subrip", "hdmv_pgs_subtitle", "ass"})
	var calls atomic.Int32

	data, err := cache.ExtractTextTracks(t.Context(), source, TextSubtitleTrack{Ordinal: 0, Format: "srt"},
		tracks, writeBatchOutputs(&calls, nil), failSingle(t))
	if err != nil || string(data) != "track 0 srt" {
		t.Fatalf("requested track = %q, %v", data, err)
	}
	for _, track := range tracks {
		if got, ok := cache.LookupText(source, track.Ordinal, track.Format); !ok || string(got) != fmt.Sprintf("track %d %s", track.Ordinal, track.Format) {
			t.Fatalf("rendition %+v not cached by the batch: %q %t", track, got, ok)
		}
	}
	if _, ok := cache.LookupText(source, 1, "srt"); ok {
		t.Fatal("a bitmap stream was extracted as text")
	}

	data, err = cache.ExtractTextTracks(t.Context(), source, TextSubtitleTrack{Ordinal: 2, Format: "ass"},
		tracks, writeBatchOutputs(&calls, nil), failSingle(t))
	if err != nil || string(data) != "track 2 ass" || calls.Load() != 1 {
		t.Fatalf("later track = %q, %v after %d demuxes; want the cached rendition from one demux", data, err, calls.Load())
	}
}
