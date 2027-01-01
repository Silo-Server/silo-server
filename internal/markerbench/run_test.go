package markerbench

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/intromarkers"
	"github.com/Silo-Server/silo-server/internal/mediasample"
	"github.com/Silo-Server/silo-server/internal/models"
)

// pointsPerSecond is how densely Chromaprint samples audio.
const pointsPerSecond = 11025.0 / 1365

func points(seconds int) int { return seconds * 11025 / 1365 }

func randomPoints(rng *rand.Rand, n int) []uint32 {
	points := make([]uint32, n)
	for i := range points {
		points[i] = rng.Uint32()
	}
	return points
}

// writeSeasons writes seasons of six episodes that share 40 seconds of audio
// in the opening, elsewhere in each episode, with a chapter on it.
func writeSeasons(t *testing.T, path string, seasons int) {
	t.Helper()
	var out bytes.Buffer
	for s := range seasons {
		rng := rand.New(rand.NewPCG(uint64(s), 1))
		theme := randomPoints(rng, points(40))
		season := Season{Season: fmt.Sprintf("s%d", s), Series: fmt.Sprintf("r%d", s/2), SeasonNumber: 1, Source: "db"}
		for e := range 6 {
			const duration, window = 2400, 600
			audio := randomPoints(rng, points(window))
			// Random points, unlike real ones, match only at the exact
			// alignment, and alignments are searched on every eighth point.
			at := 200 + 152*e
			copy(audio[at:], theme)
			start := float64(at) / pointsPerSecond
			file := File{
				File: 1 + s*6 + e, Episode: fmt.Sprintf("e%d-%d", s, e), EpisodeNumber: e + 1, Duration: duration,
				AudioLanguage: "eng", CodecVideo: "hevc", CodecAudio: "aac",
				Chapters:   []Chapter{{0, start, "other"}, {start, start + 40, "intro"}, {start + 40, duration, "other"}},
				TruthIntro: &Range{start, start + 40},
			}
			file.Artifacts.Intro = &Artifact{
				Status: "complete", Format: intromarkers.ChromaprintFormat, WindowEnd: window, Duration: duration,
				PointCount: len(audio), Payload: mediasample.EncodeRawFingerprint(audio),
			}
			season.Files = append(season.Files, file)
		}
		line, err := json.Marshal(season)
		if err != nil {
			t.Fatal(err)
		}
		out.Write(append(line, '\n'))
	}
	if err := os.WriteFile(path, out.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Hidden chapters must not reach detection, or the main score measures the
// answers. Its output must not depend on how many seasons run at once.
func TestRunHidesChaptersAndRepeats(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "seasons.jsonl")
	writeSeasons(t, input, 8)
	execute := func(mode Mode, workers int) *Run {
		t.Helper()
		run, err := Execute(RunOptions{Mode: mode, Seasons: []string{input}, Workers: workers})
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	hidden := execute(ModeHidden, 1)
	cases, _ := Cases(hidden, nil)
	if len(cases) != 48 {
		t.Fatalf("%d scored files, want 48", len(cases))
	}
	for _, c := range cases {
		if c.Marker == nil || c.Marker.Algorithm != intromarkers.ChromaprintAlgorithm || !c.Loose || c.Row.Partners != 5 {
			t.Fatalf("file %d: marker %+v with %d partners, want one compared across 5 near %v", c.Row.File, c.Marker, c.Row.Partners, *c.Label.Truth)
		}
	}
	for _, c := range casesOf(execute(ModeReplay, 4)) {
		if c.Marker == nil || c.Marker.Algorithm != intromarkers.ChapterAlgorithm || math.Abs(c.Marker.Start-c.Label.Truth[0]) > 1e-9 {
			t.Fatalf("file %d: replay marker %+v, want its chapter", c.Row.File, c.Marker)
		}
	}

	for name, run := range map[string]*Run{"one": hidden, "eight": execute(ModeHidden, 8)} {
		if err := run.Write(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{markersFile, rowsFile, infoFile} {
		one, oneErr := os.ReadFile(filepath.Join(dir, "one", name))
		eight, eightErr := os.ReadFile(filepath.Join(dir, "eight", name))
		if oneErr != nil || eightErr != nil || !bytes.Equal(one, eight) {
			t.Fatalf("%s differs between 1 and 8 workers (%v, %v)", name, oneErr, eightErr)
		}
	}
}

func casesOf(run *Run) []Case {
	cases, _ := Cases(run, nil)
	return cases
}

// The export carries a class instead of each title. The titles chosen for the
// classes must lead the production rules to what the real ones gave.
func TestCanonicalChaptersReadLikeTheRealTitles(t *testing.T) {
	real := func(titles ...string) []models.MediaChapter {
		chapters := make([]models.MediaChapter, len(titles))
		for i, title := range titles {
			// The third chapter is long, as a final scene is.
			start, end := float64(60*i), float64(60*(i+1))
			if i > 2 {
				start, end = start+300, end+300
			} else if i == 2 {
				end += 300
			}
			chapters[i] = models.MediaChapter{Title: title, StartSeconds: start, EndSeconds: end}
		}
		return chapters
	}
	tests := []struct {
		name    string
		titles  []string
		classes []string
		opening bool
	}{
		{"cold open before a named opening", []string{"Intro", "Part A", "Part B", "OP", "Part C"}, []string{"intro", "other", "other", "intro", "other"}, true},
		{"cold open alone in such a season", []string{"Intro", "Part A", "Part B"}, []string{"intro", "other", "other"}, true},
		{"adjacent intros", []string{"Intro", "Opening Credits", "Part A"}, []string{"intro", "intro", "other"}, false},
		{"a final scene titled Ending", []string{"Part A", "Part B", "Ending"}, []string{"other", "other", "credits"}, false},
		{"credits after it", []string{"Part A", "Part B", "Part C", "Credits"}, []string{"other", "other", "other", "credits"}, false},
		{"recap", []string{"Recap", "Intro", "Part A"}, []string{"other", "intro", "other"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chapters := real(tt.titles...)
			file := File{Duration: chapters[len(chapters)-1].EndSeconds}
			for i, chapter := range chapters {
				file.Chapters = append(file.Chapters, Chapter{chapter.StartSeconds, chapter.EndSeconds, tt.classes[i]})
			}
			if intro, ok := intromarkers.DetectChapterIntro(chapters, tt.opening); ok {
				file.TruthIntro = &Range{intro.Start, intro.End}
			}
			if credits, ok := intromarkers.DetectChapterCredits(chapters, file.Duration, false); ok {
				file.TruthCredits = &Range{credits.Start, credits.End}
			}
			if tt.titles[0] == "Recap" {
				file.RecapPrefix = 60
			}
			season := Season{OpeningNamed: tt.opening, Files: []File{file}}
			if tt.opening && file.TruthIntro == nil {
				// The opening song is another episode's, next to an Intro, where
				// it gives that episode no intro either.
				season.Files = append(season.Files, File{File: 1, Episode: "e2", Duration: file.Duration, Chapters: []Chapter{
					{0, 60, "intro"}, {60, 120, "intro"}, {120, file.Duration, "other"},
				}})
			}
			if n := season.misread(season.replayFiles(ModeReplay), false); n != 0 {
				t.Fatalf("%v: %d files misread from %v, want intro %v and credits %v", tt.titles, n, season.canonicalChapters(), file.TruthIntro, file.TruthCredits)
			}
		})
	}
}

// A comparison between runs over different evidence credits the detector with
// what the evidence did. The scored file is the same in every run here: only a
// partner's fingerprint, which nobody scores, is missing from one.
func TestCompareRefusesRunsThatDifferInMoreThanTheDetector(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "seasons.jsonl")
	writeSeasons(t, input, 2)
	raw, err := os.ReadFile(input)
	if err != nil {
		t.Fatal(err)
	}
	write := func(name string, edit func(*Season)) string {
		t.Helper()
		var out bytes.Buffer
		for line := range bytes.Lines(raw) {
			var season Season
			if err := json.Unmarshal(line, &season); err != nil {
				t.Fatal(err)
			}
			for i := range season.Files[1:] {
				season.Files[i+1].TruthIntro = nil
			}
			edit(&season)
			edited, err := json.Marshal(season)
			if err != nil {
				t.Fatal(err)
			}
			out.Write(append(edited, '\n'))
		}
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, out.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	execute := func(mode Mode, path string) *Run {
		t.Helper()
		run, err := Execute(RunOptions{Mode: mode, Seasons: []string{path}, Workers: 2})
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	full := write("full", func(*Season) {})
	base := execute(ModeHidden, full)
	undated := *base
	undated.Info.Input = ""
	relabeled := casesOf(base)
	relabeled[0].Label.Bounded = !relabeled[0].Label.Bounded
	tests := []struct {
		name  string
		other *Run
		cases []Case
		want  string
	}{
		{"the same input", execute(ModeHidden, full), nil, ""},
		{"an unscored partner without its fingerprint", execute(ModeHidden, write("stripped", func(s *Season) { s.Files[2].Artifacts.Intro = nil })), nil, "different input"},
		{"another mode", execute(ModeReplay, full), nil, "different modes"},
		{"other labels", base, relabeled, "labels differ"},
		{"a run from before digests", &undated, nil, "run it again"},
	}
	for _, tt := range tests {
		cases := tt.cases
		if cases == nil {
			cases = casesOf(tt.other)
		}
		_, _, err := Compare(base, tt.other, casesOf(base), cases)
		if (err == nil) != (tt.want == "") || (err != nil && !strings.Contains(err.Error(), tt.want)) {
			t.Errorf("%s: error %v, want %q", tt.name, err, tt.want)
		}
	}
}

// A run that fails to replace an older one in the same directory must not leave
// a mix of the two that reads as a run.
func TestFailedWriteLeavesNoRun(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "seasons.jsonl")
	writeSeasons(t, input, 2)
	out := filepath.Join(dir, "run")
	write := func(mode Mode) error {
		run, err := Execute(RunOptions{Mode: mode, Seasons: []string{input}, Workers: 1})
		if err != nil {
			t.Fatal(err)
		}
		return run.Write(out)
	}
	if err := write(ModeHidden); err != nil {
		t.Fatal(err)
	}
	// A directory in its place makes the markers unwritable, for root too.
	markers := filepath.Join(out, markersFile)
	if err := errors.Join(os.Remove(markers), os.Mkdir(markers, 0o700)); err != nil {
		t.Fatal(err)
	}
	if err := write(ModeReplay); err == nil {
		t.Fatal("writing over an unwritable file succeeded")
	}
	if _, err := os.Stat(filepath.Join(out, infoFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s is still there (%v), so the directory reads as a run", infoFile, err)
	}
	if err := os.Remove(markers); err != nil {
		t.Fatal(err)
	}
	if err := write(ModeReplay); err != nil {
		t.Fatal(err)
	}
	if run, err := Load(out, nil); err != nil || run.Info.Mode != ModeReplay {
		t.Fatalf("the directory cannot be used again: %v", err)
	}
}

// Exports are made by hand. Files without an episode ID all count as one
// episode, which leaves nothing to compare and scores as a detector that finds
// nothing. A fidelity check that compared no marker looks like one that passed.
func TestIncompleteExportsAreRefused(t *testing.T) {
	input := filepath.Join(t.TempDir(), "seasons.jsonl")
	writeSeasons(t, input, 1)
	run, err := Execute(RunOptions{Mode: ModeReplay, Seasons: []string{input}, Workers: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteFidelity(io.Discard, run); err == nil {
		t.Error("fidelity passed without a stored marker to compare")
	}
	raw, err := os.ReadFile(input)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"episode", "duration"} {
		without := bytes.ReplaceAll(raw, []byte(`"`+field+`":`), []byte(`"not_`+field+`":`))
		if err := os.WriteFile(input, without, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Execute(RunOptions{Mode: ModeHidden, Seasons: []string{input}, Workers: 1}); err == nil {
			t.Errorf("a season whose files have no %s was replayed", field)
		}
	}
}
