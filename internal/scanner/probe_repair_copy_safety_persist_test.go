package scanner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// conflictingPPSAnnexB is a two-NAL Annex-B stream that redefines
// pic_parameter_set_id 0 with two different payloads — what
// DetectMultiplePPSH264 reports as multi-PPS. Written as printf octal escapes
// so a /bin/sh stub can emit it: 00 00 01 68 80 | 00 00 01 68 C0.
const conflictingPPSAnnexB = `\000\000\001\150\200\000\000\001\150\300`

// fakeFFmpeg writes a stub ffmpeg that appends one line to a log file per
// invocation and emits the given printf-escaped payload on stdout. It returns
// the stub's path and a func reporting how many times it ran.
func fakeFFmpeg(t *testing.T, stdoutPayload string, delay time.Duration) (string, func() int) {
	t.Helper()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "invocations.log")
	ffmpegPath := filepath.Join(dir, "ffmpeg")
	sleep := ""
	if delay > 0 {
		sleep = fmt.Sprintf("sleep %.2f\n", delay.Seconds())
	}
	script := fmt.Sprintf("#!/bin/sh\necho run >> %q\n%sprintf '%s'\n", logPath, sleep, stdoutPayload)
	writeFakeTool(t, ffmpegPath, script)
	return ffmpegPath, func() int { return countFFmpegRuns(t, logPath) }
}

// fakeFFmpegGated is like fakeFFmpeg but blocks after recording its invocation
// until the returned release func is called, so a test can observe that a scan
// has actually started — rather than assume it via a fixed sleep — before
// letting it complete.
func fakeFFmpegGated(t *testing.T, stdoutPayload string) (ffmpegPath string, runs func() int, release func()) {
	t.Helper()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "invocations.log")
	releasePath := filepath.Join(dir, "release")
	ffmpegPath = filepath.Join(dir, "ffmpeg")
	// The invocation is logged before the gate so the log is the signal that
	// this process has started, not that it has finished.
	script := fmt.Sprintf("#!/bin/sh\necho run >> %q\nwhile [ ! -f %q ]; do sleep 0.01; done\nprintf '%s'\n", logPath, releasePath, stdoutPayload)
	writeFakeTool(t, ffmpegPath, script)
	runs = func() int { return countFFmpegRuns(t, logPath) }
	release = func() {
		if err := os.WriteFile(releasePath, nil, 0o644); err != nil {
			t.Fatalf("write gated fake ffmpeg release file: %v", err)
		}
	}
	return ffmpegPath, runs, release
}

// countFFmpegRuns reports how many invocations a fake ffmpeg has logged.
func countFFmpegRuns(t *testing.T, logPath string) int {
	t.Helper()
	data, err := os.ReadFile(logPath)
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		t.Fatalf("read fake ffmpeg log: %v", err)
	}
	runs := 0
	for _, b := range data {
		if b == '\n' {
			runs++
		}
	}
	return runs
}

type recordedPPSWrite struct {
	fileID      int
	multiplePPS bool
	scanSize    int64
	// scanMtime is flattened to a comparable pair so a write for a row with no
	// mtime is distinguishable from one that carries the zero time.
	scanMtime    time.Time
	scanMtimeSet bool
}

type fakeCopySafetyWriter struct {
	mu     sync.Mutex
	writes []recordedPPSWrite
	err    error
}

func (w *fakeCopySafetyWriter) UpdateMultiplePPS(_ context.Context, fileID int, multiplePPS bool, scanSize int64, scanMtime *time.Time) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	write := recordedPPSWrite{
		fileID:      fileID,
		multiplePPS: multiplePPS,
		scanSize:    scanSize,
	}
	if scanMtime != nil {
		write.scanMtime = *scanMtime
		write.scanMtimeSet = true
	}
	w.writes = append(w.writes, write)
	return w.err
}

func (w *fakeCopySafetyWriter) recorded() []recordedPPSWrite {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]recordedPPSWrite(nil), w.writes...)
}

func copySafetyTestFile(mtime time.Time) *models.MediaFile {
	modified := mtime
	return &models.MediaFile{
		ID:             42,
		FilePath:       "/library/movie.mkv",
		FileSize:       1234,
		FileModifiedAt: &modified,
		CodecVideo:     "h264",
		VideoTracks:    []models.VideoTrack{{Codec: "h264"}},
	}
}

