package intromarkers

import (
	"math"
	"math/bits"
	"slices"
	"sort"
)

// Refined matching times points by libchromaprint's frame step and aligns
// two files to a single point for both intro and credits detection.
//
// The leads move a match's edges back onto the audio it covers: a point
// summarizes the audio after its timestamp, so a shared stretch starts
// matching before it begins. They were calibrated against authored intro
// chapters.
const (
	exactChromaprintHopSeconds = 1365.0 / 11025.0

	introStartLeadSeconds     = 0.90
	introEndLeadSeconds       = -0.20
	introZeroStartSnapSeconds = 1.5
)

// Pair-matching and consensus parameters, tuned in replay against authored
// intro chapters.
const (
	introCandidateShiftLimit    = 10
	introShiftDedupPoints       = 4
	introMaxGapSeconds          = 3.5
	introHitBits                = 7
	introBitThreshold           = 7.5
	introEdgeBitThreshold       = 5
	introMinHitDensity          = 0.45
	introPairMinSlackSeconds    = 0.5
	introClusterEdgeTolSeconds  = 4.0
	introLogoStartLimitSeconds  = 10.0
	introLogoMaxDurationSeconds = 28.0
	introLogoMinAdvantageSec    = 8.0
	introShortQualitySeconds    = 9.5
	introMinimumShortQuality    = 3.0
	// Recovery allows more variation at the edges than the 1.5 seconds
	// required for high confidence.
	introRecoveryToleranceSeconds = 5.0
)

type pairMatch struct {
	Left    Segment
	Right   Segment
	Quality float64
}

// pairMatcher reuses scratch across the pairs of one season. Returned
// matches own their storage because fallback can revisit a cached pair.
type pairMatcher struct {
	counts    []int
	shifts    []int
	distances []byte
}

// compare refines each candidate alignment to a single point, retaining
// distinct runs such as a logo and a theme at different offsets. Silence
// masks keep long silent tails from crowding out the credits alignment.
func (m *pairMatcher) compare(left, right []uint32, leftSilent, rightSilent []bool, minPairSeconds, maxSeconds float64) []pairMatch {
	if len(left) == 0 || len(right) == 0 {
		return nil
	}
	step := max(1, int(math.Round(1.0/exactChromaprintHopSeconds)))
	coarse := m.candidateShifts(left, right, leftSilent, rightSilent, step, introCandidateShiftLimit)
	shifts := coarse[:0]
	for _, cs := range coarse {
		sh := refineShiftMasked(left, right, leftSilent, rightSilent, cs, step)
		dup := false
		for _, prev := range shifts {
			if absInt(sh-prev) <= introShiftDedupPoints {
				dup = true
				break
			}
		}
		if !dup {
			shifts = append(shifts, sh)
		}
	}

	minPts := max(10, int(math.Floor((minPairSeconds-1.5)/exactChromaprintHopSeconds)))
	maxGapPts := int(math.Ceil(introMaxGapSeconds / exactChromaprintHopSeconds))
	var all []pairMatch
	for _, sh := range shifts {
		all = m.appendRuns(all, left, right, sh, minPts, maxGapPts, minPairSeconds, maxSeconds)
	}
	return all
}

// silentPointMask marks the fingerprint points that fall inside a silence of
// at least 2 seconds, or returns nil when there are none. The same silent
// points end every file, and unmasked they can outvote the credits music when
// two files are aligned.
func silentPointMask(input fingerprintInput) []bool {
	if len(input.Points) == 0 || len(input.Silences) == 0 {
		return nil
	}
	mask := make([]bool, len(input.Points))
	masked := false
	for _, s := range input.Silences {
		end := s.End
		if end <= 0 {
			end = input.Candidate.DurationSeconds
		}
		// Chromaprint points summarize ~2.4 s starting at their timestamp; mark
		// points whose first 2.0 s fall inside the silence interval.
		if end-s.Start < 2.0 {
			continue
		}
		lo := max(0, int(math.Ceil((s.Start-input.WindowStart)/exactChromaprintHopSeconds)))
		hi := min(len(mask)-1, int(math.Floor((end-2.0-input.WindowStart)/exactChromaprintHopSeconds)))
		for i := lo; i <= hi; i++ {
			mask[i] = true
			masked = true
		}
	}
	if !masked {
		return nil
	}
	return mask
}

