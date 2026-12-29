package dialogue

import (
	"context"
	_ "embed"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/embeddedsub"
	"github.com/Silo-Server/silo-server/internal/keptsub"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/subtitles"
)

//go:embed testdata/sidecar.srt
var sidecarFixture []byte

// memStore is a BuildStore that keeps what a build completes, with no
// database. It grants every claim, so the build under test always runs.
type memStore struct {
	completed map[Key][]byte
	failed    map[Key]error
}

func newMemStore() *memStore {
	return &memStore{completed: map[Key][]byte{}, failed: map[Key]error{}}
}

func (m *memStore) Status(context.Context, []int, string) (map[int]Row, time.Time, error) {
	return map[int]Row{}, time.Now(), nil
}

func (m *memStore) Claim(context.Context, Key, string, Identity, Source, time.Time) (bool, error) {
	return true, nil
}

func (m *memStore) Complete(_ context.Context, key Key, _ string, _ Identity, _ Source, payload []byte, _ int) (bool, error) {
	m.completed[key] = payload
	return true, nil
}

func (m *memStore) RecordFailure(_ context.Context, key Key, _ string, _ Identity, _ Source, cause error) error {
	m.failed[key] = cause
	return nil
}

// firstStoredCue returns the first cue Ensure stored for key, failing the
// test when it stored none.
func (m *memStore) firstStoredCue(t *testing.T, key Key) Cue {
	t.Helper()
	payload, ok := m.completed[key]
	if !ok {
		t.Fatalf("Ensure stored no transcript; it recorded a failure: %v", m.failed[key])
	}
	transcript, err := Decode(payload)
	if err != nil {
		t.Fatal(err)
	}
	if len(transcript.Cues) == 0 {
		t.Fatal("Ensure stored a transcript with no cues")
	}
	return transcript.Cues[0]
}

func requireFFmpeg(t *testing.T) string {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}
	return ffmpeg
}

// firstCueStart is the start of the first cue of subtitle bytes in any format
// ParseCues reads.
func firstCueStart(t *testing.T, data []byte) time.Duration {
	t.Helper()
	cues, err := subtitles.ParseCues(data)
	if err != nil {
		t.Fatal(err)
	}
	return cues[0].Start
}

// embeddedTrackTimes is the embedded half of Check 4.
func embeddedTrackTimes(t *testing.T) {
	ffmpeg := requireFFmpeg(t)
	ctx := context.Background()
	dir := t.TempDir()
	srt := filepath.Join(dir, "en.srt")
	if err := os.WriteFile(srt, sidecarFixture, 0o600); err != nil {
		t.Fatal(err)
	}
	media := filepath.Join(dir, "episode.mkv")
	// -output_ts_offset moves every timestamp, the subtitle track's too,
	// so the container starts at 1.5 s and the cues keep their times
	// once a demux subtracts it.
	out, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=64x36:rate=10", "-i", srt, "-t", "6",
		"-map", "0:v", "-map", "1", "-c:v", "mpeg4", "-c:s", "srt", "-metadata:s:s:0", "language=eng",
		"-output_ts_offset", "1.5", media).CombinedOutput()
	if err != nil {
		t.Skipf("ffmpeg can't make the fixture (%v): %s", err, out)
	}

	// What the player shows: the track read through the index and
	// converted to WebVTT as an HLS subtitle rendition is.
	idx, err := embeddedsub.ReadIndex(ctx, media)
	if err != nil {
		t.Fatal(err)
	}
	if len(idx.Tracks) != 1 {
		t.Fatalf("fixture has %d subtitle tracks, want 1", len(idx.Tracks))
	}
	track := &idx.Tracks[0]
	res, err := embeddedsub.ReadPackets(ctx, media, idx, track.Number, embeddedsub.WholeFrom, embeddedsub.WholeTo, embeddedsub.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	start, err := playback.SubtitleSourceStartTime(ctx, ffmpeg, media)
	if err != nil {
		t.Fatal(err)
	}
	if start < time.Second {
		t.Fatalf("fixture's container start time is %v, want 1.5 s: the test would not see a start-time error", start)
	}
	vtt, err := playback.ExtractSubtitlePacketsWebVTT(ctx, &playback.SubtitlePacketInput{
		Index: idx, Track: track, Packets: res.Packets, SourceStartTime: start,
	}, ffmpeg)
	if err != nil {
		t.Fatal(err)
	}
	want := firstCueStart(t, vtt)

	modified := time.Unix(1_700_000_000, 0)
	file := &models.MediaFile{
		ID: 1, FilePath: media, FileHash: "h", FileSize: 1, Duration: 6, FileModifiedAt: &modified,
		SubtitleTracks: []models.SubtitleTrack{{
			Index: 1, ContainerTrackID: "2", Language: "eng", Codec: "subrip",
		}},
	}
	if strconv.FormatUint(track.Number, 10) != file.SubtitleTracks[0].ContainerTrackID {
		t.Fatalf("fixture's subtitle track is container track %d, the file record names %s", track.Number, file.SubtitleTracks[0].ContainerTrackID)
	}
	store := newMemStore()
	builder := NewBuilder(BuilderConfig{
		Node: "n1", Store: store, Lister: &Lister{Reads: &fakeReads{}},
		Index: keptsub.NewIndexReader(func() string { return ffmpeg }), FFmpegPath: func() string { return ffmpeg },
	})
	if err := builder.Ensure(ctx, file, "en"); err != nil {
		t.Fatal(err)
	}
	if got := store.firstStoredCue(t, Key{MediaFileID: 1, Language: "en"}).Start; got != want {
		t.Fatalf("stored first cue starts at %v, the delivered WebVTT cue at %v (container start time %v)", got, want, start)
	}
}

