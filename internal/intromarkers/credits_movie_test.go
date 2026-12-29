package intromarkers

import (
	"errors"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/mediasample"
)

// movieKeyframes is a movie tail sampled every three seconds: story, then
// text on black from creditsAt to the end, with a black keyframe just
// before the first text.
func movieKeyframes(duration, creditsAt float64) []creditsKeyframe {
	window := movieTailWindow(Candidate{DurationSeconds: duration})
	var keyframes []creditsKeyframe
	for _, at := range movieTailSamples(window) {
		class := keyframeContent
		switch {
		case at >= creditsAt:
			class = keyframeLettered
		case at >= creditsAt-3:
			class = keyframeBlack
		}
		keyframes = append(keyframes, creditsKeyframe{Seconds: at, Class: class})
	}
	return keyframes
}

func TestPlaceMovieCredits(t *testing.T) {
	const duration = 7200.0
	candidate := Candidate{FileID: 1, DurationSeconds: duration}
	// Credits text from 6603 s; the black keyframe at 6600 s moves the start
	// there, and the last story keyframe is at 6597 s.
	keyframes := movieKeyframes(duration, 6603)
	var asked []fingerprintWindow
	silencesOf := func(silences ...mediasample.Interval) func(fingerprintWindow) ([]mediasample.Interval, error) {
		return func(window fingerprintWindow) ([]mediasample.Interval, error) {
			asked = append(asked, window)
			return silences, nil
		}
	}
	tests := []struct {
		name      string
		silences  func(fingerprintWindow) ([]mediasample.Interval, error)
		wantStart float64
		wantErr   bool
	}{
		{name: "no audio", wantStart: 6600},
		{name: "no silence", silences: silencesOf(), wantStart: 6600},
		{name: "silence between the story and the credits", silences: silencesOf(mediasample.Interval{Start: 6597.5, End: 6599}), wantStart: 6599},
		{name: "silence reaching into the story", silences: silencesOf(mediasample.Interval{Start: 6596, End: 6599}), wantStart: 6600},
		// The audio read starts at 6590 s; a silence starting there may
		// have started earlier, inside the story.
		{name: "silence cut by the start of the read", silences: silencesOf(mediasample.Interval{Start: 6590.01, End: 6599}), wantStart: 6600},
		{name: "silence detection failed", silences: func(fingerprintWindow) ([]mediasample.Interval, error) {
			return nil, errors.New("ffmpeg failed")
		}, wantStart: 6600, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			asked = nil
			segment, ok, err := placeMovieCredits(candidate, keyframes, tt.silences)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, want error %t", err, tt.wantErr)
			}
			if !ok || segment.Start != tt.wantStart || segment.End != duration ||
				segment.Algorithm != CreditsVideoAlgorithm || segment.Confidence != creditsVideoLetteredConfidence {
				t.Fatalf("segment %+v, %t; want video credits from %.0f s to the end", segment, ok, tt.wantStart)
			}
			if tt.silences != nil && tt.name != "silence detection failed" &&
				(len(asked) != 1 || asked[0] != (fingerprintWindow{Start: 6590, End: 6602})) {
				t.Fatalf("silence windows %+v, want one around the video start", asked)
			}
		})
	}
}

// ffmpeg's HEVC decoder hands out the keyframes of a keyframes-only read in an
// order that is not their time order. Walked as they came, they split one roll
// into runs and placed the credits at a later part of it.
func TestClassifyKeyframesPutsThemInTimeOrder(t *testing.T) {
	frame := func(at float64, brightest float32) mediasample.FrameStats {
		return mediasample.FrameStats{Seconds: at, PBlack: []uint8{95, 95, 95}, YLow: 16, YHigh: 16, YMax: brightest}
	}
	frames := []mediasample.FrameStats{frame(9, 235), frame(0, 16), frame(6, 16), frame(3, 235)}
	want := []creditsKeyframe{{0, keyframeBlack}, {3, keyframeLettered}, {6, keyframeBlack}, {9, keyframeLettered}}
	if got := classifyKeyframes(frames, false); !slices.Equal(got, want) {
		t.Fatalf("keyframes %+v, want %+v", got, want)
	}
}
