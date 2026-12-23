package playback

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// The past-end TS segment is a PAT and PMT a demuxer accepts: the generic PAT
// is byte for byte the one FFmpeg writes, CRC included, and the tables of a
// session's own segment are found behind the SDT FFmpeg writes first.
func TestPastEndTSProgramTables(t *testing.T) {
	ffmpegPAT := []byte{0x47, 0x40, 0x00, 0x10, 0x00, 0x00, 0xb0, 0x0d, 0x00, 0x01, 0xc1, 0x00, 0x00, 0x00, 0x01, 0xf0, 0x00, 0x2a, 0xb1, 0x04, 0xb2}
	generic := genericTSProgramTables()
	if len(generic) != 2*tsPacketSize || !bytes.HasPrefix(generic, ffmpegPAT) {
		t.Fatalf("generic PAT = % x, want FFmpeg's % x", generic[:len(ffmpegPAT)], ffmpegPAT)
	}

	sdt := tsSectionPacket(0x11, []byte{0x42, 0xf0, 0x00, 0x00, 0x01, 0xc1, 0x00, 0x00, 0xff, 0x01, 0xff})
	media := bytes.Repeat([]byte{0x47, 0x01, 0x00, 0x10}, tsPacketSize/4)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "seg_00074.ts"), bytes.Join([][]byte{sdt, generic, media}, nil), 0o644); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	if got := readTSProgramTables(root, "seg_00074.ts"); !bytes.Equal(got, generic) {
		t.Fatalf("readTSProgramTables() = % x, want the PAT and PMT", got)
	}

	// A PAT packet whose lengths overrun it names no PMT rather than panic.
	for name, mutate := range map[string]func(p []byte){
		"adaptation field": func(p []byte) { p[3], p[4] = 0x30, 0xff },
		"pointer field":    func(p []byte) { p[4] = 0xff },
		"section length":   func(p []byte) { p[6], p[7] = 0xb0, 0x05 },
	} {
		packet := append([]byte(nil), generic[:tsPacketSize]...)
		mutate(packet)
		if got := patProgramMapPID(packet); got != -1 {
			t.Errorf("%s: patProgramMapPID() = %d, want -1", name, got)
		}
	}
}
