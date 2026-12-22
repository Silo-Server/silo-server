package intromarkers

import (
	"fmt"
	"math"
	"math/rand/v2"
	"testing"
)

func TestCompareFingerprintsSkipsSameEpisodePairs(t *testing.T) {
	points := make([]uint32, 400)
	for i := range points {
		points[i] = uint32(i)
	}
	segments := CompareFingerprints([]fingerprintInput{
		{Candidate: Candidate{FileID: 1, EpisodeID: "ep1", DurationSeconds: 1200}, Points: points},
		{Candidate: Candidate{FileID: 2, EpisodeID: "ep1", DurationSeconds: 1200}, Points: points},
	}, DefaultConfig("ffmpeg"))
	if len(segments) != 0 {
		t.Fatalf("same-episode fingerprints must not produce segments: %#v", segments)
	}
}

func TestCompareFingerprintsFindsSharedRangeWithOffset(t *testing.T) {
	left := make([]uint32, 700)
	right := make([]uint32, 700)
	for i := range left {
		left[i] = 0xAAAAAAAA ^ uint32(i)
		right[i] = 0x55555555 ^ uint32(i*3)
	}
	for i := 40; i < 320; i++ {
		point := uint32((i * 17) + 12345)
		left[i] = point
		right[i+160] = point
	}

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

func TestCompareFingerprintsWindowCountsEpisodesNotVersions(t *testing.T) {
	// Episode 1's only partner is episode 10. Episode 2 has nine versions;
	// counted as one neighbor, the window still reaches episodes 3-9 and the
	// fallback reaches episode 10.
	intro := randomPoints(300, 0, 1)
	var inputs []fingerprintInput
	add := func(fileID, number int, shared bool) {
		points := randomPoints(500, uint64(fileID), 9)
		if shared {
			copy(points[100:], intro)
		}
		inputs = append(inputs, fingerprintInput{
			Candidate: Candidate{FileID: fileID, EpisodeID: fmt.Sprintf("e%d", number), EpisodeNumber: number, DurationSeconds: 1800},
			Points:    points,
		})
	}
	add(1, 1, true)
	for v := 0; v < 9; v++ {
		add(200+v, 2, false)
	}
	for e := 3; e <= 9; e++ {
		add(e, e, false)
	}
	add(10, 10, true)
	segments := CompareFingerprints(inputs, DefaultConfig("ffmpeg"))
	if _, ok := segments[1]; !ok {
		t.Fatal("episode 1 should match episode 10")
	}
}

func TestConsensusSegmentPicksEachPartnersAgreeingVersion(t *testing.T) {
	// Episode e2's first version matched an unrelated cue and its second the
	// intro; the intro version is the one that agrees with the other partners.
	segment, confirmations := consensusSegmentVotes(map[string][]pairVote{
		"e2": {{Segment: Segment{Start: 600, End: 640}}, {Segment: Segment{Start: 60, End: 120}}},
		"e3": {{Segment: Segment{Start: 61, End: 121}}},
		"e4": {{Segment: Segment{Start: 59, End: 119}}},
	})
	if confirmations != 3 || segment.Start != 60 || segment.End != 120 {
		t.Fatalf("consensus = %+v with %d partners, want 60-120 from all three", segment, confirmations)
	}
}

func TestCompareFingerprintsFallbackCountsEpisodesNotVersions(t *testing.T) {
	// Episode 1's only partner is episode 11. Episodes 2-9 fill the neighbor
	// window and episode 10 has 60 versions, more than the fallback budget
	// if versions were counted separately.
	intro := randomPoints(300, 0, 1)
	var inputs []fingerprintInput
	add := func(fileID, number int, shared bool) {
		points := randomPoints(500, uint64(fileID), 11)
		if shared {
			copy(points[100:], intro)
		}
		inputs = append(inputs, fingerprintInput{
			Candidate: Candidate{FileID: fileID, EpisodeID: fmt.Sprintf("e%d", number), EpisodeNumber: number, DurationSeconds: 1800},
			Points:    points,
		})
	}
	add(1, 1, true)
	for e := 2; e <= 9; e++ {
		add(e, e, false)
	}
	for v := 0; v < 60; v++ {
		add(1000+v, 10, false)
	}
	add(11, 11, true)
	segments := CompareFingerprints(inputs, DefaultConfig("ffmpeg"))
	if _, ok := segments[1]; !ok {
		t.Fatal("episode 1 should reach episode 11 through the fallback")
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

// An intro can match a file in two parts around audio the episode changed,
// while a longer stretch of it recurs elsewhere in the file. The two parts
// agree on one alignment and together pass the match share, so the intro
// goes there and not to the recurring stretch, which alone falls short.
func TestTransferAnchorIntrosSumsTheRunsAtOneAlignment(t *testing.T) {
	file := func(id int, points []uint32) fingerprintInput {
		return fingerprintInput{Candidate: Candidate{FileID: id, EpisodeID: fmt.Sprintf("ep%d", id), EpisodeNumber: id, DurationSeconds: 1200}, Points: points}
	}
	anchorFile := file(1, randomPoints(900, 1, 0))
	bounds := Segment{Start: 104 * exactChromaprintHopSeconds, End: 504 * exactChromaprintHopSeconds}
	anchor, ok := newIntroAnchor(anchorFile, bounds)
	if !ok {
		t.Fatal("anchor has no template")
	}
	// The intro's first and third quarters sit 160 points later in the
	// target. Its second quarter and a little more recurs 480 points later.
	target := randomPoints(900, 2, 0)
	copy(target[264:], anchorFile.Points[104:204])
	copy(target[464:], anchorFile.Points[304:404])
	copy(target[684:], anchorFile.Points[204:324])

	got := transferAnchorIntros([]fingerprintInput{anchorFile, file(2, target)}, []introAnchor{anchor}, introProfile(DefaultConfig("ffmpeg")))

	shift := 160 * exactChromaprintHopSeconds
	segment, ok := got[2]
	if !ok || math.Abs(segment.Start-(bounds.Start+shift)) > 0.2 || math.Abs(segment.End-(bounds.End+shift)) > 0.2 {
		t.Fatalf("transferred %+v (found %t), want %.2f-%.2f", segment, ok, bounds.Start+shift, bounds.End+shift)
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

// A chapter is no anchor only when the season's shared audio is the chapter
// moved as a whole. A chapter that leaves out a shared logo, or covers more
// than the season shares, differs on one edge or in opposite directions and
// stays an anchor.
func TestDisplacedChapterNeedsBothEdgesMovedTheSameWay(t *testing.T) {
	chapter := Segment{Start: 86, End: 176}
	for _, tc := range []struct {
		name   string
		shared Segment
		want   bool
	}{
		{"moved as a whole", Segment{Start: 72.9, End: 161.3}, true},
		{"moved less than the limit", Segment{Start: 82, End: 172}, false},
		{"shared logo before the chapter", Segment{Start: 70, End: 176}, false},
		{"chapter wider than the shared audio", Segment{Start: 94, End: 168}, false},
		{"another length elsewhere", Segment{Start: 60, End: 110}, false},
	} {
		if got := displacedChapter(chapter, tc.shared); got != tc.want {
			t.Errorf("%s: got %t, want %t", tc.name, got, tc.want)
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
