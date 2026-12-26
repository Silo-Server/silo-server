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

func TestCleanCueText(t *testing.T) {
	for _, tc := range []struct {
		name, in, want string
	}{
		{"plain text stays", "Hello there", "Hello there"},
		{"html italics", "<i>Hello</i>", "Hello"},
		{"nested html", "<b><i>x</i></b>", "x"},
		{"html attributes", `<font color="#ff0000">Red</font>`, "Red"},
		{"webvtt class", "<c.yellow>Hello</c>", "Hello"},
		{"webvtt timestamp", "Hello <00:01.000>there", "Hello there"},
		{"webvtt timestamp with hours", "Hello <01:02:03.456>there", "Hello there"},
		{"ass override at the start", `{\an8}Top line`, "Top line"},
		{"ass override inside", `{\i1}Italic{\i0} text`, "Italic text"},
		{"ass hard break", `First\NSecond`, "First Second"},
		{"ass soft break", `First\nSecond`, "First Second"},
		{"ampersand entity", "Tom &amp; Jerry", "Tom & Jerry"},
		{"entities unescape after tags go", "a &lt;b&gt; c", "a <b> c"},
		{"entities unescape once", "&amp;lt;", "&lt;"},
		{"non-breaking space", "non&nbsp;breaking", "non breaking"},
		{"bare angle brackets are text", "2 < 3 and 5 > 4", "2 < 3 and 5 > 4"},
		{"trimmed", "  padded  ", "padded"},
		{"only an override leaves nothing", `{\an8}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := CleanCueText(tc.in); got != tc.want {
				t.Errorf("CleanCueText(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
