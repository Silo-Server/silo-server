package intromarkers

import (
	"fmt"
	"math"
	"math/rand/v2"
	"testing"
)

func sharedIntroPoints() (left, right []uint32) {
	left = make([]uint32, 700)
	right = make([]uint32, 700)
	for i := range left {
		left[i] = 0xAAAAAAAA ^ uint32(i)
		right[i] = 0x55555555 ^ uint32(i*3)
	}
	for i := 40; i < 320; i++ {
		point := uint32((i * 17) + 12345)
		left[i] = point
		right[i+160] = point
	}
	return left, right
}

func TestCompareFingerprintsFindsSharedRangeWithOffset(t *testing.T) {
	left, right := sharedIntroPoints()

	segments := CompareFingerprints([]fingerprintInput{
		{Candidate: Candidate{FileID: 1, EpisodeID: "ep1", DurationSeconds: 1200}, Points: left},
		{Candidate: Candidate{FileID: 2, EpisodeID: "ep2", DurationSeconds: 1200}, Points: right},
	}, DefaultConfig("ffmpeg"))

	if len(segments) != 2 {
		t.Fatalf("expected two file segments, got %d", len(segments))
	}
	for fileID, segment := range segments {
		if segment.Algorithm != ChromaprintAlgorithm {
			t.Fatalf("file %d algorithm = %q, want %q", fileID, segment.Algorithm, ChromaprintAlgorithm)
		}
	}
	// 40 points in, shifted by the exact Chromaprint hop and start lead.
	if want := 40*exactChromaprintHopSeconds + introStartLeadSeconds; math.Abs(segments[1].Start-want) > 0.01 {
		t.Fatalf("left start = %.3f, want %.3f", segments[1].Start, want)
	}
	if segments[2].Start < 24 || segments[2].Start > 27 {
		t.Fatalf("unexpected right start %.3f", segments[2].Start)
	}
	if got := segments[1].End - segments[1].Start; got < 30 {
		t.Fatalf("expected at least 30s segment, got %.3f", got)
	}
}

func TestCompareFingerprintsCountsEpisodeVersionsOnce(t *testing.T) {
	// Episode 2 has five versions whose shared audio runs 40 points past the
	// intro; episodes 3 and 4 carry only the intro. Five votes from one
	// episode must not outweigh two from others.
	intro := randomPoints(340, 0, 1)
	build := func(fileID int, episode string, number, length int) fingerprintInput {
		points := randomPoints(600, uint64(fileID), 5)
		copy(points[100:], intro[:length])
		return fingerprintInput{
			Candidate: Candidate{FileID: fileID, EpisodeID: episode, EpisodeNumber: number, DurationSeconds: 1800},
			Points:    points,
		}
	}
	inputs := []fingerprintInput{build(1, "e1", 1, 340)}
	for v := 0; v < 5; v++ {
		inputs = append(inputs, build(20+v, "e2", 2, 340))
	}
	inputs = append(inputs, build(3, "e3", 3, 300), build(4, "e4", 4, 300))

	segments := CompareFingerprints(inputs, DefaultConfig("ffmpeg"))
	got := segments[1].End - segments[1].Start
	want := 300*exactChromaprintHopSeconds + introEndLeadSeconds - introStartLeadSeconds
	longer := 340*exactChromaprintHopSeconds + introEndLeadSeconds - introStartLeadSeconds
	if math.Abs(got-want) > math.Abs(got-longer) && math.Abs(got-want) > 1 {
		t.Fatalf("episode 1 intro = %.1fs, want the median of three episodes (%.1fs), not one episode's five versions (%.1fs)", got, want, longer)
	}
}

func TestTightConsensusPrefersLongerThemeOverNearZeroLogo(t *testing.T) {
	// Four partners share a 22 s bumper at 0 s while three share the 60 s theme
	// after a cold open; the confirmed theme should win.
	seg, votes, _ := tightConsensusSegment(map[string][]pairVote{
		"e2": {{Segment: Segment{Start: 0, End: 22}, Quality: 6}, {Segment: Segment{Start: 120, End: 180}, Quality: 6}},
		"e3": {{Segment: Segment{Start: 0, End: 22}, Quality: 6}, {Segment: Segment{Start: 120.2, End: 180.1}, Quality: 6}},
		"e4": {{Segment: Segment{Start: 0, End: 22}, Quality: 6}, {Segment: Segment{Start: 119.9, End: 179.8}, Quality: 6}},
		"e5": {{Segment: Segment{Start: 0, End: 22}, Quality: 6}},
	})
	if votes != 3 || math.Abs(seg.Start-120) > 0.5 || math.Abs(seg.End-180) > 0.5 {
		t.Fatalf("got %+v (%d votes), want ~120-180 (3 votes)", seg, votes)
	}
}

