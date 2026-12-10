package playback

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

// TestConvertToVTTCueText converts whole SRT documents. Real SRT files break
// the blank-line rule between cues in several ways; each cue must still come
// out as its own WebVTT cue.
func TestConvertToVTTCueText(t *testing.T) {
	for name, tc := range map[string]struct{ input, want string }{
		"plain cues unchanged": {
			"1\n00:00:01,000 --> 00:00:02,500\n<i>First</i> line\nSecond line\n\n2\n00:00:03,000 --> 00:00:04,000\nThird\n",
			"WEBVTT\n\n1\n00:00:01.000 --> 00:00:02.500\n<i>First</i> line\nSecond line\n\n2\n00:00:03.000 --> 00:00:04.000\nThird\n\n",
		},
		// A right-to-left cue asking for the top of the frame, with the CRLF line
		// endings and BOM that Windows-authored SRT files often carry.
		"CRLF BOM right-to-left cue": {
			"\ufeff1\r\n00:00:01,000 --> 00:00:03,000\r\n{\\an8}(مرحبا)، هذا سطر\r\nسطر ثان\r\n\r\n",
			"WEBVTT\n\n1\n00:00:01.000 --> 00:00:03.000 line:0\n(مرحبا)، هذا سطر\nسطر ثان\n\n\n",
		},
		"numbered cue without a blank line": {
			"1\n00:00:01,000 --> 00:00:02,000\nOne\n2\n00:00:03,000 --> 00:00:04,000\n{\\an8}Two\n",
			"WEBVTT\n\n1\n00:00:01.000 --> 00:00:02.000\nOne\n\n2\n00:00:03.000 --> 00:00:04.000 line:0\nTwo\n\n",
		},
		"back-to-back timing lines": {
			"00:00:01,000 --> 00:00:02,000\n00:00:03,000 --> 00:00:04,000\nTwo\n",
			"WEBVTT\n\n00:00:01.000 --> 00:00:02.000\n\n00:00:03.000 --> 00:00:04.000\nTwo\n\n",
		},
		"whitespace-only separator": {
			"1\n00:00:01,000 --> 00:00:02,000\nOne\n \n2\n00:00:03,000 --> 00:00:04,000\nTwo\n",
			"WEBVTT\n\n1\n00:00:01.000 --> 00:00:02.000\nOne\n\n2\n00:00:03.000 --> 00:00:04.000\nTwo\n\n",
		},
		// A stray CR before the settings would read as a line break.
		"stray carriage returns": {
			"1\r\r\n00:00:01,000 --> 00:00:02,000\r\r\n{\\an8}Top\r\r\n",
			"WEBVTT\n\n1\n00:00:01.000 --> 00:00:02.000 line:0\nTop\n\n",
		},
		"CR-only line endings": {
			"1\r00:00:01,000 --> 00:00:02,000\r{\\an8}Top\r\r2\r00:00:03,000 --> 00:00:04,000\rTwo\r",
			"WEBVTT\n\n1\n00:00:01.000 --> 00:00:02.000 line:0\nTop\n\n2\n00:00:03.000 --> 00:00:04.000\nTwo\n\n",
		},
		// An arrow in cue text must not start a new cue.
		"arrow in cue text": {
			"1\n00:00:01,000 --> 00:00:02,000\n{\\an8}Meet at 10:30. --> go now\nSecond line\n",
			"WEBVTT\n\n1\n00:00:01.000 --> 00:00:02.000 line:0\nMeet at 10:30. --> go now\nSecond line\n\n",
		},
		"period milliseconds": {
			"1\n00:00:01.000 --> 00:00:02.000\n{\\an8}Top\n",
			"WEBVTT\n\n1\n00:00:01.000 --> 00:00:02.000 line:0\nTop\n\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := ConvertToVTT([]byte(tc.input), "srt")
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Fatalf("got  %q\nwant %q", got, tc.want)
			}
		})
	}
}