// A scan reads the opening seconds over storage that can be slow, so the file
// can be rewritten in place while it runs. The row then refuses the write, and
// the verdict is about bytes nobody is serving: it must not be memoized as
// though it described the file, and the caller has to be told, because a
// verdict that never reached the row must not be pushed at live sessions either.
func TestScanCopySafetyReportsASupersededWriteAsStale(t *testing.T) {
	ffmpegPath, runs := fakeFFmpeg(t, conflictingPPSAnnexB, 0)
	writer := &fakeCopySafetyWriter{err: ErrStaleCopySafetyScan}
	ensurer := &PlaybackProbeEnsurer{ffmpegPath: ffmpegPath, copySafetyRepo: writer}

	mtime := time.Date(2026, time.March, 4, 5, 6, 7, 0, time.UTC)
	file := copySafetyTestFile(mtime)

	multi, stale, err := ensurer.ScanCopySafety(context.Background(), file)
	if err != nil {
		t.Fatalf("ScanCopySafety() error = %v, want a superseded write reported as stale, not failed", err)
	}
	if !stale {
		t.Fatal("ScanCopySafety() stale = false, want true for a write the row refused")
	}
	if multi {
		t.Fatal("ScanCopySafety() = true alongside stale, want no verdict claimed for a superseded generation")
	}
	if runs() != 1 {
		t.Fatalf("ffmpeg ran %d times, want 1", runs())
	}
	// Nothing was memoized, so the file is still unresolved: the next request
	// for whatever generation the row now holds scans it properly.
	if !ensurer.NeedsCopySafetyScan(file) {
		t.Fatal("NeedsCopySafetyScan() = false after a superseded write, want the file still unresolved")
	}
	if _, known := ensurer.KnownCopySafetyVerdict(context.Background(), file); known {
		t.Fatal("KnownCopySafetyVerdict() reported a verdict for a superseded generation")
	}
}

// A file rewritten in place keeps its row ID and changes its bytes. Two callers
// that disagree about the size and mtime are therefore looking at two different
// bitstreams, and must not share a scan: the joiner would take the leader's
// verdict for its own file — clearing the condemnation of a copy-unsafe
// replacement, or condemning a copy-safe one.
func TestCopySafetyScanDoesNotShareAFlightAcrossFileGenerations(t *testing.T) {
	mtime := time.Date(2026, time.March, 4, 5, 6, 7, 0, time.UTC)

	for _, tc := range []struct {
		name   string
		mutate func(*models.MediaFile)
	}{
		{
			name: "mtime changed",
			mutate: func(f *models.MediaFile) {
				later := mtime.Add(time.Hour)
				f.FileModifiedAt = &later
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ffmpegPath, runs, release := fakeFFmpegGated(t, conflictingPPSAnnexB)
			writer := &fakeCopySafetyWriter{}
			ensurer := &PlaybackProbeEnsurer{ffmpegPath: ffmpegPath, copySafetyRepo: writer}

			replaced := copySafetyTestFile(mtime)
			tc.mutate(replaced)

			var wg sync.WaitGroup
			errs := make([]error, 2)
			for i, file := range []*models.MediaFile{copySafetyTestFile(mtime), replaced} {
				wg.Add(1)
				go func(i int, file *models.MediaFile) {
					defer wg.Done()
					_, errs[i] = ensurer.ensureCopySafety(context.Background(), file)
				}(i, file)
			}

			// Both scans are held inside the stub, so "two ffmpeg processes have
			// started" is only reachable if the two generations were given
			// separate flights. A shared flight leaves the second caller parked
			// on the first and the count stuck at one.
			timeout := ""
			deadline := time.Now().Add(5 * time.Second)
			for runs() != 2 {
				if time.Now().After(deadline) {
					timeout = fmt.Sprintf("timed out with %d ffmpeg runs, want one scan per file generation", runs())
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			release()
			wg.Wait()
			if timeout != "" {
				t.Fatal(timeout)
			}
			for i, err := range errs {
				if err != nil {
					t.Fatalf("ensureCopySafety() caller %d error = %v", i, err)
				}
			}
			if writes := writer.recorded(); len(writes) != 2 {
				t.Fatalf("UpdateMultiplePPS called %d times, want one verdict per generation: %+v", len(writes), writes)
			}
		})
	}
}

func TestPersistedCopySafetyVerdict(t *testing.T) {
	mtime := time.Date(2026, time.March, 4, 5, 6, 7, 0, time.UTC)
	base := func() *models.MediaFile {
		file := copySafetyTestFile(mtime)
		verdict := true
		scanSize := file.FileSize
		scanMtime := mtime
		file.MultiplePPS = &verdict
		file.MultiplePPSScanSize = &scanSize
		file.MultiplePPSScanMtime = &scanMtime
		return file
	}

	tests := []struct {
		name      string
		mutate    func(*models.MediaFile)
		wantMulti bool
		wantOK    bool
	}{
		{name: "valid", mutate: func(*models.MediaFile) {}, wantMulti: true, wantOK: true},
		{name: "never scanned", mutate: func(f *models.MediaFile) { f.MultiplePPS = nil }},
		{name: "size drifted", mutate: func(f *models.MediaFile) { f.FileSize = 4321 }},
		{
			name: "mtime drifted",
			mutate: func(f *models.MediaFile) {
				later := mtime.Add(time.Second)
				f.FileModifiedAt = &later
			},
		},
		{name: "file mtime unknown", mutate: func(f *models.MediaFile) { f.FileModifiedAt = nil }},
		{
			name: "sub-microsecond mtime drift is absorbed",
			mutate: func(f *models.MediaFile) {
				jittered := mtime.Add(17 * time.Nanosecond).Local()
				f.FileModifiedAt = &jittered
			},
			wantMulti: true,
			wantOK:    true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			file := base()
			tc.mutate(file)
			multi, ok := persistedCopySafetyVerdict(file)
			if ok != tc.wantOK || multi != tc.wantMulti {
				t.Fatalf("persistedCopySafetyVerdict() = (%v, %v), want (%v, %v)", multi, ok, tc.wantMulti, tc.wantOK)
			}
		})
	}
}
