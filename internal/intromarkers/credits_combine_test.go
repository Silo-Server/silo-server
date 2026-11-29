package intromarkers

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/mediasample"
)

var fixtureClasses = map[byte]keyframeClass{'c': keyframeContent, 'b': keyframeBlack, 'L': keyframeLettered, 'C': keyframeCard, 'm': keyframeMostlyBlack}

// parseKeyframes reads space-separated "<seconds><class>" tokens such as
// "2599.472L".
func parseKeyframes(spec string) ([]creditsKeyframe, error) {
	var out []creditsKeyframe
	for _, token := range strings.Fields(spec) {
		class, ok := fixtureClasses[token[len(token)-1]]
		if !ok {
			return nil, fmt.Errorf("keyframe %q has no class", token)
		}
		seconds, err := strconv.ParseFloat(token[:len(token)-1], 64)
		if err != nil {
			return nil, fmt.Errorf("keyframe %q: %w", token, err)
		}
		out = append(out, creditsKeyframe{Seconds: seconds, Class: class})
	}
	return out, nil
}

// creditsCase is one validated file from testdata/credits_cases.txt.
type creditsCase struct {
	name      string
	movie     bool
	candidate Candidate
	window    float64
	evidence  creditsEvidence
	want      *Segment
}

func TestClassifyElevatedMonochromeSlate(t *testing.T) {
	slate := stats(0, 95, 95, [5]float32{12, 21, 23, 21, 210}, [4]float32{0, 0.1, 0, 1})
	noisyDark := stats(0, 90, 92, [5]float32{14, 21, 25, 32, 210}, [4]float32{0, 1.0, 2, 12})
	if got := classifyKeyframe(slate, 16, true); got != keyframeLettered {
		t.Fatalf("elevated monochrome slate = %v, want keyframeLettered", got)
	}
	if got := classifyKeyframe(noisyDark, 16, true); got != keyframeContent {
		t.Fatalf("noisy dark scene = %v, want keyframeContent", got)
	}
}

func TestBuildRunsTrimsShortLeadingPrefixBeforeStory(t *testing.T) {
	// Stray early text at 2548 s followed by >= 8 s of story must not pull the
	// credits start early from 2568 s.
	kfs := keyframes(t, "2546c 2548L 2550c 2552c 2554c 2556c 2558c 2560c 2562m 2564m 2566b 2568L 2572L 2576L 2580L 2584L 2588L 2592L")
	runs := buildRuns(kfs, true)
	if len(runs) != 1 || runs[0].Start != 2568 || runs[0].End != 2592 {
		t.Fatalf("runs = %+v, want single run 2568..2592", runs)
	}
}

func TestClusterRunsBridgesStrongRollAcrossMidCreditsBreak(t *testing.T) {
	// Strong 100 s lettered roll followed by a 32 s break and a 28 s tail roll.
	runs := []creditsRun{
		{Start: 1700, End: 1800, First: 0, Last: 30, Text: 30, Lettered: 30},
		{Start: 1832, End: 1860, First: 40, Last: 50, Text: 10, Lettered: 10},
	}
	clusters := clusterRuns(runs, true)
	if len(clusters) != 1 || clusters[0].Start != 1700 || clusters[0].End != 1860 {
		t.Fatalf("clusters = %+v, want single bridged cluster 1700..1860", clusters)
	}
}

