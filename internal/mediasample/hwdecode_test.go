package mediasample

import (
	"strings"
	"testing"
)

// creditsTailRequest is the episode credits tail pass: audio and keyframe
// statistics of one window.
func creditsTailRequest() Request {
	return Request{
		Input:    "/media/show/episode.mkv",
		Window:   &Window{StartSeconds: 2250, DurationSeconds: 450, KeyframesOnly: true},
		Audio:    &AudioOutput{Fingerprint: true, Silence: &SilenceParams{NoiseDB: -50, MinSeconds: 0.5}},
		Stats:    validStats(),
		Threads:  1,
		Attempts: []Attempt{{Hardware: true}, {}},
	}
}

// TestKeyframeReadsLiftErrorLimitOnlyInSoftware covers the keyframes-only
// reads that lift ffmpeg's decode error limit (issue 5558): software
// attempts lift it, and hardware attempts keep it, so a GPU that fails frame
// after frame still fails over to software.
func TestKeyframeReadsLiftErrorLimitOnlyInSoftware(t *testing.T) {
	samples := Request{Input: "/media/movie.mkv", Samples: &Samples{Seconds: []float64{10, 20}}, Stats: validStats(), Threads: 1}
	reads := map[string]func(Attempt) ([]string, error){
		"window": func(attempt Attempt) ([]string, error) {
			args, _, err := buildArgs(creditsTailRequest(), attempt, hardwareDecode{Accel: "videotoolbox"}, 0)
			return args, err
		},
		"samples": func(attempt Attempt) ([]string, error) {
			args, _, err := buildArgs(samples, attempt, hardwareDecode{Accel: "videotoolbox"}, 0)
			return args, err
		},
		"sheets list": func(attempt Attempt) ([]string, error) {
			req := Request{Input: "/media/movie.mkv", Samples: &Samples{Seconds: []float64{10}}, Sheets: &SheetsOutput{}}
			args, _, err := buildSheetsArgs(req, attempt, hardwareDecode{Accel: "videotoolbox"}, []listEntry{{sample: 10, inpoint: 10}}, "null", "", sampledSheetsList)
			return args, err
		},
		"sheets window": func(attempt Attempt) ([]string, error) {
			req := Request{Input: "/media/movie.mkv", Window: &Window{StartSeconds: 10, DurationSeconds: 30, KeyframesOnly: true}, Sheets: &SheetsOutput{}}
			args, _, err := buildSheetsArgs(req, attempt, hardwareDecode{Accel: "videotoolbox"}, nil, "null", "", sheetsList{})
			return args, err
		},
	}
	for name, read := range reads {
		for _, hardware := range []bool{false, true} {
			args, err := read(Attempt{Hardware: hardware})
			if err != nil {
				t.Fatalf("%s, hardware %v: %v", name, hardware, err)
			}
			joined := strings.Join(args, " ")
			if lifted := strings.Contains(joined, "-max_error_rate 1"); lifted == hardware || !strings.Contains(joined, skipFrameOption) {
				t.Errorf("%s, hardware %v: args %q", name, hardware, joined)
			}
		}
	}
}
