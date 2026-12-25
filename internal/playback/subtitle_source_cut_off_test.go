package playback

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/embeddedsub"
)

const firstCueOnly = "WEBVTT\n\n00:01.000 --> 00:02.000\nfirst cue\n"

// fakeStoppedFFmpeg is an FFmpeg that writes the start of every output, logs
// a demux error for reason, unless it is empty, and exits 0. It adds a line to
// the file at runs each time.
func fakeStoppedFFmpeg(t *testing.T, reason string) (ffmpeg, runs string) {
	t.Helper()
	dir := t.TempDir()
	ffmpeg, runs = filepath.Join(dir, "ffmpeg"), filepath.Join(dir, "runs")
	script := `#!/bin/sh
echo run >> '` + runs + `'
for arg; do
  case "$arg" in
    file:*) printf partial > "${arg#file:}" ;;
    *segments.csv) printf 'chunk00000.wav,0,1\n' > "$arg" ;;
    *chunk%05d.wav) printf partial > "${arg%chunk*}chunk00000.wav" ;;
  esac
done
printf 'WEBVTT\n\n00:01.000 --> 00:02.000\nfirst cue\n'
`
	if reason != "" {
		script += "echo '[in#0/matroska,webm @ 0x1] Error during demuxing: " + reason + "' >&2\n"
	}
	writeExecutable(t, ffmpeg, script)
	return ffmpeg, runs
}

func countRuns(t *testing.T, runs string) int {
	t.Helper()
	data, err := os.ReadFile(runs)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(data), "run\n")
}

// FFmpeg exits 0 when reading its source fails partway. What it wrote by then
// must not be cached or kept as the whole track, nor the source read again for
// the same request. A damaged source stops every run at the same place, so its
// extract is served and cached, but not kept as complete.
func TestServeExtractOfASourceTheDemuxerStoppedIn(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		served, kept bool
	}{
		{name: "read to the end", served: true, kept: true},
		{name: "read error", reason: "Input/output error"},
		{name: "damaged file", reason: "Invalid data found when processing input", served: true},
		{name: "damaged sample size", reason: "Cannot allocate memory", served: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, source := newTestCache(t)
			// KeepDemuxed holds the copy's file until the test receives from
			// keptCopy, so a copy on its way to being kept is still there.
			keptCopy := make(chan string)
			c.SetEmbeddedSource(&fakeEmbeddedSource{whole: embeddedsub.ErrNoCues, format: "matroska", keptCopy: keptCopy})
			ffmpeg, runs := fakeStoppedFFmpeg(t, tc.reason)
			rec := httptest.NewRecorder()
			err := c.ServeExtract(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/subtitle", nil),
				StreamExtractOpts{InputPath: source, SourceCodec: "subrip", Embedded: testEmbeddedRef, FFmpegPath: ffmpeg}, StreamExtractSubtitle)
			if (err == nil) != tc.served {
				t.Errorf("ServeExtract error = %v, want served %v", err, tc.served)
			}
			if tc.served && rec.Body.String() != firstCueOnly {
				t.Errorf("body = %q", rec.Body.String())
			}
			if _, cached := c.LookupWebVTT(source, 0); cached != tc.served {
				t.Errorf("cached = %v, want %v", cached, tc.served)
			}
			if got := countRuns(t, runs); got != 1 {
				t.Errorf("the source was demuxed %d times, want 1", got)
			}
			if tc.kept {
				select {
				case <-keptCopy:
				case <-time.After(10 * time.Second):
					t.Error("the copy was not kept")
				}
				return
			}
			copies, err := filepath.Glob(filepath.Join(c.dir(), "kept.part-*"))
			if err != nil {
				t.Fatal(err)
			}
			if len(copies) != 0 {
				t.Errorf("an incomplete copy is being kept: %v", copies)
			}
		})
	}
}

// FFmpeg reads past a window's end to the track's next cue. A read that fails
// there must not fail the window, whose cues have all been sent.
func TestServeExtractOfAWindowBeforeAFailedRead(t *testing.T) {
	c, source := newTestCache(t)
	ffmpeg, _ := fakeStoppedFFmpeg(t, "Input/output error")
	rec := httptest.NewRecorder()
	err := c.ServeExtract(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/subtitle", nil),
		StreamExtractOpts{InputPath: source, SourceCodec: "subrip", DurationSeconds: 60, FFmpegPath: ffmpeg}, StreamExtractSubtitle)
	if err != nil || rec.Body.String() != firstCueOnly {
		t.Errorf("window = %q, %v", rec.Body.String(), err)
	}
	if _, cached := c.LookupWebVTT(source, 0); cached {
		t.Error("the window was cached as the whole track")
	}
}

