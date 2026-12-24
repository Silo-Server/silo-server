package scanner

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

func writeRejectingFFprobe(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ffprobe")
	writeFakeTool(t, path, "#!/bin/sh\nexit 1\n")
	return path
}

func TestIsProbeRejectionSeparatesRefusedFilesFromProbeTrouble(t *testing.T) {
	ctx := t.Context()
	media := filepath.Join(t.TempDir(), "S01E03.mkv")
	if err := os.WriteFile(media, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := ProbeFile(ctx, writeRejectingFFprobe(t), media)
	if err == nil || !IsProbeRejection(ctx, media, err) {
		t.Fatalf("non-zero ffprobe exit = %v, want a rejection", err)
	}

	_, err = ProbeFile(ctx, filepath.Join(t.TempDir(), "missing-ffprobe"), media)
	if err == nil || IsProbeRejection(ctx, media, err) {
		t.Fatalf("missing binary = %v, want a non-rejection error", err)
	}

	garbage := filepath.Join(t.TempDir(), "ffprobe")
	writeFakeTool(t, garbage, "#!/bin/sh\nprintf 'not json'\n")
	_, err = ProbeFile(ctx, garbage, media)
	if err == nil || IsProbeRejection(ctx, media, err) {
		t.Fatalf("unparseable output = %v, want a non-rejection error", err)
	}

	slow := filepath.Join(t.TempDir(), "ffprobe")
	writeFakeTool(t, slow, "#!/bin/sh\nexec sleep 30\n")
	timeoutCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	_, err = ProbeFile(timeoutCtx, slow, media)
	if err == nil || IsProbeRejection(timeoutCtx, media, err) {
		t.Fatalf("timed-out probe = %v, want a non-rejection error", err)
	}

	if IsProbeRejection(ctx, media, nil) {
		t.Fatal("nil error reported as a rejection")
	}

	// ffprobe can exit 0 on a damaged file after guessing its format: an AVI
	// with a broken header reads as a bare MPEG-4 stream at score 5. A guess
	// (AVPROBE_SCORE_RETRY, 25, or lower) of a format the extension does not
	// name is checked by reading the file with the extension's own demuxer,
	// and counts as a rejection only when that read fails too.
	const invalid = "Invalid data found when processing input"
	avi := filepath.Join(t.TempDir(), "Movie (2019).avi")
	if err := os.WriteFile(avi, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name        string
		score       int
		forcedExit  int
		forcedError string
		wideScore   int
		wideFormat  string
		rejection   bool
		failure     bool
	}{
		{"guess the container demuxer refuses", 25, 1, invalid, 25, "m4v", true, true},
		{"guess the container demuxer reads", 5, 0, invalid, 5, "m4v", false, false},
		{"guess a wider read is sure of", 25, 1, invalid, 26, "m4v", false, false},
		// A wider read that finds another format neither confirms the guess
		// nor shows damage.
		{"guess a wider read contradicts", 25, 1, invalid, 26, "mp3", false, true},
		// A read that storage fails says nothing about the file, whichever
		// of the two reads it is.
		{"guess a wider read cannot finish", 25, 1, invalid, -1, "m4v", false, true},
		{"guess the container demuxer cannot finish reading", 25, 1, "Input/output error", -2, "m4v", false, true},
		{"confident reading", 26, 1, invalid, 26, "m4v", false, false},
	} {
		guess := filepath.Join(t.TempDir(), "ffprobe")
		writeFakeTool(t, guess, fmt.Sprintf(`#!/bin/sh
score=%d
format=m4v
for arg; do
	case "$arg" in
	-f)
		echo '%s' >&2
		exit %d
		;;
	-formatprobesize)
		score=%d
		format=%s
		;;
	esac
done
if [ "$score" -eq -1 ]; then
	echo 'Movie.avi: Input/output error' >&2
	exit 1
elif [ "$score" -lt 0 ]; then
	echo 'Movie.avi: Invalid data found when processing input' >&2
	exit 1
fi
printf '%%s\n' '{"format":{"format_name":"'"$format"'","probe_score":'"$score"'},"streams":[{"codec_type":"video","codec_name":"mpeg4","width":640,"height":360}]}'
`, tc.score, tc.forcedError, tc.forcedExit, tc.wideScore, tc.wideFormat))
		probe, err := ProbeFile(ctx, guess, avi)
		if got := err != nil && IsProbeRejection(ctx, avi, err); got != tc.rejection || (err != nil) != tc.failure {
			t.Fatalf("%s: err = %v, rejection = %v, want rejection %v and failure %v", tc.name, err, got, tc.rejection, tc.failure)
		}
		if err == nil && probe.Container != "m4v" {
			t.Fatalf("%s: container = %q, want the guess kept", tc.name, probe.Container)
		}
	}

	// The shell and the dynamic loader exit 126 or 127 when ffprobe itself
	// cannot start, such as a shared library it cannot map.
	for _, code := range []int{126, 127} {
		broken := filepath.Join(t.TempDir(), "ffprobe")
		writeFakeTool(t, broken, fmt.Sprintf("#!/bin/sh\necho 'ffprobe: error while loading shared libraries' >&2\nexit %d\n", code))
		_, err = ProbeFile(ctx, broken, media)
		if err == nil || IsProbeRejection(ctx, media, err) {
			t.Fatalf("ffprobe that could not start (exit %d) = %v, want a non-rejection error", code, err)
		}
	}
}

// The files from issue #1791: real ffprobe refuses zero-byte, random-byte and
// truncated media with a non-zero exit, which must classify as a rejection.
func TestIsProbeRejectionWithRealFFprobe(t *testing.T) {
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe unavailable")
	}
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty.mkv")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// A fixed seed keeps the bytes the same on every run: freshly random bytes
	// occasionally look like a format ffprobe accepts, which made this flaky.
	random := make([]byte, 256<<10)
	if _, err := rand.NewChaCha8([32]byte{0x19, 0x17, 0x91}).Read(random); err != nil {
		t.Fatal(err)
	}
	corrupt := filepath.Join(dir, "corrupt.mkv")
	if err := os.WriteFile(corrupt, random, 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []string{empty, corrupt}
	if truncated, ok := writeTruncatedMP4(t, dir); ok {
		cases = append(cases, truncated)
	}
	cut, healthy := writeCutShortFiles(t, dir)
	cases = append(cases, cut...)
	for _, path := range cases {
		_, err := ProbeFile(t.Context(), ffprobe, path)
		if err == nil || !IsProbeRejection(t.Context(), path, err) {
			t.Fatalf("%s: probe error = %v, want a rejection", filepath.Base(path), err)
		}
	}
	for _, path := range healthy {
		if _, err := ProbeFile(t.Context(), ffprobe, path); err != nil {
			t.Fatalf("%s: probe error = %v, want a healthy file read", filepath.Base(path), err)
		}
	}
}

// writeTruncatedMP4 encodes a short MP4 whose moov atom is written at the end,
// as ffmpeg does by default, and keeps only its first part, so the index is
// missing. It reports false when ffmpeg is unavailable.
func writeTruncatedMP4(t *testing.T, dir string) (string, bool) {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		return "", false
	}
	whole := filepath.Join(dir, "whole.mp4")
	if out, err := exec.Command(ffmpeg, "-v", "error", "-f", "lavfi", "-i", "testsrc=duration=2:size=320x240:rate=24",
		"-c:v", "mpeg4", "-y", whole).CombinedOutput(); err != nil {
		t.Fatalf("encode test mp4: %v: %s", err, out)
	}
	data, err := os.ReadFile(whole)
	if err != nil {
		t.Fatal(err)
	}
	truncated := filepath.Join(dir, "truncated.mp4")
	if err := os.WriteFile(truncated, data[:len(data)/2], 0o600); err != nil {
		t.Fatal(err)
	}
	return truncated, true
}

