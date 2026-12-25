package handlers

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// TestATitlePageStartsASplitVersionAtItsFirstPart: a finished or unmarked split
// episode remembers its last part at position 0, and Play opens the first part.
func TestATitlePageStartsASplitVersionAtItsFirstPart(t *testing.T) {
	version := func(id int) []catalog.FileVersion { return []catalog.FileVersion{{FileID: id}} }
	lastPart := 12
	detail := &catalog.WatchDetail{
		Versions: []catalog.FileVersion{{FileID: 11}, {FileID: lastPart}},
		PlaybackVariants: []catalog.PlaybackVariant{{Parts: []catalog.PlaybackVariantPart{
			{PartIndex: 1, DefaultFileID: 11, Versions: version(11)},
			{PartIndex: 2, DefaultFileID: lastPart, Versions: version(lastPart)},
		}}},
		UserData: &catalog.SeasonUserData{LastFileID: &lastPart},
	}
	if got := playsFile(detail); got != 11 {
		t.Fatalf("from the beginning Play starts file %d, want the first part, 11", got)
	}
	detail.UserData.PositionSeconds = 2000
	if got := playsFile(detail); got != lastPart {
		t.Fatalf("partway through Play starts file %d, want the remembered part, %d", got, lastPart)
	}
}