// The extracts that hand back a whole track, or the audio one is transcribed
// from, fail too when a read of the source does, so nothing stores the part
// they got.
func TestWholeExtractsFailWhenTheSourceIsCutOff(t *testing.T) {
	ffmpeg, runs := fakeStoppedFFmpeg(t, "Input/output error")
	c, source := newTestCache(t)

	want := TextSubtitleTrack{Ordinal: 0, Format: "srt"}
	batch := func(ctx context.Context, inputPath string, outputs []TextSubtitleOutput) error {
		return ExtractTextSubtitlesToFiles(ctx, inputPath, outputs, ffmpeg)
	}
	if data, err := c.ExtractTextTracks(t.Context(), source, want, []TextSubtitleTrack{want, {Ordinal: 1, Format: "srt"}}, batch, failSingle(t)); !errors.Is(err, errSourceCutOff) {
		t.Errorf("text batch = %q, %v", data, err)
	}
	if got := countRuns(t, runs); got != 1 {
		t.Errorf("the text batch demuxed the source %d times, want 1", got)
	}

	single := func(ctx context.Context) ([]byte, error) {
		data, _, err := ExtractSubtitle(ctx, source, 0, ffmpeg)
		return data, err
	}
	if data, err := c.ExtractText(t.Context(), source, 0, "srt", single); !errors.Is(err, errSourceCutOff) {
		t.Errorf("single text track = %q, %v", data, err)
	}
	for ordinal := range 2 {
		if data, ok := c.LookupText(source, ordinal, "srt"); ok {
			t.Errorf("track %d was cached cut off: %q", ordinal, data)
		}
	}

	if chunks, err := ExtractAudioChunks(t.Context(), source, 0, t.TempDir(), ffmpeg, 600); !errors.Is(err, errSourceCutOff) {
		t.Errorf("audio chunks = %v, %v", chunks, err)
	}
	if err := ExtractAudioChunksFrom(t.Context(), source, 0, t.TempDir(), ffmpeg, 0, 600, nil); !errors.Is(err, errSourceCutOff) {
		t.Errorf("incremental audio chunks: %v", err)
	}
}

// FFmpeg can print the input's path, so a file named after the demux error
// still extracts.
func TestExtractSubtitleOfAFileNamedAfterTheDemuxError(t *testing.T) {
	source := "/media/[Group] Error during demuxing: pilot.mkv"
	ffmpeg := filepath.Join(t.TempDir(), "ffmpeg")
	writeExecutable(t, ffmpeg, "#!/bin/sh\necho \"Input #0, matroska,webm, from '"+source+"':\" >&2\necho cues\n")
	if data, _, err := ExtractSubtitle(t.Context(), source, 0, ffmpeg); err != nil || string(data) != "cues\n" {
		t.Fatalf("ExtractSubtitle = %q, %v", data, err)
	}
}

// FFmpeg stops where a second Ogg file was joined on, and at a damaged FLV
// tag. It can give the same reason for a failed read, and can log the line
// that tells them apart on opening the file, before a read fails.
func TestExtractSubtitleOfContentFFmpegStopsAt(t *testing.T) {
	const newStream = "[in#0/ogg @ 0x1] failed to create or replace stream\n"
	for _, tc := range []struct {
		name, log, reason string
		served            bool
	}{
		{name: "joined files", log: newStream, reason: "Invalid argument", served: true},
		{name: "joined files with other channels", reason: "Not yet implemented in FFmpeg, patches welcome", served: true},
		{name: "damaged FLV tag", log: "[flv @ 0x1] ModEx size larger than remaining data!\n", reason: "Invalid argument", served: true},
		{name: "failed read", reason: "Invalid argument"},
		{name: "failed read in joined files", log: newStream, reason: "Input/output error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ffmpeg := filepath.Join(t.TempDir(), "ffmpeg")
			writeExecutable(t, ffmpeg, "#!/bin/sh\necho cues\ncat >&2 <<'LOG'\n"+tc.log+
				"[in#0/ogg @ 0x1] Error during demuxing: "+tc.reason+"\nLOG\n")
			if data, _, err := ExtractSubtitle(t.Context(), "/media/joined.ogv", 0, ffmpeg); (err == nil) != tc.served {
				t.Errorf("ExtractSubtitle = %q, %v, want served %v", data, err, tc.served)
			}
		})
	}
}

// At its default log level FFmpeg prints tags from another thread, and a demux
// error that lands in the middle of one loses its prefix.
func TestExtractsFindADemuxErrorAmongFFmpegsOutput(t *testing.T) {
	ffmpeg := filepath.Join(t.TempDir(), "ffmpeg")
	writeExecutable(t, ffmpeg, `#!/bin/sh
echo cues
prefix='    handler_name    : '
case " $* " in *' -loglevel warning '*) prefix='[in#0/mov @ 0x1] ' ;; esac
echo "${prefix}Error during demuxing: Input/output error" >&2
`)
	if data, _, err := ExtractSubtitle(t.Context(), "/media/movie.mp4", 0, ffmpeg); !errors.Is(err, errSourceCutOff) {
		t.Errorf("ExtractSubtitle = %q, %v", data, err)
	}
	if _, err := ExtractAudioChunks(t.Context(), "/media/movie.mp4", 0, t.TempDir(), ffmpeg, 600); !errors.Is(err, errSourceCutOff) {
		t.Errorf("ExtractAudioChunks: %v", err)
	}
}
