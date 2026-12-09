package scanner

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

// The dumps are ffprobe -show_data output for x265 test encodes tagged level
// 6.2, checked against FFmpeg's trace_headers bitstream filter.
func TestHEVCMaxDecPicBufferingFromFFprobeDump(t *testing.T) {
	for _, tc := range []struct {
		name string
		dump string
		want int
	}{
		{
			// Matroska CodecPrivate: an hvcC record holding VPS, SPS and PPS.
			name: "hvcC record",
			dump: `
00000000: 0122 2000 0000 9000 0000 0000 baf0 00fc  ." .............
00000010: fdfa fa00 000f 0320 0001 0018 4001 0c01  ....... ....@...
00000020: ffff 2220 0000 0300 9000 0003 0000 0300  .." ............
00000030: ba9d 9809 2100 0100 2b42 0101 2220 0000  ....!...+B.." ..
00000040: 0300 9000 0003 0000 0300 baa0 0a08 0c1f  ................
00000050: 3b65 9d99 2930 bc05 a020 0000 0300 2000  ;e..)0... .... .
00000060: 0003 0301 2200 0100 0644 01c0 73c1 89    ...."....D..s..
`,
			want: 7,
		},
		{
			// MPEG-TS extradata is Annex B. Three temporal sub-layers put
			// sub-layer fields in profile_tier_level before the buffer.
			name: "Annex B with sub-layers",
			dump: `
00000000: 0000 0001 4001 0c04 ffff 2220 0000 0300  ....@....." ....
00000010: 9000 0003 0000 0300 ba00 0095 94ac a565  ...............e
00000020: 0240 0000 0000 0142 0104 2220 0000 0300  .@.....B.." ....
00000030: 9000 0003 0000 0300 ba00 00a0 0a08 0c1f  ................
00000040: 3b65 9594 aca5 654a 4c2f 0168 0800 0003  ;e....eJL/.h....
00000050: 0008 0000 0300 c040 0000 0000 0144 01c0  .......@.....D..
00000060: 73c1 8900                                s...
`,
			want: 5,
		},
		{
			name: "SPS cut short",
			dump: `
00000000: 0000 0001 4001 0c01 ffff 2220 0000 0300  ....@....." ....
00000010: 9000 0003 0000 0300 ba95 9009 0000 0000  ................
00000020: 0142 0101 2220 0000 0300 9000 0003 0000  .B.." ..........
`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := hevcMaxDecPicBuffering(parseFFprobeDataDump(tc.dump))
			if got != tc.want || ok != (tc.want > 0) {
				t.Fatalf("hevcMaxDecPicBuffering = %d, %v; want %d", got, ok, tc.want)
			}
		})
	}
}

// Playback's probe repair reads a 6.x-tagged HEVC track's buffer once: a
// stored 0 (parameter sets unreadable) settles it as much as a real value.
func TestPrimaryVideoTrackMissingDecPicBuffering(t *testing.T) {
	zero := 0
	for _, tc := range []struct {
		name  string
		track models.VideoTrack
		want  bool
	}{
		{name: "6.2 never read", track: models.VideoTrack{Codec: "hevc", Level: 186}, want: true},
		{name: "6.2 read but unknown", track: models.VideoTrack{Codec: "hevc", Level: 186, MaxDecPicBuffering: &zero}},
		{name: "5.1 is not read", track: models.VideoTrack{Codec: "hevc", Level: 153}},
	} {
		if got := primaryVideoTrackMissingDecPicBuffering([]models.VideoTrack{tc.track}); got != tc.want {
			t.Errorf("%s: missing = %v, want %v", tc.name, got, tc.want)
		}
	}
}