// refineShiftMasked returns the alignment within span points of coarse at
// which the most points of left and right agree, leaving masked points out.
func refineShiftMasked(left, right []uint32, leftSilent, rightSilent []bool, coarse, span int) int {
	bestSh, bestHits := coarse, -1
	for sh := coarse - span; sh <= coarse+span; sh++ {
		from := max(0, -sh)
		to := min(len(left), len(right)-sh)
		hits := 0
		for i := from; i < to; i += 2 {
			j := i + sh
			if (i < len(leftSilent) && leftSilent[i]) || (j < len(rightSilent) && rightSilent[j]) {
				continue
			}
			if bits.OnesCount32(left[i]^right[j]) <= 6 {
				hits++
			}
		}
		if hits > bestHits {
			bestHits = hits
			bestSh = sh
		}
	}
	return bestSh
}

// appendRuns merges runs at one alignment into matches. A run is a
// stretch of agreeing points with no gap longer than maxGapPts.
func (m *pairMatcher) appendRuns(matches []pairMatch, left, right []uint32, shift, minPts, maxGapPts int, minPairSeconds, maxSeconds float64) []pairMatch {
	from := max(0, -shift)
	to := min(len(left), len(right)-shift)
	n := to - from
	if n < 20 {
		return matches
	}
	// Match within one point on either side of the alignment, including
	// at the window boundaries.
	m.distances = slices.Grow(m.distances[:0], n)[:n]
	dists := m.distances
	for k, a := range left[from:to] {
		j := from + k + shift
		d := bits.OnesCount32(a ^ right[j])
		if j > 0 {
			d = min(d, bits.OnesCount32(a^right[j-1]))
		}
		if j+1 < len(right) {
			d = min(d, bits.OnesCount32(a^right[j+1]))
		}
		dists[k] = byte(d) //nolint:gosec // Two uint32 points differ in at most 32 bits.
	}
	k := 0
	for k < n {
		for k < n && dists[k] > introHitBits {
			k++
		}
		if k >= n {
			break
		}
		blockStart := k
		lastHit := k
		for k < n {
			if dists[k] <= introHitBits {
				lastHit = k
				k++
				continue
			}
			if k-lastHit > maxGapPts {
				break
			}
			k++
		}
		if lastHit-blockStart+1 < minPts {
			continue
		}
		if run, ok := buildRefinedRun(dists, from, shift, blockStart, lastHit, minPts, minPairSeconds, maxSeconds); ok {
			matches = mergePairMatch(matches, run)
		}
	}
	return matches
}