// A rejected fragment can outvote the theme directly or beat a longer
// extension which in turn beat the theme. Retry against the season's other
// intros without changing a title card that passed validation.
func TestFinalizeSeasonMatchesRecoversRejectedIntro(t *testing.T) {
	type cluster struct {
		start, end float64
		partners   int
		quality    float64
	}
	for _, tc := range []struct {
		name        string
		episodes    int
		otherIntros int
		usual       float64
		clusters    []cluster
		want        seasonMatch
	}{
		{
			name: "weak fragment inside the theme", episodes: 22, otherIntros: 21, usual: 28.5,
			clusters: []cluster{{346.3, 355.1, 11, 0.81}, {331.6, 360.6, 9, 6.23}},
			want:     seasonMatch{Segment: Segment{Start: 331.6, End: 360.6}, Confirmations: 9, SeasonConsistent: true},
		},
		{
			name: "theme then extension then undersized tail", episodes: 43, otherIntros: 39, usual: 87,
			clusters: []cluster{{19.7, 106.6, 31, 6.22}, {19.8, 116.6, 11, 6.78}, {108.9, 116.7, 14, 6.22}},
			want:     seasonMatch{Segment: Segment{Start: 19.7, End: 106.6}, Confirmations: 31, SeasonConsistent: true},
		},
		{
			name: "skip a more popular unrelated match", episodes: 8, otherIntros: 7, usual: 30,
			clusters: []cluster{{130, 138, 6, 1}, {20, 65, 4, 6}, {55, 85, 1, 6}, {90, 117, 2, 6}},
			want:     seasonMatch{Segment: Segment{Start: 90, End: 117}, Confirmations: 2},
		},
		{
			name: "confirmed short title card", episodes: 6, otherIntros: 5, usual: 30,
			clusters: []cluster{{100, 109, 3, 6}, {20, 50, 2, 6}},
			want:     seasonMatch{Segment: Segment{Start: 100, End: 109}, Confirmations: 3},
		},
		{
			name: "too few episodes share the duration", episodes: 6, otherIntros: 2, usual: 30,
			clusters: []cluster{{100, 108, 3, 1}, {20, 50, 2, 6}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inputs := make([]fingerprintInput, tc.episodes)
			results := map[int]map[string][]pairVote{0: {}}
			for i := range inputs {
				inputs[i].Candidate = Candidate{FileID: i, EpisodeID: fmt.Sprintf("ep%d", i), DurationSeconds: 1800}
				if i > 0 && i <= tc.otherIntros {
					results[i] = map[string][]pairVote{"ep0": {{Segment: Segment{Start: 60, End: 60 + tc.usual}, Quality: 6}}}
				}
			}
			for _, c := range tc.clusters {
				for i := 1; i <= c.partners; i++ {
					partner := inputs[i].Candidate.EpisodeID
					results[0][partner] = append(results[0][partner], pairVote{Segment: Segment{Start: c.start, End: c.end}, Quality: c.quality})
				}
			}
			matches := finalizeSeasonMatches(inputs, inputs, results, introProfile(DefaultConfig("ffmpeg")))
			got, ok := matches[0]
			if ok != (tc.want.Confirmations > 0) || got != tc.want {
				t.Fatalf("got %+v (present %t), want %+v", got, ok, tc.want)
			}
		})
	}
}

// pointsSharing returns n points unique to seed with shared copied in at
// index at, so two files built from one shared run hold the same audio there.
func pointsSharing(n int, seed uint64, shared []uint32, at int) []uint32 {
	points := randomPoints(n, seed, 0)
	copy(points[at:], shared)
	return points
}

