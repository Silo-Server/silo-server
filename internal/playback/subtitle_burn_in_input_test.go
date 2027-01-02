package playback

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

//nolint:misspell // ASS uses the literal Dialogue record type.
const burnInTestASS = `[Script Info]
ScriptType: v4.00+
PlayResX: 320
PlayResY: 240

[V4+ Styles]
Format: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding
Style: Default,DejaVu Sans,28,&H0000FFFF,&H000000FF,&H00000000,&H00000000,0,0,0,0,100,100,0,0,1,2,0,2,10,10,10,1

[Events]
Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
Dialogue: 0,0:00:00.50,0:00:02.00,Default,,0,0,0,,First line
Dialogue: 0,0:00:03.00,0:00:04.50,Default,,0,0,0,,{\an8}Second line
`

// testFontFile is a TrueType font on this host to attach to fixtures.
func testFontFile(t *testing.T) string {
	t.Helper()
	font := "/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf"
	if _, err := os.Stat(font); err == nil {
		return font
	}
	if out, err := exec.Command("fc-match", "--format=%{file}", "sans:fontformat=TrueType").Output(); err == nil && strings.HasSuffix(string(out), ".ttf") {
		return string(out)
	}
	t.Skip("no TrueType font installed")
	return ""
}

func burnInTestOpts(t *testing.T, ffmpeg, src string) TranscodeOpts {
	return TranscodeOpts{
		InputPath:          src,
		OutputDir:          t.TempDir(),
		FFmpegPath:         ffmpeg,
		SubtitleBurnIn:     true,
		SubtitleTrackIndex: 0,
		SubtitleCodec:      "ass",
		TargetCodecVideo:   "h264",
		TargetCodecAudio:   "aac",
	}
}

func TestBurnInStageCacheMaterializesAndEvicts(t *testing.T) {
	cache := newBurnInStageCache(1)
	cache.rootDir = t.TempDir()

	makeEntry := func(key burnInStageCacheKey, trackBody, fontBody string) stagedBurnInSubtitle {
		t.Helper()
		dir, err := cache.newEntryDir()
		if err != nil {
			t.Fatal(err)
		}
		staged := stagedBurnInSubtitle{
			trackPath: filepath.Join(dir, stagedSubtitleTrackName),
			fontsDir:  filepath.Join(dir, stagedSubtitleFontsDir),
		}
		if err := os.Mkdir(staged.fontsDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(staged.trackPath, []byte(trackBody), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(staged.fontsDir, "font-3.ttf"), []byte(fontBody), 0o600); err != nil {
			t.Fatal(err)
		}
		cache.put(key, dir, staged)
		return staged
	}

	k1 := burnInStageCacheKey{inputPath: "/a.mkv", revision: "r1", size: 10, trackIndex: 0, trackNumber: 3, codec: "ass"}
	first := makeEntry(k1, "track-1", "font-1")

	sessionDir := t.TempDir()
	mat, err := materializeStagedSubtitle(first, sessionDir)
	if err != nil {
		t.Fatalf("materialize: %v", err)
	}
	// Evicting k1 from the cache removes the cache dir, while the session's
	// materialized track and font files remain readable.
	k2 := burnInStageCacheKey{inputPath: "/b.mkv", revision: "r2", size: 20, trackIndex: 0, trackNumber: 3, codec: "ass"}
	makeEntry(k2, "track-2", "font-2")

	if _, hit := cache.get(k1); hit {
		t.Fatal("evicted cache entry still present")
	}
	if _, err := os.Stat(first.trackPath); !os.IsNotExist(err) {
		t.Fatalf("evicted cache track was not removed: %v", err)
	}
	trackData, err := os.ReadFile(mat.trackPath)
	if err != nil || string(trackData) != "track-1" {
		t.Fatalf("materialized track = %q, %v; want track-1", trackData, err)
	}
	fontData, err := os.ReadFile(filepath.Join(mat.fontsDir, "font-3.ttf"))
	if err != nil || string(fontData) != "font-1" {
		t.Fatalf("materialized font = %q, %v; want font-1", fontData, err)
	}
}