// TestTranscriptTimesMatchDeliveredCues pins Check 4: a stored cue starts when
// the player shows the line, for an embedded track in a file whose container
// starts late and for a sidecar with a saved timing correction.
func TestTranscriptTimesMatchDeliveredCues(t *testing.T) {
	t.Run("embedded track in a file with a container start time", embeddedTrackTimes)

	t.Run("sidecar with a saved timing correction", func(t *testing.T) {
		ctx := context.Background()
		path := filepath.Join(t.TempDir(), "episode.en.srt")
		if err := os.WriteFile(path, sidecarFixture, 0o600); err != nil {
			t.Fatal(err)
		}
		const fileID = 2
		key := subtitles.ExternalTimingKey{MediaFileID: fileID, ContentSHA256: subtitles.ContentSHA256(sidecarFixture)}
		row := &subtitles.ExternalTiming{
			ID: 9, MediaFileID: fileID, ContentSHA256: key.ContentSHA256, Revision: 1,
			Timing: subtitles.Timing{OffsetMS: 2000},
		}
		reads := &fakeReads{timings: map[subtitles.ExternalTimingKey]*subtitles.ExternalTiming{key: row}}

		// What the player shows: the bytes ExternalDelivery returns.
		delivered, err := subtitles.ExternalDeliveryBytes(ctx, fixedTiming{row}, fileID, subtitles.FormatSRT, "eng", sidecarFixture)
		if err != nil {
			t.Fatal(err)
		}
		want := firstCueStart(t, delivered)
		if raw := firstCueStart(t, sidecarFixture); want != raw+2*time.Second {
			t.Fatalf("delivered first cue starts at %v, the sidecar's own at %v: the correction did not apply, so the test would not see a missed one", want, raw)
		}

		modified := time.Unix(1_700_000_000, 0)
		file := &models.MediaFile{
			ID: fileID, FilePath: filepath.Join(filepath.Dir(path), "episode.mkv"), FileHash: "h", FileSize: 1, Duration: 6,
			FileModifiedAt:    &modified,
			ExternalSubtitles: []models.ExternalSubtitle{{Path: path, Language: "eng", Format: "srt"}},
		}
		store := newMemStore()
		builder := NewBuilder(BuilderConfig{Node: "n1", Store: store, Lister: &Lister{Reads: reads}})
		if err := builder.Ensure(ctx, file, "en"); err != nil {
			t.Fatal(err)
		}
		if got := store.firstStoredCue(t, Key{MediaFileID: fileID, Language: "en"}).Start; got != want {
			t.Fatalf("stored first cue starts at %v, the delivered cue at %v", got, want)
		}
	})
}
