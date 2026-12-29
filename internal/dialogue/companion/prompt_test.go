package companion

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/dialogue"
	"github.com/Silo-Server/silo-server/internal/models"
)

// soFarCase is a generated file and pause for the "So far" builder: cues
// that overlap, nest and repeat, and recap and preview occurrences among them.
type soFarCase struct {
	file *models.MediaFile
	cues []dialogue.Cue
	at   time.Duration
	// cuts are the recap and preview occurrences, spelled here and not read
	// back from the plan.
	cuts []Span
}

func newSoFarCase(r *rand.Rand) soFarCase {
	duration := 600 + r.IntN(3000)
	c := soFarCase{file: &models.MediaFile{ID: 7, Duration: duration}}
	for i, kind := range []string{models.MarkerSegmentRecap, models.MarkerSegmentPreview, models.MarkerSegmentIntro, models.MarkerSegmentRecap} {
		start := float64(r.IntN(duration))
		end := start + float64(5+r.IntN(120))
		c.file.MarkerSegments = append(c.file.MarkerSegments, models.MarkerSegment{Kind: kind, StartSeconds: start, EndSeconds: end})
		if i != 2 {
			c.cuts = append(c.cuts, Span{Start: seconds(start), End: seconds(end)})
		}
	}
	vocabulary := []string{"Hello.", "Where is it?", "  Run!  ", "", "   ", "We have to go.", "No.", "[door slams]"}
	var start time.Duration
	last := ""
	for len(c.cues) < 250 {
		start += time.Duration(r.IntN(6000)) * time.Millisecond
		length := time.Duration(500+r.IntN(8000)) * time.Millisecond
		if r.IntN(12) == 0 {
			length = time.Duration(30+r.IntN(90)) * time.Second // a long line that others nest in
		}
		text := vocabulary[r.IntN(len(vocabulary))]
		if r.IntN(3) == 0 {
			text = last
		}
		last = text
		c.cues = append(c.cues, dialogue.Cue{Start: start, End: start + length, Text: text})
	}
	c.at = time.Duration(r.IntN(duration+90)) * time.Second
	return c
}

func (c soFarCase) plan(t *testing.T) RecapPlan {
	t.Helper()
	plan, err := BuildPlan(PlanInput{
		Kind:      KindSoFar,
		Playing:   catalog.DialogueFile{File: c.file, EpisodeID: "e1", Season: 1, Episode: 1},
		At:        c.at,
		Languages: map[int][]string{c.file.ID: {"en"}},
	})
	if err != nil {
		t.Fatalf("BuildPlan: %v", err)
	}
	return plan
}

// offered builds the real prompt and returns the cue indexes it offers.
func (c soFarCase) offered(t *testing.T) (RecapPlan, []int) {
	t.Helper()
	plan := c.plan(t)
	prompt, err := SoFarPrompt(plan, c.cues)
	if errors.Is(err, ErrNoLines) {
		return plan, nil
	}
	if err != nil {
		t.Fatalf("SoFarPrompt: %v", err)
	}
	var idx []int
	for i := range prompt.lines {
		idx = append(idx, i)
	}
	slices.Sort(idx)
	return plan, idx
}

func (c soFarCase) inCut(cue dialogue.Cue) bool {
	return slices.ContainsFunc(c.cuts, func(s Span) bool { return cue.Start < s.End && cue.End > s.Start })
}