// writeCutShortFiles returns, as cut, files from issue #5339 that lost the
// end of their data but kept a readable header, so ffprobe reads them without
// an error: an MP4 with its index at the front and a Matroska file, each cut to
// 40% of its bytes. As whole it returns the same files uncut. It returns
// nothing when ffmpeg is unavailable.
func writeCutShortFiles(t *testing.T, dir string) (cut, whole []string) {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		return nil, nil
	}
	encode := func(name string, args ...string) string {
		path := filepath.Join(dir, name)
		args = append([]string{"-v", "error", "-f", "lavfi", "-i", "testsrc=duration=10:size=320x240:rate=24",
			"-f", "lavfi", "-i", "sine=frequency=440:duration=10", "-c:v", "mpeg4", "-c:a", "aac"}, append(args, "-y", path)...)
		if out, err := exec.Command(ffmpeg, args...).CombinedOutput(); err != nil {
			t.Fatalf("encode %s: %v: %s", name, err, out)
		}
		return path
	}
	whole = []string{
		encode("whole-faststart.mp4", "-movflags", "+faststart"),
		encode("whole.mkv"),
	}
	for _, path := range whole {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		short := filepath.Join(dir, "cut-"+filepath.Base(path))
		if err := os.WriteFile(short, data[:len(data)*2/5], 0o600); err != nil {
			t.Fatal(err)
		}
		cut = append(cut, short)
	}
	return cut, whole
}