// A DASH manifest saved as a sidecar subtitle (.ass or .sub) must not cause
// FFmpeg to select the dash demuxer and read files named in BaseURL. Valid
// sidecar subtitles (.ass, MicroDVD .sub, SubViewer .sub) must still convert.
func TestLoadExternalSubtitleAsVTTRejectsDisguisedDASHManifest(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg unavailable")
	}
	ctx := t.Context()
	dir := t.TempDir()

	// Build a real MP4 holding a subtitle cue to stand in for another file on
	// the server that a DASH manifest's BaseURL tries to read.
	secretSRT := filepath.Join(dir, "secret.srt")
	if err := os.WriteFile(secretSRT, []byte("1\n00:00:00,000 --> 00:00:05,000\nSECRET_SUBTITLE_TOKEN\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	secretMP4 := filepath.Join(dir, "secret.mp4")
	if out, err := exec.CommandContext(ctx, ffmpeg, "-v", "error", "-y",
		"-i", secretSRT, "-c:s", "mov_text", secretMP4).CombinedOutput(); err != nil {
		t.Fatalf("mux target mp4: %v: %s", err, out)
	}
	mpd := fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<MPD xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance"
     xmlns="urn:mpeg:dash:schema:mpd:2011"
     profiles="urn:mpeg:dash:profile:isoff-on-demand:2011"
     type="static" mediaPresentationDuration="PT5S" minBufferTime="PT1S">
  <Period>
    <AdaptationSet mimeType="application/mp4" contentType="text">
      <Representation id="1" bandwidth="1000">
        <BaseURL>file://%s</BaseURL>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>
`, secretMP4)

	for _, ext := range []string{"ass", "sub"} {
		t.Run("rejects disguised ."+ext, func(t *testing.T) {
			disguised := filepath.Join(dir, "disguised."+ext)
			if err := os.WriteFile(disguised, []byte(mpd), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := LoadExternalSubtitleAsVTT(ctx, models.ExternalSubtitle{Path: disguised, Format: ext}, ffmpeg)
			if err == nil {
				t.Fatalf("LoadExternalSubtitleAsVTT(.%s) succeeded on DASH manifest, output = %q", ext, got)
			}
			if strings.Contains(string(got), "SECRET_SUBTITLE_TOKEN") {
				t.Fatalf("LoadExternalSubtitleAsVTT(.%s) leaked target file content: %q", ext, got)
			}
		})
	}

	t.Run("rejects unsupported sidecar format", func(t *testing.T) {
		p := filepath.Join(dir, "weird.dash")
		if err := os.WriteFile(p, []byte(mpd), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := LoadExternalSubtitleAsVTT(ctx, models.ExternalSubtitle{Path: p, Format: "dash"}, ffmpeg); err == nil {
			t.Fatalf("LoadExternalSubtitleAsVTT(dash) succeeded: %q", got)
		}
	})

	for _, tc := range []struct {
		name    string
		format  string
		content string
		want    string
	}{
		{"valid ass", "ass", burnInTestASS, "First line"},
		{"valid microdvd sub", "sub", "{1}{1}25.000\n{25}{75}Hello MicroDVD\n", "Hello MicroDVD"},
		{"valid subviewer sub", "sub", "[INFORMATION]\n[SUBTITLE]\n00:00:01.00,00:00:03.00\nHello SubViewer\n", "Hello SubViewer"},
		{"valid subviewer sub with bare CR line endings", "sub", "[INFORMATION]\r[SUBTITLE]\r00:00:01.00,00:00:03.00\rHello SubViewer\r", "Hello SubViewer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(dir, strings.ReplaceAll(tc.name, " ", "_")+"."+tc.format)
			if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := LoadExternalSubtitleAsVTT(ctx, models.ExternalSubtitle{Path: path, Format: tc.format}, ffmpeg)
			if err != nil {
				t.Fatalf("LoadExternalSubtitleAsVTT(%s) error = %v", tc.name, err)
			}
			if !strings.Contains(string(got), "WEBVTT") || !strings.Contains(string(got), tc.want) {
				t.Fatalf("LoadExternalSubtitleAsVTT(%s) = %q, want WEBVTT containing %q", tc.name, got, tc.want)
			}
		})
	}
}
