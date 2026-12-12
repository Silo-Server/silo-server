package subtitles

import (
	"reflect"
	"testing"
	"time"
)

func TestSRTBlankSeparatorWithSpaces(t *testing.T) {
	want := []SubtitleCue{
		{Start: time.Second, End: 2 * time.Second, Lines: []string{"first"}},
		{Start: 3 * time.Second, End: 4 * time.Second, Lines: []string{"second"}},
	}
	for _, tc := range []struct {
		name      string
		separator string
	}{
		{"spaces", "\n \n"},
		{"tab", "\n\t\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srt := "1\n00:00:01,000 --> 00:00:02,000\nfirst" + tc.separator +
				"2\n00:00:03,000 --> 00:00:04,000\nsecond\n"
			got, err := ParseCues([]byte(srt))
			if err != nil {
				t.Fatalf("ParseCues: %v", err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("ParseCues = %+v, want %+v", got, want)
			}
		})
	}
}
