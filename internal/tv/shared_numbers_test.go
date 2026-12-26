package tv

import (
	"slices"
	"testing"
)

// TestSharingNumber: channels share a number when more than one of those
// asked about has it, written the same; none share having no number.
func TestSharingNumber(t *testing.T) {
	numbers := []string{"3", "5", "5", "5.1", "", "", "3", "05"}
	x := &adminIndex{base: &lineupBase{}}
	for _, number := range numbers {
		x.base.channels = append(x.base.channels, Channel{Number: number})
	}
	if got := x.sharingNumber([]int32{0, 1, 2, 3, 4, 5, 6, 7}); !slices.Equal(got, []int32{0, 1, 2, 6}) {
		t.Errorf("all: %v", got)
	}
	// The other channel at 3 is not among them, as one that is off is not.
	if got := x.sharingNumber([]int32{0, 1, 2}); !slices.Equal(got, []int32{1, 2}) {
		t.Errorf("without place 6: %v", got)
	}
}
