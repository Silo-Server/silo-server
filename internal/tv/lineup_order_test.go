package tv

import (
	"slices"
	"strconv"
	"testing"
)

// TestNumbersGivenInListOrderSortAsNumbers pins how a source's channels
// take their place in a lineup once list order numbers them: as numbers
// (10 after 9, 100 after 99), ahead of channels with no number, which keep
// their order by name. The guide and On Now page through the same order.
func TestNumbersGivenInListOrderSortAsNumbers(t *testing.T) {
	var channels []VisibleChannel
	for _, n := range []int{100, 10, 2, 99, 9, 1} {
		channels = append(channels, VisibleChannel{Channel: Channel{ID: "c" + strconv.Itoa(n), Number: strconv.Itoa(n), Name: "Z"}})
	}
	channels = append(channels, VisibleChannel{Channel: Channel{ID: "b", Name: "Beta"}}, VisibleChannel{Channel: Channel{ID: "a", Name: "Alpha"}})
	sortChannels(channels)
	got := make([]string, len(channels))
	for i, c := range channels {
		got[i] = c.ID
	}
	if want := []string{"c1", "c2", "c9", "c10", "c99", "c100", "a", "b"}; !slices.Equal(got, want) {
		t.Errorf("order %v, want %v", got, want)
	}
}

// TestEqualNumbersOfTwoSourcesKeepOneOrder pins the order of channels two
// sources numbered alike, as two sources in list order from 1 do: by name,
// then by id, the same on every read.
func TestEqualNumbersOfTwoSourcesKeepOneOrder(t *testing.T) {
	channels := []VisibleChannel{
		{Channel: Channel{ID: "b2", SourceID: "b", Number: "2", Name: "News"}},
		{Channel: Channel{ID: "a1", SourceID: "a", Number: "1", Name: "Sports"}},
		{Channel: Channel{ID: "b1", SourceID: "b", Number: "1", Name: "Music"}},
		{Channel: Channel{ID: "a2", SourceID: "a", Number: "2", Name: "News"}},
	}
	for range 3 {
		slices.Reverse(channels)
		sortChannels(channels)
		got := make([]string, len(channels))
		for i, c := range channels {
			got[i] = c.ID
		}
		if want := []string{"b1", "a1", "a2", "b2"}; !slices.Equal(got, want) {
			t.Fatalf("order %v, want %v", got, want)
		}
	}
}