// ffprobe also exits non-zero when it cannot read the file at all. That is a
// permissions or storage problem, not a damaged file, so it is not a
// rejection and playback keeps the retryable answer.
func TestIsProbeRejectionIgnoresFilesTheServerCannotRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads files regardless of their mode")
	}
	ctx := t.Context()
	locked := filepath.Join(t.TempDir(), "S01E06.mkv")
	if err := os.WriteFile(locked, []byte("valid bytes the server may not read"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o600) })

	_, err := ProbeFile(ctx, writeRejectingFFprobe(t), locked)
	if err == nil || IsProbeRejection(ctx, locked, err) {
		t.Fatalf("unreadable file = %v, want a non-rejection", err)
	}
	if ffprobe, lookErr := exec.LookPath("ffprobe"); lookErr == nil {
		_, err := ProbeFile(ctx, ffprobe, locked)
		if err == nil || IsProbeRejection(ctx, locked, err) {
			t.Fatalf("real ffprobe on an unreadable file = %v, want a non-rejection", err)
		}
	}

	missing := filepath.Join(t.TempDir(), "gone.mkv")
	_, err = ProbeFile(ctx, writeRejectingFFprobe(t), missing)
	if err == nil || IsProbeRejection(ctx, missing, err) {
		t.Fatalf("vanished file = %v, want a non-rejection", err)
	}

	s := &Scanner{ffprobePath: writeRejectingFFprobe(t)}
	if _, _, rejected := s.probeFile(ctx, locked, false); rejected {
		t.Fatal("scanner reported an unreadable file as rejected")
	}
}

