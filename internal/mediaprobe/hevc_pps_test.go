package mediaprobe

import (
	"bytes"
	"encoding/hex"
	"testing"
)

// An x265 4K hvcC record tagged level 6.2 that declares 7 pictures. Level 6
// allows more tiles than level 5, so the same record with tiles_enabled_flag
// set in its PPS must not report a buffer playback could admit it by.
func TestHEVCConfigReportsNoBufferForTiles(t *testing.T) {
	record, err := hex.DecodeString("0102200000009000000000" + "00baf000fcfdfafa00000f03" +
		"200001001840010c01ffff02200000030090000003000003" + "00ba9d9809" +
		"210001002b42010102200000030090000003000003" + "00baa00a080c1f3b659d992930bc05a020000003002000000303" + "01" +
		"220001000644" + "01c073c189")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		pps  byte
		want int
	}{{"no tiles", 0xc1, 7}, {"tiles", 0xc3, 0}} {
		data := bytes.Clone(record)
		data[len(data)-2] = tc.pps
		config, ok := hevcConfig(data)
		if !ok || config.stream.MaxDecPicBuffering == nil {
			t.Fatalf("%s: record was not read (ok = %v)", tc.name, ok)
		}
		if got := *config.stream.MaxDecPicBuffering; got != tc.want {
			t.Errorf("%s: buffer = %d, want %d", tc.name, got, tc.want)
		}
	}
}