func TestCombineCreditsPostCreditsAndStoryRefinement(t *testing.T) {
	limits := creditsLimitsFor(false)
	t.Run("ends before trailing post-credits story with trailing black", func(t *testing.T) {
		kfs := keyframes(t, "2740c 2743L 2746L 2749L 2752L 2755L 2758L 2761L 2764L 2765c 2767c 2769c 2773c 2774b")
		cand := Candidate{DurationSeconds: 2775}
		ev := creditsEvidence{
			Audio:     &creditsAudio{Start: 2741, End: 2775, Confirmations: 5, Confidence: 0.90},
			Keyframes: kfs,
		}
		got, ok := combineCredits(cand, ev, limits)
		if !ok || math.Abs(got.Start-2743) > 0.1 || math.Abs(got.End-2765) > 0.1 || got.Algorithm != CreditsAudioVideoAlgorithm {
			t.Fatalf("got %+v (ok=%v), want 2743..2765 %s", got, ok, CreditsAudioVideoAlgorithm)
		}
	})

	t.Run("trims EOF audio match at interior silence before preview", func(t *testing.T) {
		kfs := keyframes(t, "1320c 1350c 1412c 1416c 1418c 1420c")
		cand := Candidate{DurationSeconds: 1422}
		ev := creditsEvidence{
			Audio:     &creditsAudio{Start: 1325, End: 1422, Confirmations: 6, Confidence: 0.90},
			Keyframes: kfs,
			Silences:  []mediasample.Interval{{Start: 1414.1, End: 1415.6}},
		}
		got, ok := combineCredits(cand, ev, limits)
		if !ok || math.Abs(got.End-1414.1) > 0.1 {
			t.Fatalf("got %+v (ok=%v), want end trimmed at 1414.1", got, ok)
		}
	})

	t.Run("keeps long season-consistent audio before a preview", func(t *testing.T) {
		cand := Candidate{DurationSeconds: 1300}
		ev := creditsEvidence{
			Audio: &creditsAudio{Start: 1200, End: 1265, Confirmations: 6, Confidence: 0.90},
		}
		got, ok := combineCredits(cand, ev, limits)
		if !ok || got.Start != 1200 || got.End != 1265 {
			t.Fatalf("got %+v (ok=%v), want 1200..1265", got, ok)
		}
	})

	t.Run("keeps strong lettered video roll before long post-credits segment", func(t *testing.T) {
		kfs := keyframes(t, "4028c 4031L 4038L 4045L 4052L 4059L 4066L 4073L 4080L 4087L 4094L 4101L 4108c")
		cand := Candidate{DurationSeconds: 4308}
		got, ok := combineCredits(cand, creditsEvidence{Keyframes: kfs}, limits)
		if !ok || got.Start != 4031 || got.End != 4101 || got.Algorithm != CreditsVideoAlgorithm {
			t.Fatalf("got %+v (ok=%v), want 4031..4101 %s", got, ok, CreditsVideoAlgorithm)
		}
	})

	t.Run("refines audio start across long story with isolated fade", func(t *testing.T) {
		// 12 story keyframes + 1 isolated black frame before the credits run.
		kfs := keyframes(t, "4800c 4820c 4840c 4860c 4880c 4900c 4920c 4940c 4960b 4980c 5000c 5020c 5040c 5100b 5104L 5109L 5114L 5119L 5124L 5129L")
		cand := Candidate{DurationSeconds: 5142}
		ev := creditsEvidence{
			Audio:     &creditsAudio{Start: 4795, End: 5142, Confirmations: 2, Confidence: 0.65},
			Keyframes: kfs,
		}
		got, ok := combineCredits(cand, ev, limits)
		if !ok || got.Start != 5100 || got.End != 5142 {
			t.Fatalf("got %+v (ok=%v), want 5100..5142", got, ok)
		}
	})

	t.Run("does not discard credits theme for trailing silent text scroll", func(t *testing.T) {
		// Illustrated credits with shared audio 702..799 (music 702..772,
		// silence 772.5..799) and a silent white-on-black scroll 778..798.
		kfs := keyframes(t, "700c 702c 710c 720c 730c 740c 750c 760c 770c 778L 782L 786L 790L 794L 798L")
		cand := Candidate{DurationSeconds: 799}
		ev := creditsEvidence{
			Audio:     &creditsAudio{Start: 702, End: 799, Confirmations: 5, Confidence: 0.90},
			Keyframes: kfs,
			Silences:  []mediasample.Interval{{Start: 772.5, End: 799}},
		}
		got, ok := combineCredits(cand, ev, limits)
		if !ok || got.Start != 702 || got.End != 799 || got.Algorithm != CreditsAudioAlgorithm {
			t.Fatalf("got %+v (ok=%v), want 702..799 %s", got, ok, CreditsAudioAlgorithm)
		}
	})
}

func TestCreditsAudioIgnoresSilentTail(t *testing.T) {
	// Three episodes share a 50 s credits song followed by a 90 s silent tail
	// (identical zero Chromaprint points). Shift selection must align the song
	// rather than being crowded out by the silent tail.
	hop := exactChromaprintHopSeconds
	songLen := int(math.Round(50.0 / hop))
	silentLen := int(math.Round(90.0 / hop))
	mkEp := func(id int, prefixPts int) fingerprintInput {
		pts := make([]uint32, 0, prefixPts+songLen+silentLen)
		for i := range prefixPts {
			pts = append(pts, uint32(id*1000003+i*2654435761))
		}
		for i := range songLen {
			pts = append(pts, 0x12345678^uint32(i*7919))
		}
		for range silentLen {
			pts = append(pts, 0)
		}
		winStart := 1000.0
		songEnd := winStart + float64(prefixPts+songLen)*hop
		dur := winStart + float64(len(pts))*hop
		return fingerprintInput{
			Candidate: Candidate{
				FileID:          id,
				EpisodeID:       fmt.Sprintf("ep-%d", id),
				SeasonNumber:    1,
				EpisodeNumber:   id,
				DurationSeconds: dur,
			},
			Points:      pts,
			WindowStart: winStart,
			Silences:    []mediasample.Interval{{Start: songEnd, End: dur}},
		}
	}
	// Offsets are multiples of the coarse shift step (8 points) because these
	// synthetic points have no Chromaprint window overlap.
	inputs := []fingerprintInput{mkEp(1, 240), mkEp(2, 480), mkEp(3, 720)}
	matches := matchSeason(inputs, creditsProfile())
	m, ok := matches[1]
	if !ok {
		t.Fatal("expected credits audio match for episode 1")
	}
	wantStart := 1000.0 + 240*hop + creditsStartLeadSeconds
	if math.Abs(m.Segment.Start-wantStart) > 2.0 {
		t.Fatalf("match start = %.1f (end=%.1f), want start ~%.1f (must align song, not silent tail)", m.Segment.Start, m.Segment.End, wantStart)
	}
}