func TestPlaybackProbeEnsurerRecordsAndClearsProbeRejection(t *testing.T) {
	media := filepath.Join(t.TempDir(), "S01E03.mkv")
	if err := os.WriteFile(media, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	file := &models.MediaFile{ID: 7, FilePath: media}
	repo := &probeRepairTestRepository{files: map[int]*models.MediaFile{file.ID: file}}
	ensurer := &PlaybackProbeEnsurer{
		fileRepo:    repo,
		ffprobePath: writeRejectingFFprobe(t),
		timeout:     5 * time.Second,
	}

	got, err := ensurer.Ensure(t.Context(), file)
	if err != nil {
		t.Fatalf("Ensure error = %v, want the rejection reported on the row", err)
	}
	if got == nil || !got.ProbeRejected() {
		t.Fatalf("Ensure returned %+v, want a rejected file", got)
	}
	if repo.markCalls != 1 || repo.files[file.ID].ProbeFailedAt == nil {
		t.Fatalf("mark calls = %d, stored ProbeFailedAt = %v", repo.markCalls, repo.files[file.ID].ProbeFailedAt)
	}

	// The file is replaced with a readable one: the next repair probes it,
	// and the successful probe clears the mark.
	ensurer.probeFile = func(context.Context, string, string) (*ProbeData, error) {
		return completeProbeRepairTestData(), nil
	}
	got, err = ensurer.Ensure(t.Context(), repo.files[file.ID])
	if err != nil {
		t.Fatalf("Ensure after replacement = %v", err)
	}
	if got.ProbeFailedAt != nil || got.ProbeRejected() || got.ProbeUpdatedAt == nil {
		t.Fatalf("after a successful probe ProbeFailedAt=%v ProbeUpdatedAt=%v", got.ProbeFailedAt, got.ProbeUpdatedAt)
	}
	if stored := repo.files[file.ID]; stored.ProbeFailedAt != nil {
		t.Fatalf("stored ProbeFailedAt = %v, want cleared", stored.ProbeFailedAt)
	}
}

// A page does not probe a file marked damaged again while it is the file that
// was probed (#6939). It does probe a replaced file, even after playback failed
// on the damaged one, and playback probes any file.
func TestPageProbesDamagedFileOnlyOnceReplaced(t *testing.T) {
	scanned := time.Date(2026, time.December, 1, 12, 0, 0, 123456789, time.UTC)
	page := (*PlaybackProbeEnsurer).EnsureProbeForPage
	play := (*PlaybackProbeEnsurer).EnsureCopySafetyCached
	for _, tc := range []struct {
		name    string
		size    int64
		modtime time.Time
		open    func(*PlaybackProbeEnsurer, context.Context, *models.MediaFile) (*models.MediaFile, error)
		probed  bool
	}{
		{"unchanged file on a page", 4, scanned, page, false},
		{"unchanged file on a mount with coarser times", 4, scanned.Truncate(2 * time.Second), page, false},
		{"new size on a page", 5, scanned, page, true},
		{"new modification time on a page", 4, scanned.Add(time.Minute), page, true},
		{"unchanged file about to be played", 4, scanned, play, true},
	} {
		media := filepath.Join(t.TempDir(), "movie.mkv")
		if err := os.WriteFile(media, make([]byte, tc.size), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(media, tc.modtime, tc.modtime); err != nil {
			t.Fatal(err)
		}
		stored := scanned.Truncate(time.Microsecond)
		file := &models.MediaFile{ID: 11, FilePath: media, FileSize: 4, FileModifiedAt: &stored, ProbeFailedAt: &stored}
		probeErr := errTailUnsettled
		probes := 0
		ensurer := &PlaybackProbeEnsurer{
			fileRepo:    &probeRepairTestRepository{files: map[int]*models.MediaFile{file.ID: file}},
			ffprobePath: "ffprobe",
			probeFile: func(context.Context, string, string) (*ProbeData, error) {
				probes++
				return completeProbeRepairTestData(), probeErr
			},
		}
		if _, err := play(ensurer, t.Context(), file); !errors.Is(err, errTailUnsettled) {
			t.Fatalf("%s: play of the damaged file = %v, want its probe error", tc.name, err)
		}
		probeErr = nil

		got, _ := tc.open(ensurer, t.Context(), file)
		if probed := probes == 2; probed != tc.probed || got.ProbeRejected() == tc.probed {
			t.Errorf("%s: probed = %v, damaged = %v; want probed = %v", tc.name, probed, got.ProbeRejected(), tc.probed)
		}
	}
}

func TestPlaybackProbeEnsurerKeepsProbedRowsOnRejection(t *testing.T) {
	probedAt := time.Now().UTC()
	// Probed once, but missing chapters, so it is due for a repair probe.
	file := &models.MediaFile{
		ID: 8, FilePath: "/library/show/S01E01.mkv", ProbeSource: "local", ProbeUpdatedAt: &probedAt,
		Duration: 1200, Container: "mkv", CodecVideo: "h264", Resolution: "1080p",
		VideoTracks: []models.VideoTrack{{Codec: "h264", ColorRange: "tv"}},
	}
	repo := &probeRepairTestRepository{files: map[int]*models.MediaFile{file.ID: file}}
	ensurer := &PlaybackProbeEnsurer{fileRepo: repo, ffprobePath: writeRejectingFFprobe(t), timeout: 5 * time.Second}

	got, err := ensurer.EnsureProbeOnly(t.Context(), file)
	if err == nil {
		t.Fatal("a failed repair of a probed row should still report the probe error")
	}
	if got.ProbeRejected() || repo.markCalls != 0 {
		t.Fatalf("probed row was marked rejected (mark calls %d)", repo.markCalls)
	}
}

// writeStderrFFprobe is a fake ffprobe that prints stderr and exits 1.
func writeStderrFFprobe(t *testing.T, stderr string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ffprobe")
	writeFakeTool(t, path, "#!/bin/sh\ncat >&2 <<'EOF'\n"+stderr+"\nEOF\nexit 1\n")
	return path
}

// ffprobe can open a file and still fail to read it partway through, as on a
// flaky network mount. Its error output names the operating-system failure;
// that is a storage problem, not damaged content.
func TestIsProbeRejectionIgnoresReadFailuresFFprobeReports(t *testing.T) {
	ctx := t.Context()
	media := filepath.Join(t.TempDir(), "S01E08.mkv")
	if err := os.WriteFile(media, []byte("readable header bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, stderr := range []string{
		"S01E08.mkv: Input/output error",
		"[matroska,webm @ 0x1] Read error at pos. 1048576 (0x100000)\nS01E08.mkv: Connection timed out",
		"S01E08.mkv: Stale file handle",
	} {
		_, err := ProbeFile(ctx, writeStderrFFprobe(t, stderr), media)
		if err == nil || IsProbeRejection(ctx, media, err) {
			t.Fatalf("stderr %q: %v, want a non-rejection", stderr, err)
		}
	}
	for _, stderr := range []string{
		"S01E08.mkv: Invalid data found when processing input",
		"[mov,mp4,m4a,3gp,3g2,mj2 @ 0x1] moov atom not found\nS01E08.mkv: Invalid data found when processing input",
	} {
		_, err := ProbeFile(ctx, writeStderrFFprobe(t, stderr), media)
		if err == nil || !IsProbeRejection(ctx, media, err) {
			t.Fatalf("stderr %q: %v, want a rejection", stderr, err)
		}
	}
}

// A file cut short behind an intact header (issue #5339) reads without an
// error, so ProbeFile reads its last seconds too. Only data that stops well
// short of the header's length, with ffprobe finding nothing there or saying
// the file ended early, makes it a rejection. A whole file whose header
// overstates its length, a container whose duration is only an estimate, a
// read the storage failed, and a first read that a second one contradicts are
// not. A storage failure fails the probe, so it is retried later.
func TestProbeFileRejectsFilesCutShortBehindTheirHeader(t *testing.T) {
	ctx := t.Context()
	media := filepath.Join(t.TempDir(), "Movie (2020).mp4")
	if err := os.WriteFile(media, []byte("readable header bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	const noPackets = `{"packets": []}`
	const cutAtFour = `{"packets": [{"pts_time": "3.958333", "dts_time": "3.958333", "duration_time": "0.041667"}]}`
	const toTheEnd = `{"packets": [{"pts_time": "59.958333", "duration_time": "0.041667"}]}`
	const ioError = "Movie (2020).mp4: Input/output error"
	for _, tc := range []struct {
		name       string
		format     string
		tail       string
		tailStderr string
		tailExit   int
		// secondTail is what a second read of the end prints; empty means
		// the same as tail.
		secondTail  string
		wantRejects bool
		// start is the format's start_time; empty means 0.
		start string
	}{
		{"MP4 index past the end of the file", "mov,mp4,m4a,3gp,3g2,mj2", noPackets, "", 0, "", true, ""},
		{"Matroska that ended early", "matroska,webm", cutAtFour, "[matroska,webm @ 0x1] File ended prematurely", 0, "", true, ""},
		{"whole file", "matroska,webm", toTheEnd, "", 0, "", false, ""},
		{"header overstates a whole file", "matroska,webm", cutAtFour, "", 0, "", false, ""},
		{"estimated duration", "mpegts", noPackets, "", 0, "", false, ""},
		{"storage failed the read", "mov,mp4,m4a,3gp,3g2,mj2", noPackets, ioError, 0, "", false, ""},
		{"subtitle outlasts the cut", "matroska,webm", `{"packets": [{"stream_index": 0, "pts_time": "3.9", "duration_time": "0.1"}, {"stream_index": 1, "pts_time": "8.1", "duration_time": "51.9"}]}`, "File ended prematurely", 0, "", true, ""},
		{"tail read failed", "mov,mp4,m4a,3gp,3g2,mj2", noPackets, "Could not seek", 1, "", false, ""},
		{"first read cut short by storage", "mov,mp4,m4a,3gp,3g2,mj2", noPackets, "", 0, toTheEnd, false, ""},
		{"MP4 whose timestamps start later", "mov,mp4,m4a,3gp,3g2,mj2", `{"packets": [{"stream_index": 0, "pts_time": "60.0", "duration_time": "0.02"}]}`, "partial file", 0, "", true, "20.000000"},
	} {
		if tc.secondTail == "" {
			tc.secondTail = tc.tail
		}
		if tc.start == "" {
			tc.start = "0.000000"
		}
		ffprobe := filepath.Join(t.TempDir(), "ffprobe")
		writeFakeTool(t, ffprobe, fmt.Sprintf(`#!/bin/sh
if [ "$1" = "-read_intervals" ]; then
	echo '%s' >&2
	if [ -e "$0.read" ]; then
		printf '%%s\n' '%s'
	else
		: > "$0.read"
		printf '%%s\n' '%s'
	fi
	exit %d
fi
printf '%%s\n' '{"format":{"format_name":"%s","probe_score":100,"start_time":"%s","duration":"60.000000"},"streams":[{"index":0,"codec_type":"audio","codec_name":"aac","duration":"60.000000"},{"index":1,"codec_type":"subtitle","codec_name":"subrip"},{"index":2,"codec_type":"data","codec_name":"none"}]}'
`, tc.tailStderr, tc.secondTail, tc.tail, tc.tailExit, tc.format, tc.start))
		_, err := ProbeFile(ctx, ffprobe, media)
		wantFailure := tc.wantRejects || tc.tailStderr == ioError
		if got := err != nil && IsProbeRejection(ctx, media, err); got != tc.wantRejects || (err != nil) != wantFailure {
			t.Fatalf("%s: err = %v, rejection = %v, want rejection %v", tc.name, err, got, tc.wantRejects)
		}
	}
}

// Playing a file marked damaged probes it again (issue #5339): the repair
// probe must check the end of the file too, or a file cut short behind an
// intact header would lose its mark and be offered as playable. A read of the
// end that settles nothing, such as one ffprobe fails, must not clear the
// mark either: the repair fails and is retried. A row not marked damaged is
// repaired despite such a read, as a library scan treats the file as whole.
func TestPlaybackProbeEnsurerKeepsFileCutShortMarked(t *testing.T) {
	media := filepath.Join(t.TempDir(), "Movie (2020).mp4")
	if err := os.WriteFile(media, []byte("readable header bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		tail     string
		tailExit int
		marked   bool
		wantErr  bool
	}{
		{"cut short", `{"packets": []}`, 0, true, false},
		{"tail read failed", `{}`, 1, true, true},
		{"tail read failed on a row not marked", `{}`, 1, false, false},
	} {
		ffprobe := filepath.Join(t.TempDir(), "ffprobe")
		writeFakeTool(t, ffprobe, fmt.Sprintf(`#!/bin/sh
if [ "$1" = "-read_intervals" ]; then
	printf '%%s\n' '%s'
	exit %d
fi
printf '%%s\n' '{"format":{"format_name":"mov,mp4,m4a,3gp,3g2,mj2","probe_score":100,"start_time":"0.000000","duration":"60.000000"},"streams":[{"codec_type":"audio","codec_name":"aac","duration":"60.000000"}]}'
`, tc.tail, tc.tailExit))
		file := &models.MediaFile{ID: 10, FilePath: media}
		if tc.marked {
			markedAt := time.Now().UTC()
			file.ProbeFailedAt = &markedAt
		}
		repo := &probeRepairTestRepository{files: map[int]*models.MediaFile{file.ID: file}}
		ensurer := &PlaybackProbeEnsurer{fileRepo: repo, ffprobePath: ffprobe, timeout: 5 * time.Second}

		got, err := ensurer.Ensure(t.Context(), file)
		if (err != nil) != tc.wantErr {
			t.Fatalf("%s: Ensure error = %v, want error %v", tc.name, err, tc.wantErr)
		}
		stored := repo.files[file.ID]
		if !tc.marked {
			if stored.ProbeUpdatedAt == nil {
				t.Fatalf("%s: stored %+v, want the probe stored", tc.name, stored)
			}
			continue
		}
		if stored.ProbeFailedAt == nil || stored.ProbeUpdatedAt != nil || (err == nil && !got.ProbeRejected()) {
			t.Fatalf("%s: Ensure returned %+v, stored %+v, want the file still marked damaged", tc.name, got, stored)
		}
	}
}

// A DASH manifest saved under a cataloged extension must not cause ffprobe to
// select the dash demuxer and read files named in BaseURL, and an unadmitted
// format_name in ffprobe output must be refused even if the binary ignored
// -format_whitelist.
func TestProbeFileRejectsDASHManifestDisguisedAsMedia(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()

	t.Run("real ffprobe rejects disguised DASH manifest", func(t *testing.T) {
		ffmpeg, err := exec.LookPath("ffmpeg")
		if err != nil {
			t.Skip("ffmpeg unavailable")
		}
		ffprobe, err := exec.LookPath("ffprobe")
		if err != nil {
			t.Skip("ffprobe unavailable")
		}
		secretMP4 := filepath.Join(dir, "secret.mp4")
		if out, err := exec.CommandContext(ctx, ffmpeg, "-v", "error", "-y",
			"-f", "lavfi", "-i", "color=c=black:s=64x64:d=1:r=5",
			"-c:v", "libx264", "-preset", "ultrafast", secretMP4).CombinedOutput(); err != nil {
			t.Fatalf("encode target mp4: %v: %s", err, out)
		}
		mpd := fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<MPD xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance"
     xmlns="urn:mpeg:dash:schema:mpd:2011"
     profiles="urn:mpeg:dash:profile:isoff-on-demand:2011"
     type="static" mediaPresentationDuration="PT1S" minBufferTime="PT1S">
  <Period>
    <AdaptationSet mimeType="video/mp4" contentType="video">
      <Representation id="1" bandwidth="100000">
        <BaseURL>file://%s</BaseURL>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>
`, secretMP4)
		disguised := filepath.Join(dir, "disguised.mkv")
		if err := os.WriteFile(disguised, []byte(mpd), 0o600); err != nil {
			t.Fatal(err)
		}
		probe, err := ProbeFile(ctx, ffprobe, disguised)
		if err == nil {
			t.Fatalf("ProbeFile() accepted DASH manifest disguised as .mkv (got container=%q codec=%q)", probe.Container, probe.CodecVideo)
		}
		if !IsProbeRejection(ctx, disguised, err) {
			t.Fatalf("ProbeFile() error = %v, want a probe rejection", err)
		}
	})

	t.Run("unadmitted format_name from ffprobe output is rejected", func(t *testing.T) {
		media := filepath.Join(dir, "fake-dash.mkv")
		if err := os.WriteFile(media, []byte("<MPD/>"), 0o600); err != nil {
			t.Fatal(err)
		}
		ffprobe := filepath.Join(dir, "ffprobe-dash")
		writeFakeTool(t, ffprobe, `#!/bin/sh
printf '%s\n' '{"format":{"format_name":"dash","probe_score":100,"duration":"60.0"},"streams":[{"index":0,"codec_type":"video","codec_name":"h264","width":640,"height":360}]}'
`)
		probe, err := ProbeFile(ctx, ffprobe, media)
		if err == nil {
			t.Fatalf("ProbeFile() accepted unadmitted format_name %q", probe.Container)
		}
		if !IsProbeRejection(ctx, media, err) {
			t.Fatalf("ProbeFile() error = %v, want a probe rejection", err)
		}
	})
}
