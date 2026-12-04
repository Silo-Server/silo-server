package transcodenode

import (
	"fmt"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// An audiobook stream on a node with core source access, against the core's
// real routes in process, with real FFmpeg: the node opens each part of the
// book through its own grant and reads it through the core (FFmpeg is never
// handed a library path), and the segments keep the book's timeline, from the
// start and after a rebuild that seeks into a later part. A part the catalog
// drops ends the stream.
//
//nolint:funlen,gocyclo // One walk through an audiobook stream's life on one node; its steps share the running stream.
func TestThinNodeStreamsAnAudiobookThroughTheCore(t *testing.T) {
	if testing.Short() {
		t.Skip("real FFmpeg integration test")
	}
	realFFmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	realFFprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe is not installed")
	}
	library := t.TempDir()
	// The second part is 9.5 s long but cataloged as 10 s, as the catalog's
	// whole seconds round it.
	parts := make([]*models.MediaFile, 3)
	for i, actual := range []float64{10, 9.5, 7} {
		path := filepath.Join(library, fmt.Sprintf("part%d.flac", i))
		if out, err := exec.Command(realFFmpeg, "-nostdin", "-v", "error",
			"-f", "lavfi", "-i", "sine=frequency="+strconv.Itoa(300+100*i)+":sample_rate=48000",
			"-t", strconv.FormatFloat(actual, 'f', -1, 64), "-c:a", "flac", path).CombinedOutput(); err != nil {
			t.Skipf("ffmpeg can't make the test file (%v): %s", err, out)
		}
		parts[i] = &models.MediaFile{ID: 60 + i, FilePath: path, Duration: int(math.Ceil(actual))}
	}
	bin := t.TempDir()
	script := "#!/bin/sh\nfor a in \"$@\"; do case \"$a\" in *'" + library + "'*) exit 99 ;; esac; done\nexec '" + realFFmpeg + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "ffmpeg"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	c := newThinClusterWith(t, thinClusterOptions{
		media: parts[0].FilePath, ffmpeg: filepath.Join(bin, "ffmpeg"), sourceAccess: nodepool.SourceAccessCore,
	})
	c.catalog.mu.Lock()
	for _, part := range parts {
		c.catalog.files[part.ID] = part.FilePath
	}
	c.catalog.mu.Unlock()

	const sid = "abs-book-session"
	book := make([]AudiobookStartFile, len(parts))
	for i, part := range parts {
		grant, err := c.grants.ForFile(t.Context(), thinNodeID, part)
		if err != nil {
			t.Fatal(err)
		}
		book[i] = AudiobookStartFile{MediaFileID: part.ID, SourceGrant: grant, DurationSeconds: float64(part.Duration)}
	}
	start := TranscodeStartRequest{
		SessionID: sid, PlaybackSessionID: sid, UserID: 3, ProfileID: "profile-3", MediaFileID: parts[0].ID,
		InputPath: parts[0].FilePath, SourceGrant: book[0].SourceGrant, AudiobookFiles: book,
		TargetCodecAudio: "aac", TargetAudioChannels: 1, TargetAudioBitrateKbps: 128,
		SegmentDuration: 6, TotalDuration: 27, HWAccel: playback.HWAccelNone,
	}
	status, body := c.call(http.MethodPost, "/transcode/start", start, nil)
	if status != http.StatusAccepted {
		t.Fatalf("start = %d %s", status, body)
	}
	if !strings.Contains(string(body), `"audiobook_files":3`) {
		t.Fatalf("start answer %s does not confirm the three parts", body)
	}
	list, err := os.ReadFile(filepath.Join(c.remote.Config().Playback.TranscodeDir, sid, "audiobook.ffconcat"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(list), library) || strings.Count(string(list), "option protocol_whitelist http,tcp") != 3 {
		t.Fatalf("the concat list does not read every part through the core:\n%s", list)
	}
	if got := c.health().ActiveJobsByKind[nodepool.JobKindAudioTranscode]; got != 1 {
		t.Fatalf("audio transcode jobs = %d, want the book counted as one", got)
	}

	// segmentTimes fetches segment n and returns the book times (less the
	// MPEG-TS muxer's offset) at which its first audio packet starts and its
	// last one ends.
	segmentTimes := func(n int) (first, end float64) {
		t.Helper()
		status, data := c.call(http.MethodGet, fmt.Sprintf("/transcode/%s/segment/seg_%05d.ts", sid, n), nil, nil)
		if status != http.StatusOK {
			t.Fatalf("segment %d = %d %s", n, status, data)
		}
		path := filepath.Join(t.TempDir(), "segment.ts")
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		probe, err := exec.Command(realFFprobe, "-v", "error", "-select_streams", "a:0",
			"-show_entries", "packet=pts_time,duration_time", "-of", "csv=p=0", path).Output()
		if err != nil {
			t.Fatalf("probe segment %d: %v", n, err)
		}
		lines := strings.Fields(string(probe))
		offset := float64(playback.HLSMPEGTSTimestampOffset90k) / 90_000
		parse := func(line string) (float64, float64) {
			fields := strings.Split(line, ",")
			pts, err1 := strconv.ParseFloat(fields[0], 64)
			duration, err2 := strconv.ParseFloat(fields[1], 64)
			if err1 != nil || err2 != nil {
				t.Fatalf("segment %d packet %q", n, line)
			}
			return pts - offset, duration
		}
		first, _ = parse(lines[0])
		last, duration := parse(lines[len(lines)-1])
		return first, last + duration
	}
	near := func(got, want float64) bool { return math.Abs(got-want) < 0.1 }
	for n := range 5 {
		if got, _ := segmentTimes(n); !near(got, float64(6*n)) {
			t.Fatalf("segment %d starts at %.3f s of the book, want %d", n, got, 6*n)
		}
	}
	// The third part starts at its catalog offset, 20 s, so the book ends at 27.
	if _, end := segmentTimes(4); !near(end, 27) {
		t.Fatalf("the book ends at %.3f s, want 27", end)
	}

	// The node loses the stream, as to its own restart, and rebuilds it from
	// the card the core stores, seeked into the second part.
	files := make([]playback.AudiobookFile, len(parts))
	for i, part := range parts {
		files[i] = playback.AudiobookFile{MediaFileID: part.ID, Path: part.FilePath, Duration: float64(part.Duration)}
	}
	card := playback.NewRecipeCard(3, "profile-3", parts[0].ID, "http://gpu-7:8080", playback.TranscodeOpts{
		SessionID: sid, InputPath: parts[0].FilePath, AudiobookFiles: files,
		TargetCodecAudio: "aac", TargetAudioChannels: 1, TargetAudioBitrateKbps: 128, SegmentDuration: 6, TotalDuration: 27,
	})
	card.RoutingWorkload, card.RoutingExecution = string(noderouting.WorkloadRemux), string(noderouting.ExecutionTranscode)
	card.RoutingExecutionNodeID = thinNodeID
	if err := c.recipes.Put(t.Context(), sid, card); err != nil {
		t.Fatal(err)
	}
	c.node.reapIdleSessions(0)
	if c.node.hostsSession(sid) {
		t.Fatal("the idle reap kept the stream")
	}
	if got, _ := segmentTimes(3); !near(got, 18) {
		t.Fatalf("after the rebuild segment 3 starts at %.3f s of the book, want 18", got)
	}
	c.node.mu.RLock()
	rebuilt := c.node.sessions[sid]
	c.node.mu.RUnlock()
	if rebuilt == nil || rebuilt.Opts().StartSegmentNumber != 3 || len(rebuilt.Opts().AudiobookFiles) != 3 ||
		rebuilt.Opts().HWAccel != playback.HWAccelNone {
		t.Fatalf("rebuilt stream = %+v, want the book from segment 3 in software", rebuilt)
	}

	// The catalog drops a part: its source is withdrawn at the next renewal,
	// which ends the whole stream.
	c.catalog.remove(parts[2].ID)
	c.waitFor("the stream whose part was withdrawn to end", func() bool { return !c.node.hostsSession(sid) })
}
