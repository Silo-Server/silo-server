package playback

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/image/font/gofont/gomono"
	"golang.org/x/image/font/gofont/goregular"
	"golang.org/x/image/font/gofont/gosmallcaps"
)

func writeExecutable(t *testing.T, path string, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// Fansub releases attach far more fonts than the bundle holds, often in
// alphabetical order, so the fonts a script names can come after the limit.
// The bundle must hold the attachments whose family the script names first,
// found by the names inside each font rather than its file name, then fill
// the rest in container order.
func TestExtractSubtitleFontBundleKeepsScriptFontsFirst(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script test helper is unix-only")
	}
	dir := t.TempDir()
	total := maxSubtitleFontAttachments + 8
	fontData := func(i int) []byte {
		switch i {
		case total - 3:
			return gomono.TTF
		case total - 1:
			return gosmallcaps.TTF
		default:
			return goregular.TTF
		}
	}
	streams := make([]string, 0, total)
	for i := range total {
		stream := i + 2
		data := fontData(i)
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("font-%d", stream)), data, 0o600); err != nil {
			t.Fatal(err)
		}
		streams = append(streams, fmt.Sprintf(`{"index":%d,"extradata_size":%d,"codec_name":"ttf","codec_type":"attachment","tags":{"filename":"f%02d.ttf"}}`, stream, len(data), i))
	}
	writeExecutable(t, filepath.Join(dir, "ffprobe"), "#!/bin/sh\nprintf '%s' '{\"streams\":["+strings.Join(streams, ",")+"]}'\n")
	ffmpeg := filepath.Join(dir, "ffmpeg")
	writeExecutable(t, ffmpeg, `#!/bin/sh
for arg do
 case "$arg" in
  -dump_attachment:*) cat "`+dir+`/font-${arg#-dump_attachment:}" ;;
 esac
done
`)
	scriptFonts := func(context.Context) []string { return []string{"go mono", "Go Smallcaps"} }
	fonts, err := extractSubtitleFontBundle(t.Context(), "input.mkv", ffmpeg, scriptFonts)
	if err != nil {
		t.Fatalf("extractSubtitleFontBundle returned error: %v", err)
	}
	if len(fonts) != maxSubtitleFontAttachments {
		t.Fatalf("bundle holds %d fonts, want %d", len(fonts), maxSubtitleFontAttachments)
	}
	var names []string
	for i, font := range fonts {
		names = append(names, font.Name)
		if i > 0 && font.StreamIndex < fonts[i-1].StreamIndex {
			t.Fatalf("bundle is not in container order: %v", names)
		}
		if !bytes.Equal(font.Data, fontData(font.StreamIndex-2)) {
			t.Fatalf("font %s carries another attachment's data", font.Name)
		}
	}
	for _, want := range []string{fmt.Sprintf("f%02d.ttf", total-3), fmt.Sprintf("f%02d.ttf", total-1), "f00.ttf", "f29.ttf"} {
		if !slices.Contains(names, want) {
			t.Errorf("bundle %v leaves out %s", names, want)
		}
	}
}

// A crafted collection gives each directory its own header over one shared
// name table, each seeing a slightly different slice of it so no two look
// alike, and fills the table with records that repeat one name. Without a
// budget on the records examined it decodes the table 256 times, about 11 s
// of CPU per attachment, past the extraction deadline.
func TestFontNamesBoundsCraftedCollection(t *testing.T) {
	const records = 65535
	table := binary.BigEndian.AppendUint16(nil, 0)
	table = binary.BigEndian.AppendUint16(table, records)
	// Storage at 0: every record names the same 256 bytes.
	table = binary.BigEndian.AppendUint16(table, 0)
	for range records {
		for _, v := range []uint16{1, 0, 0, fontNameIDFamily, maxFontNameBytes, 0} {
			table = binary.BigEndian.AppendUint16(table, v)
		}
	}

	const dirs = 256
	headersAt := 12 + 4*dirs
	tableAt := headersAt + 28*dirs
	data := append([]byte("ttcf"), 0, 1, 0, 0)
	data = binary.BigEndian.AppendUint32(data, dirs)
	for i := range dirs {
		data = binary.BigEndian.AppendUint32(data, uint32(headersAt+28*i))
	}
	for i := range dirs {
		data = append(data, 0, 1, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0)
		data = append(data, "name"...)
		data = binary.BigEndian.AppendUint32(data, 0)
		data = binary.BigEndian.AppendUint32(data, uint32(tableAt))
		data = binary.BigEndian.AppendUint32(data, uint32(len(table)-i))
	}
	data = append(data, table...)

	start := time.Now()
	names := fontNames(data)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("fontNames took %s on a crafted collection", elapsed)
	}
	if len(names) != 1 {
		t.Fatalf("fontNames kept %d names, want the one repeated name", len(names))
	}
}