// buildRefinedRun reduces a block of agreeing points to its best-scoring
// stretch (each point scores by how many bits agree, so a stretch stops
// growing where the points stop agreeing), trims weak points off both edges,
// and converts it to seconds in both files.
func buildRefinedRun(dists []byte, from, shift, blockStart, lastHit, minPts int, minPairSeconds, maxSeconds float64) (pairMatch, bool) {
	bestSum, cur := 0.0, 0.0
	cs := blockStart
	bs, be := blockStart, blockStart
	for idx := blockStart; idx <= lastHit; idx++ {
		sc := introBitThreshold - float64(dists[idx])
		if cur+sc <= 0 {
			cur = 0
			cs = idx + 1
		} else {
			cur += sc
			if cur > bestSum {
				bestSum = cur
				bs = cs
				be = idx
			}
		}
	}
	if bestSum <= 0 || be < bs {
		return pairMatch{}, false
	}
	meanScore := bestSum / float64(be-bs+1)
	for bs < be && dists[bs] > introEdgeBitThreshold {
		bs++
	}
	for be > bs && dists[be] > introEdgeBitThreshold {
		be--
	}
	if be-bs+1 < minPts {
		return pairMatch{}, false
	}
	hits := 0
	for idx := bs; idx <= be; idx++ {
		if dists[idx] <= introHitBits {
			hits++
		}
	}
	if float64(hits) < introMinHitDensity*float64(be-bs+1) {
		return pairMatch{}, false
	}

	// A run that starts at either file's first point was cut off by the start
	// of the window, not by the audio, so it gets no start lead.
	lStart := float64(from+bs) * exactChromaprintHopSeconds
	if from+bs > 0 && from+bs+shift > 0 {
		lStart += introStartLeadSeconds
	}
	lEnd := float64(from+be+1)*exactChromaprintHopSeconds + introEndLeadSeconds
	shiftSec := float64(shift) * exactChromaprintHopSeconds
	dur := lEnd - lStart
	if dur < minPairSeconds || dur > maxSeconds {
		return pairMatch{}, false
	}
	return pairMatch{
		Left:    Segment{Start: lStart, End: lEnd},
		Right:   Segment{Start: lStart + shiftSec, End: lEnd + shiftSec},
		Quality: meanScore,
	}, true
}

// mergePairMatch adds run to all. Two alignments a few points apart find the
// same audio, so a run that overlaps one already kept replaces it only when
// it scores better, or scores about the same and is longer.
func mergePairMatch(all []pairMatch, run pairMatch) []pairMatch {
	for idx, prev := range all {
		ov := math.Min(prev.Left.End, run.Left.End) - math.Max(prev.Left.Start, run.Left.Start)
		shorter := math.Min(prev.Left.End-prev.Left.Start, run.Left.End-run.Left.Start)
		if ov > 0 && ov >= 0.5*shorter {
			if run.Quality > prev.Quality+0.3 ||
				(math.Abs(run.Quality-prev.Quality) <= 0.3 && run.Left.End-run.Left.Start > prev.Left.End-prev.Left.Start) {
				all[idx] = run
			}
			return all
		}
	}
	return append(all, run)
}

// tightConsensusSegment clusters partner matches within ±4 s on both edges
// (counting each partner episode once) and prefers a confirmed theme over a
// short near-zero studio bumper.
func tightConsensusSegment(byPartner map[string][]pairVote) (Segment, int, float64) {
	var best Segment
	var votes int
	var quality float64
	visitIntroClusters(byPartner, func(seg Segment, count int, quals []float64) {
		if votes == 0 || betterIntroCluster(seg, count, best, votes) {
			best, votes, quality = seg, count, medianSeconds(quals)
		}
	})
	return best, votes, quality
}

// recoverSeasonIntro looks for the season's theme after the first choice
// failed validation. Rank by partner count alone: preferring a longer run
// with the same start can discard the best supported theme a second time.
// Ties keep the first cluster in start and end order.
func recoverSeasonIntro(byPartner map[string][]pairVote, input fingerprintInput, profile matchProfile, usual float64) (Segment, int) {
	var best Segment
	var votes int
	visitIntroClusters(byPartner, func(seg Segment, count int, quals []float64) {
		if count <= votes {
			return
		}
		seg, ok := refineAndValidateIntro(seg, count, medianSeconds(quals), input, profile)
		duration := seg.End - seg.Start
		if ok && duration >= profile.ShortSeconds && math.Abs(duration-usual) <= introRecoveryToleranceSeconds {
			best, votes = seg, count
		}
	})
	return best, votes
}