// An anchor's chapter covers only part of the audio the season shares. The
// transfer must give the other episode that part, moved by the alignment
// between the two files, and nothing to a file without the audio.
func TestTransferAnchorIntrosMovesTheAnchorBounds(t *testing.T) {
	shared := randomPoints(400, 5600, 1)
	file := func(id, episode int, points []uint32) fingerprintInput {
		return fingerprintInput{Candidate: Candidate{FileID: id, EpisodeID: fmt.Sprintf("ep%d", episode), EpisodeNumber: episode, DurationSeconds: 1200}, Points: points}
	}
	anchorFile := file(1, 1, pointsSharing(900, 1, shared, 100))
	target := file(2, 2, pointsSharing(900, 2, shared, 260))
	unrelated := file(3, 3, randomPoints(900, 3, 0))
	bounds := Segment{Start: 200 * exactChromaprintHopSeconds, End: 400 * exactChromaprintHopSeconds}
	anchor, ok := newIntroAnchor(anchorFile, bounds)
	if !ok {
		t.Fatal("anchor has no template")
	}

	got := transferAnchorIntros([]fingerprintInput{anchorFile, target, unrelated}, []introAnchor{anchor}, introProfile(DefaultConfig("ffmpeg")))

	if len(got) != 1 {
		t.Fatalf("transferred %+v, want only the file that shares the anchor's audio", got)
	}
	shift := 160 * exactChromaprintHopSeconds
	segment := got[2]
	if math.Abs(segment.Start-(bounds.Start+shift)) > 0.2 || math.Abs(segment.End-(bounds.End+shift)) > 0.2 {
		t.Fatalf("transferred %.2f-%.2f, want %.2f-%.2f", segment.Start, segment.End, bounds.Start+shift, bounds.End+shift)
	}
	if segment.Algorithm != ChromaprintAnchorAlgorithm {
		t.Fatalf("algorithm %q, want %q", segment.Algorithm, ChromaprintAnchorAlgorithm)
	}
}

// Anchors that put a file's intro in different places must not be averaged
// into a range none of them gave: the place most anchor episodes agree on
// wins, and the nearest anchor's when none agree.
func TestAgreedPlacementKeepsDisagreeingAnchorsApart(t *testing.T) {
	at := func(episode string, start, end float64) anchorPlacement {
		return anchorPlacement{episode: episode, segment: Segment{Start: start, End: end}}
	}
	for _, tc := range []struct {
		name       string
		placements []anchorPlacement
		want       Segment
	}{
		{"two apart keep the nearest", []anchorPlacement{at("ep1", 15, 37), at("ep3", 77, 99)}, Segment{Start: 15, End: 37}},
		{"two that agree outvote a nearer one", []anchorPlacement{at("ep1", 15, 37), at("ep3", 77, 99), at("ep4", 78, 100)}, Segment{Start: 77.5, End: 99.5}},
	} {
		got, ok := agreedPlacement(tc.placements)
		if !ok || got != tc.want {
			t.Errorf("%s: got %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

// randomPoints returns n fingerprint points drawn in order from a PCG seeded
// with seed and stream, so a fixture is the same on every run.
func randomPoints(n int, seed, stream uint64) []uint32 {
	rng := rand.New(rand.NewPCG(seed, stream))
	points := make([]uint32, n)
	for i := range points {
		points[i] = rng.Uint32()
	}
	return points
}

// A season with no shared theme exhausts both the neighbor and fallback
// searches. Leave room for bookkeeping in unoptimized builds, but catch
// a return to allocating histograms and distances for each pair.
func TestUnmatchedSeasonReusesComparisonBuffers(t *testing.T) {
	const files = 24
	inputs := make([]fingerprintInput, files)
	for i := range inputs {
		inputs[i] = fingerprintInput{
			Candidate: Candidate{FileID: i + 1, EpisodeID: fmt.Sprintf("ep%d", i+1), EpisodeNumber: i + 1, DurationSeconds: 1200},
			Points:    randomPoints(500, uint64(i), 7),
		}
	}
	profile := introProfile(DefaultConfig("ffmpeg"))
	allocs := testing.AllocsPerRun(3, func() {
		if votes := collectSeasonPairVotes(inputs, profile); len(votes) != 0 {
			t.Fatal("unrelated fingerprints produced matches")
		}
	})
	const pairs = files * (files - 1) / 2
	if allocs >= 2*pairs {
		t.Errorf("unmatched season took %.0f allocations for %d pairs, want fewer than two per pair", allocs, pairs)
	}

	// An unrelated target also exhausts the search through short intro anchors.
	var anchors []introAnchor
	for _, input := range inputs[:anchorMaximumAttempts] {
		anchor, ok := newIntroAnchor(input, Segment{Start: 20, End: 30})
		if !ok {
			t.Fatal("anchor has no template")
		}
		anchors = append(anchors, anchor)
	}
	allocs = testing.AllocsPerRun(3, func() {
		if placed := transferAnchorIntros(inputs, anchors, profile); len(placed) != 0 {
			t.Fatal("unrelated fingerprints produced anchor placements")
		}
	})
	attempts := len(anchors) * (files - len(anchors))
	if allocs >= 2*float64(attempts) {
		t.Errorf("anchor transfer took %.0f allocations for %d attempts, want fewer than two per attempt", allocs, attempts)
	}
}