// TestSoFarProperty checks the "So far" builder on generated cues: it offers
// nothing said after the rounded pause, nothing from a recap or preview, and
// one line for each run of repeats, the first.
func TestSoFarProperty(t *testing.T) {
	t.Run("every offered line ends by the rounded point", func(t *testing.T) {
		r := rand.New(rand.NewPCG(11, 1))
		for n := range 150 {
			c := newSoFarCase(r)
			plan, idx := c.offered(t)
			for _, i := range idx {
				if c.cues[i].End > plan.Point() {
					t.Fatalf("case %d: line %d ends at %v, after the point %v (pause %v)", n, i, c.cues[i].End, plan.Point(), c.at)
				}
			}
		}
	})

	t.Run("no recap or preview line is offered", func(t *testing.T) {
		r := rand.New(rand.NewPCG(11, 2))
		for n := range 150 {
			c := newSoFarCase(r)
			_, idx := c.offered(t)
			for _, i := range idx {
				if c.inCut(c.cues[i]) {
					t.Fatalf("case %d: line %d (%v-%v) overlaps a recap or preview occurrence", n, i, c.cues[i].Start, c.cues[i].End)
				}
			}
		}
	})

	t.Run("a run of repeats keeps its first line even when lines overlap", func(t *testing.T) {
		r := rand.New(rand.NewPCG(11, 3))
		for n := range 150 {
			c := newSoFarCase(r)
			plan, idx := c.offered(t)
			// The lines said by the point, outside the cuts, with text, in
			// order; each run of equal text is represented by its first.
			var want []int
			prev := ""
			for i, cue := range c.cues {
				text := strings.Join(strings.Fields(cue.Text), " ")
				if cue.End > plan.Point() || c.inCut(cue) || text == "" {
					continue
				}
				if len(want) == 0 || text != prev {
					want = append(want, i)
				}
				prev = text
			}
			if !slices.Equal(idx, want) {
				t.Fatalf("case %d: offered lines %v, want %v", n, idx, want)
			}
		}
	})

	t.Run("the point rounds down to 30 seconds and stays inside the file", func(t *testing.T) {
		r := rand.New(rand.NewPCG(11, 4))
		for n := range 150 {
			c := newSoFarCase(r)
			point := c.plan(t).Point()
			limit := (time.Duration(c.file.Duration) * time.Second).Truncate(30 * time.Second)
			switch {
			case point%(30*time.Second) != 0:
				t.Fatalf("case %d: point %v is not a multiple of 30 s", n, point)
			case point > c.at:
				t.Fatalf("case %d: point %v is after the pause %v", n, point, c.at)
			case point > limit:
				t.Fatalf("case %d: point %v is past the end of the file, %v", n, point, limit)
			case point != min(c.at.Truncate(30*time.Second), limit):
				t.Fatalf("case %d: point %v for a pause at %v in a file of %v", n, point, c.at, limit)
			}
		}
	})
}

// longCues is one second of cue each, every line carrying 90 two-byte
// characters, so a cap counted in bytes would cut twice as much as one counted
// in characters.
func longCues(n int) []dialogue.Cue {
	cues := make([]dialogue.Cue, n)
	for i := range cues {
		cues[i] = dialogue.Cue{
			Start: time.Duration(i) * time.Second, End: time.Duration(i+1) * time.Second,
			Text: fmt.Sprintf("line %04d ", i) + strings.Repeat("é", 90),
		}
	}
	return cues
}