// visitIntroClusters visits one median per center in stable order. The
// visitor may sort the scores in place. The next center reuses their storage.
func visitIntroClusters(byPartner map[string][]pairVote, visit func(Segment, int, []float64)) {
	type item struct {
		partner string
		vote    pairVote
	}
	var all []item
	for partner, votes := range byPartner {
		for _, v := range votes {
			all = append(all, item{partner: partner, vote: v})
		}
	}
	if len(all) == 0 {
		return
	}
	sort.SliceStable(all, func(i, j int) bool {
		if all[i].vote.Segment.Start != all[j].vote.Segment.Start {
			return all[i].vote.Segment.Start < all[j].vote.Segment.Start
		}
		if all[i].vote.Segment.End != all[j].vote.Segment.End {
			return all[i].vote.Segment.End < all[j].vote.Segment.End
		}
		return all[i].partner < all[j].partner
	})

	seen := make(map[string]struct{}, len(byPartner))
	starts := make([]float64, 0, len(byPartner))
	ends := make([]float64, 0, len(byPartner))
	quals := make([]float64, 0, len(byPartner))
	for _, center := range all {
		anchor := center.vote.Segment
		clear(seen)
		starts, ends, quals = starts[:0], ends[:0], quals[:0]
		for _, other := range all {
			if math.Abs(other.vote.Segment.Start-anchor.Start) > introClusterEdgeTolSeconds ||
				math.Abs(other.vote.Segment.End-anchor.End) > introClusterEdgeTolSeconds {
				continue
			}
			if _, dup := seen[other.partner]; dup {
				continue
			}
			seen[other.partner] = struct{}{}
			starts = append(starts, other.vote.Segment.Start)
			ends = append(ends, other.vote.Segment.End)
			quals = append(quals, other.vote.Quality)
		}
		seg := Segment{Start: medianSeconds(starts), End: medianSeconds(ends)}
		visit(seg, len(starts), quals)
	}
}

func betterIntroCluster(a Segment, aVotes int, b Segment, bVotes int) bool {
	aDur, bDur := a.End-a.Start, b.End-b.Start
	if aVotes >= 2 && bVotes >= 2 {
		if win, decided := preferNonLogoOrLongerIntro(a, aDur, b, bDur); decided {
			return win
		}
	}
	if aVotes != bVotes {
		return aVotes > bVotes
	}
	return aDur > bDur
}

func preferNonLogoOrLongerIntro(a Segment, aDur float64, b Segment, bDur float64) (bool, bool) {
	aLogo := a.Start < introLogoStartLimitSeconds && aDur < introLogoMaxDurationSeconds
	bLogo := b.Start < introLogoStartLimitSeconds && bDur < introLogoMaxDurationSeconds
	if aLogo && !bLogo && bDur >= aDur+introLogoMinAdvantageSec {
		return false, true
	}
	if bLogo && !aLogo && aDur >= bDur+introLogoMinAdvantageSec {
		return true, true
	}
	if math.Abs(a.Start-b.Start) <= introClusterEdgeTolSeconds && math.Abs(aDur-bDur) > introLogoMinAdvantageSec {
		return aDur > bDur, true
	}
	return false, false
}

func refineAndValidateIntro(seg Segment, conf int, quality float64, input fingerprintInput, profile matchProfile) (Segment, bool) {
	seg = refineEdgesBySilence(seg, input.Silences)
	if seg.Start > 0 && seg.Start <= profile.ZeroStartSnapSeconds &&
		!hasLeadingSilence(input.Silences, seg.Start, leadingSilenceSnapGuardSeconds) {
		seg.Start = 0
	}
	if profile.SnapToChapters {
		seg = snapIntroToChapter(seg, input.Candidate.Chapters, profile)
	}
	if seg.Start < 0 {
		seg.Start = 0
	}
	if input.Candidate.DurationSeconds > 0 && seg.End > input.Candidate.DurationSeconds {
		seg.End = input.Candidate.DurationSeconds
	}
	if !validAdjustedSegment(seg, profile) {
		return Segment{}, false
	}
	if profile.weakShortMatch(seg, conf) {
		return Segment{}, false
	}
	if profile.MinimumShortQuality > 0 && seg.End-seg.Start < profile.ShortQualitySeconds && quality < profile.MinimumShortQuality {
		return Segment{}, false
	}
	return seg, true
}
