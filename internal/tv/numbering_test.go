package tv

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// TestPlacingChannelsMakesRoom pins where channels go and what makes room
// for them, on lineups written as "name:number", a leading "-" a channel
// that is turned off.
func TestPlacingChannelsMakesRoom(t *testing.T) {
	news := "a:101 b:102 c:103 d:104 e:105 x:200 y:201 v:7"
	for _, tc := range []struct {
		name, lineup, ids string
		place             NumberPlacement
		want              string
	}{
		{"at a free number", news, "v", NumberPlacement{Number: 150}, "v 7>150"},
		{"at a taken number, up to the next one free", news, "v", NumberPlacement{Number: 104}, "v 7>104, d 104>105, e 105>106"},
		{"the block after the gap stays", "a:101 b:102 x:104 y:105 v:7", "v", NumberPlacement{Number: 101}, "v 7>101, a 101>102, b 102>103"},
		{"before a channel", news, "v", NumberPlacement{Before: "b"}, "v 7>102, b 102>103, c 103>104, d 104>105, e 105>106"},
		{"after a channel with room behind it", news, "v", NumberPlacement{After: "e"}, "v 7>106"},
		{"up within its own run", news, "e", NumberPlacement{Before: "b"}, "e 105>102, b 102>103, c 103>104, d 104>105"},
		{"down within its own run, closing the gap", news, "a", NumberPlacement{After: "c"}, "b 102>101, c 103>102, a 101>103"},
		{"down to the end of its run, which grows no longer", news, "a", NumberPlacement{After: "e"}, "b 102>101, c 103>102, d 104>103, e 105>104, a 101>105"},
		{"where it is already", news, "b", NumberPlacement{After: "a"}, ""},
		{"several, in the order asked for", news, "v,x", NumberPlacement{Before: "c"}, "v 7>103, x 200>104, c 103>105, d 104>106, e 105>107"},
		{"several of its own run", news, "a,b", NumberPlacement{After: "d"}, "c 103>101, d 104>102, a 101>103, b 102>104"},
		{"room is made past a gap too small for it", "a:101 b:103 c:104 v:7 w:8", "v,w", NumberPlacement{Before: "a"}, "v 7>101, w 8>102, a 101>103, b 103>104, c 104>105"},
		{"numbers under one whole number move together", "a:5.1 b:5.2 c:6 v:1", "v", NumberPlacement{Number: 5}, "v 1>5, a 5.1>6.1, b 5.2>6.2, c 6>7"},
		{"two channels with one number stay together", "a:5 b:5 v:1", "v", NumberPlacement{Number: 5}, "v 1>5, a 5>6, b 5>6"},
		{"a channel turned off keeps its number", "a:5 -b:6 c:7 v:1", "v", NumberPlacement{Number: 5}, "v 1>5, a 5>6"},
		{"beside one turned off, which keeps its number", "a:5 -b:6 c:8 v:1", "v", NumberPlacement{Before: "b"}, "v 1>6"},
		{"after one turned off", "a:5 -b:6 c:7 v:1", "v", NumberPlacement{After: "b"}, "v 1>7, c 7>8"},
		{"one with no number yet", "a:5 v:", "v", NumberPlacement{Before: "a"}, "v >5, a 5>6"},
	} {
		plan, err := planNumbers(numberRows(tc.lineup), strings.Split(tc.ids, ","), tc.place)
		var got []string
		for _, c := range plan.Changes {
			got = append(got, fmt.Sprintf("%s %s>%s", c.ID, c.Before, c.After))
			if c.Moved != strings.Contains(","+tc.ids+",", ","+c.ID+",") {
				t.Errorf("%s: %s is moved %v", tc.name, c.ID, c.Moved)
			}
		}
		if err != nil || strings.Join(got, ", ") != tc.want {
			t.Errorf("%s:\n got %s (%v)\nwant %s", tc.name, strings.Join(got, ", "), err, tc.want)
		}
	}
	for name, place := range map[string]NumberPlacement{
		"itself": {Before: "a"}, "a channel with no number": {After: "n"}, "past the last number": {Number: MaxPlacedNumber + 1},
	} {
		var field *FieldError
		if _, err := planNumbers(numberRows("a:1 n:"), []string{"a"}, place); !errors.As(err, &field) || field.Field != fieldPlacement {
			t.Errorf("%s: %v; want the place refused", name, err)
		}
	}
	if _, err := planNumbers(numberRows("a:1"), []string{"a"}, NumberPlacement{Before: "gone"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("before a channel that is gone: %v", err)
	}
}

// TestAPlanSaysWhoStopsFollowingItsSource pins what a refresh goes on
// writing: a live channel given another number than its source's is the
// administrator's from then on, and is the source's again once given back.
func TestAPlanSaysWhoStopsFollowingItsSource(t *testing.T) {
	rows := func(overridden bool, number, mode string) []numberedRow {
		return []numberedRow{{ID: "a", Number: number, SourceNumber: "9", Overridden: overridden, NumberMode: mode, Enabled: true}}
	}
	for _, tc := range []struct {
		name              string
		rows              []numberedRow
		place             NumberPlacement
		after             string
		followed, follows bool
	}{
		{"moved off its source's number", rows(false, "9", "source"), NumberPlacement{Number: 20}, "20", true, false},
		{"moved onto it", rows(true, "20", "source"), NumberPlacement{Number: 9}, "9", false, true},
		{"given back", rows(true, "20", "source"), NumberPlacement{Source: true}, "9", false, true},
		{"given back to a source that numbers its channels", rows(true, "20", "list_order"), NumberPlacement{Source: true}, "", false, true},
		{"onto a number its source gives and is not asked for", rows(false, "", "ignore"), NumberPlacement{Number: 9}, "9", true, false},
		{"in list order, the source's own number is set by hand too", rows(false, "3", "list_order"), NumberPlacement{Number: 9}, "9", true, false},
	} {
		plan, err := planNumbers(tc.rows, []string{"a"}, tc.place)
		if err != nil || len(plan.Changes) != 1 || plan.Changes[0].After != tc.after || plan.Changes[0].Followed != tc.followed || plan.Changes[0].Follows != tc.follows {
			t.Errorf("%s: %+v, %v", tc.name, plan.Changes, err)
		}
	}
	scheduled := []numberedRow{{ID: "a", Number: "4", Scheduled: true, Enabled: true}}
	if plan, err := planNumbers(scheduled, []string{"a"}, NumberPlacement{Source: true}); err != nil || len(plan.Changes) != 0 {
		t.Errorf("a scheduled channel has no source's number: %+v, %v", plan.Changes, err)
	}
}

func numberRows(lineup string) []numberedRow {
	var rows []numberedRow
	for entry := range strings.FieldsSeq(lineup) {
		id, number, _ := strings.Cut(entry, ":")
		on := !strings.HasPrefix(id, "-")
		rows = append(rows, numberedRow{ID: strings.TrimPrefix(id, "-"), Number: number, Enabled: on, Scheduled: true})
	}
	return rows
}
