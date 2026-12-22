package mediaprobe

import "testing"

func TestContainerDolbyVisionCompatibilityID(t *testing.T) {
	for _, compatID := range []byte{0, 1, 2, 4} {
		// Profile 8, level 6, base layer and RPU present.
		config := []byte{1, 0, 16, 53, compatID << 4}
		side, ok := readDolbyVisionConfig(config)
		if !ok {
			t.Fatalf("profile 8 compatibility ID %d rejected", compatID)
		}
		video := NormalizeVideoTrack(Stream{CodecName: "hevc", SideDataList: []SideData{side}})
		if !video.DVConfigPresent || !video.DVBLCompatIDPresent || video.DVBLCompatID != int(compatID) ||
			!video.DVBLPresent || !video.DVRPUPresent || video.DVELPresent || video.DVProfile != 8 || video.DVLevel != 6 {
			t.Fatalf("profile 8 compatibility ID %d normalized to %+v", compatID, video)
		}
		if _, ok := readDolbyVisionConfig(config[:4]); ok {
			t.Fatal("accepted a record without the compatibility byte")
		}
	}
}
