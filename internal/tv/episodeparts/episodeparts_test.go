package episodeparts

import (
	"slices"
	"testing"
)

func TestJoined(t *testing.T) {
	for name, test := range map[string]struct {
		titles []string
		want   []bool
	}{
		"numbers in brackets":     {[]string{"Pilot", "The Siege (1)", "The Siege (2)", "After"}, []bool{false, true, false, false}},
		"three parts":             {[]string{"Exodus: Part 1", "Exodus: Part 2", "Exodus: Part 3"}, []bool{true, true, false}},
		"words and numerals":      {[]string{"Pilot, Part One", "Pilot, Part Two", "Home (I)", "Home (II)"}, []bool{true, false, true, false}},
		"another story's part":    {[]string{"The Siege (1)", "The Storm (2)"}, []bool{false, false}},
		"a number in the name":    {[]string{"Room 1", "Room 2", "Apollo 13"}, []bool{false, false, false}},
		"a season of parts":       {[]string{"Part 1", "Part 2", "Part 3"}, []bool{false, false, false}},
		"longer than a story":     {[]string{"Dune (1)", "Dune (2)", "Dune (3)", "Dune (4)", "Dune (5)"}, []bool{false, false, false, false, false}},
		"the word inside another": {[]string{"Rampart 1", "Rampart 2"}, []bool{false, false}},
	} {
		episodes := make([]Episode, len(test.titles))
		for i, title := range test.titles {
			episodes[i] = Episode{Title: title, Season: 1, Number: i + 1}
		}
		if got := Joined(episodes); !slices.Equal(got, test.want) {
			t.Errorf("%s: %v, want %v", name, got, test.want)
		}
	}
	// Part two is missing: part three does not follow part one.
	if got := Joined([]Episode{{"Lost (1)", 1, 1}, {"Lost (2)", 1, 3}}); got[0] {
		t.Error("parts with an episode between them are joined")
	}
}
