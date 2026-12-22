package subtitles

import (
	"bytes"
	"errors"
	"testing"
	"time"
)

func TestTimingApplyScalesBeforeOffset(t *testing.T) {
	cases := []struct {
		name   string
		timing Timing
		in     time.Duration
		want   time.Duration
	}{
		{"zero scale is identity", Timing{}, 1500 * time.Millisecond, 1500 * time.Millisecond},
		{"offset only", Timing{OffsetMS: -250}, time.Second, 750 * time.Millisecond},
		{"scale then offset", Timing{Scale: 2, OffsetMS: 100}, time.Second, 2100 * time.Millisecond},
		{"negative result", Timing{OffsetMS: -2000}, time.Second, -time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.timing.Apply(tc.in); got != tc.want {
				t.Fatalf("Apply(%v)=%v want %v", tc.in, got, tc.want)
			}
		})
	}
	if !(Timing{}).IsIdentity() || !(Timing{Scale: 1}).IsIdentity() || (Timing{OffsetMS: 1}).IsIdentity() || (Timing{Scale: 1.001}).IsIdentity() {
		t.Fatal("IsIdentity misreports")
	}
	if (Timing{}).Normalized().Scale != 1 {
		t.Fatal("Normalized did not default scale")
	}
}

func TestRetimeRejectsUnsupportedFormatAndScale(t *testing.T) {
	if SupportsRetime(FormatSUB) || !SupportsRetime(FormatASS) {
		t.Fatal("SupportsRetime misreports")
	}
	if _, err := Retime(FormatSUB, []byte("{1}{2}hi"), Timing{OffsetMS: 1}); !errors.Is(err, ErrRetimeUnsupported) {
		t.Fatalf("err=%v", err)
	}
	if _, err := Retime(FormatSRT, nil, Timing{Scale: -1}); err == nil {
		t.Fatal("negative scale accepted")
	}
}

func TestRetimeASSScalesOverrideTimes(t *testing.T) {
	in := "[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n" +
		assDisplayedEventKey + ` 0,0:00:10.00,0:00:12.00,Default,,0,0,0,,{\k20\kf40}La{\K100}la, {\t(0,1000,\fscx120)\move(1,2,3,4,500,1500)\fad(200,300)}hi` + "\n" +
		assDisplayedEventKey + ` 0,0:00:20.00,0:00:21.00,Default,,0,0,0,,{\fade(255,0,255,0,100,900,1000)\t(\frz10)}no ms in \t here` + "\n"
	got, err := Retime(FormatASS, []byte(in), Timing{Scale: 2})
	if err != nil {
		t.Fatal(err)
	}
	want := "[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n" +
		assDisplayedEventKey + ` 0,0:00:20.00,0:00:24.00,Default,,0,0,0,,{\k40\kf80}La{\K200}la, {\t(0,2000,\fscx120)\move(1,2,3,4,1000,3000)\fad(400,600)}hi` + "\n" +
		assDisplayedEventKey + ` 0,0:00:40.00,0:00:42.00,Default,,0,0,0,,{\fade(255,0,255,0,200,1800,2000)\t(\frz10)}no ms in \t here` + "\n"
	if string(got) != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	// An offset alone leaves relative times untouched.
	shifted, _ := Retime(FormatASS, []byte(in), Timing{OffsetMS: 1000})
	if !bytes.Contains(shifted, []byte(`{\k20\kf40}`)) {
		t.Fatalf("offset changed override times: %s", shifted)
	}
}