// TestInputCap checks which end of an over-long input each call keeps.
func TestInputCap(t *testing.T) {
	cues := longCues(2000) // about 200,000 characters
	chars := func(p Prompt) int { return utf8.RuneCountInString(p.User) }

	t.Run("a digest keeps its start and its end and cuts the middle", func(t *testing.T) {
		plan, err := BuildPlan(PlanInput{
			Kind:    KindPreviously,
			Playing: catalog.DialogueFile{File: &models.MediaFile{ID: 2, Duration: 3000}, EpisodeID: "e2", Season: 1, Episode: 2},
			Seasons: catalog.RecapSeasons{Current: []catalog.RecapEpisode{
				{ContentID: "e1", Season: 1, Number: 1}, {ContentID: "e2", Season: 1, Number: 2},
			}},
			Files:     []catalog.DialogueFile{{File: &models.MediaFile{ID: 1, Duration: 3000}, EpisodeID: "e1", Season: 1, Episode: 1}},
			Serves:    map[int][]string{1: {"e1"}},
			Languages: map[int][]string{1: {"en"}},
		})
		if err != nil || len(plan.Sources()) != 1 {
			t.Fatalf("BuildPlan = %d sources, %v", len(plan.Sources()), err)
		}
		p, err := DigestPrompt(plan, 1, cues)
		if err != nil {
			t.Fatalf("DigestPrompt: %v", err)
		}
		switch {
		case p.lines[0].text == "" || p.lines[len(cues)-1].text == "":
			t.Fatalf("the cut digest lost its start or its end")
		case len(p.lines) >= len(cues) || !strings.Contains(p.User, cutMiddleNote):
			t.Fatalf("a digest over the cap offers %d of %d lines and %q", len(p.lines), len(cues), cutMiddleNote)
		case chars(p) > digestInputChars+300 || chars(p) < digestInputChars-300:
			t.Fatalf("a cut digest is %d characters, want about %d", chars(p), digestInputChars)
		}
	})

	t.Run("so far keeps its end and cuts the start", func(t *testing.T) {
		file := &models.MediaFile{ID: 3, Duration: 3000}
		plan, err := BuildPlan(PlanInput{
			Kind:      KindSoFar,
			Playing:   catalog.DialogueFile{File: file, EpisodeID: "e1", Season: 1, Episode: 1},
			At:        2000 * time.Second,
			Languages: map[int][]string{file.ID: {"en"}},
		})
		if err != nil {
			t.Fatalf("BuildPlan: %v", err)
		}
		p, err := SoFarPrompt(plan, cues)
		if err != nil {
			t.Fatalf("SoFarPrompt: %v", err)
		}
		last := int(plan.Point()/time.Second) - 1 // the last line that ends by the point
		switch {
		case p.lines[last].text == "":
			t.Fatalf("the cut input lost the line nearest the pause")
		case p.lines[0].text != "" || !strings.Contains(p.User, cutStartNote):
			t.Fatalf("a so far input over the cap keeps its first line, or does not say its start is cut")
		case chars(p) > soFarInputChars+300 || chars(p) < soFarInputChars-300:
			t.Fatalf("a cut input is %d characters, want about %d", chars(p), soFarInputChars)
		}
	})
}

// TestSynopsesReachOnlyTheEarlierEpisodesPrompts: a digest and the combining
// call read the synopses of the episodes they cover as background. "So far"
// reads none, since the playing episode's can give away what comes next.
func TestSynopsesReachOnlyTheEarlierEpisodesPrompts(t *testing.T) {
	digest, _, combine := fixturePrompts(t)
	if !strings.Contains(digest.User, "Synopsis 2.") || strings.Contains(digest.User, "Synopsis 1.") {
		t.Errorf("the digest of episode 2 does not read its own synopsis alone:\n%s", digest.User)
	}
	for _, want := range []string{"S01E01 description: Synopsis 1.", "S01E02 description: Synopsis 2.", "[S01E03:syn] synopsis: Synopsis 3."} {
		if !strings.Contains(combine.User, want) {
			t.Errorf("the combining prompt lacks %q:\n%s", want, combine.User)
		}
	}

	shared, err := BuildPlan(twoEpisodeInput())
	if err != nil {
		t.Fatalf("BuildPlan: %v", err)
	}
	if digest, err = DigestPrompt(shared, 12, fixtureCues(10)); err != nil {
		t.Fatalf("DigestPrompt: %v", err)
	}
	if combine, err = CombinePrompt(shared, map[int][]DigestEvent{12: {{Line: 1, Text: "An event."}}}); err != nil {
		t.Fatalf("CombinePrompt: %v", err)
	}
	if !strings.Contains(digest.User, "S01E02: Synopsis 2. S01E03: Synopsis 3.") {
		t.Errorf("the digest of a file of two episodes does not read both synopses:\n%s", digest.User)
	}
	if !strings.Contains(combine.User, "S01E02 description: Synopsis 2.\nS01E03 description: Synopsis 3.") {
		t.Errorf("the combining prompt does not read both synopses of a file of two episodes:\n%s", combine.User)
	}

	in := fixtureInput()
	in.Kind, in.At = KindSoFar, 10*time.Minute
	plan, err := BuildPlan(in)
	if err != nil {
		t.Fatalf("BuildPlan: %v", err)
	}
	soFar, err := SoFarPrompt(plan, fixtureCues(10))
	if err != nil {
		t.Fatalf("SoFarPrompt: %v", err)
	}
	if strings.Contains(soFar.User, "Synopsis") {
		t.Errorf("a so far prompt holds a synopsis:\n%s", soFar.User)
	}
}
