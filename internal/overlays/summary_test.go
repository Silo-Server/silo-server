package overlays

import "testing"

func TestStoredAudioBadgeDTSX(t *testing.T) {
	for _, tc := range []struct {
		name, tracks, want string
	}{
		{"master audio", `[{"codec":"dts","profile":"DTS-HD MA + DTS:X"}]`, "DTS:X"},
		{"high resolution", `[{"codec":"dts","profile":"DTS-HD HRA + DTS:X IMAX"}]`, "DTS:X"},
		{"default dub", `[{"codec":"dts","profile":"DTS-HD MA + DTS:X"},{"codec":"ac3","default":true}]`, "AC3"},
		{"stale title", `[{"codec":"dts","profile":"DTS-HD MA","title":"from DTS:X"}]`, "DTS-HD"},
		{"incompatible codec", `[{"codec":"aac","profile":"DTS-HD MA + DTS:X"}]`, "AAC"},
	} {
		got, err := BuildStoredSummary(&StoredFile{AudioTracks: []byte(tc.tracks)})
		if err != nil || got == nil || got.Audio != tc.want {
			t.Errorf("%s: summary = %+v, err = %v, want audio %q", tc.name, got, err, tc.want)
		}
	}
}
