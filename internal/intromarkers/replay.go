package intromarkers

import (
	"cmp"
	"log/slog"
	"math"
	"slices"

	"github.com/Silo-Server/silo-server/internal/markers"
	"github.com/Silo-Server/silo-server/internal/mediaartifact"
	"github.com/Silo-Server/silo-server/internal/mediasample"
	"github.com/Silo-Server/silo-server/internal/models"
)

// Replay runs detection over evidence read from somewhere other than the
// database, for cmd/markerbench. It calls the functions the analyzer calls and
// reads no media, so what the analyzer would read again is missing: a chapter
// intro keeps its authored end, and a movie's start moves to a silence only when
// ReplayFile.MovieSilences holds the silences of its tail.

// ReplayFile is a candidate with its stored artifacts, payloads still packed.
// A nil artifact is one the database does not hold.
type ReplayFile struct {
	Candidate Candidate
	Intro     *mediaartifact.Artifact
	Credits   *mediaartifact.Artifact
	Tail      *mediaartifact.Artifact
	// MovieSilences are the silences of a movie's whole tail window. The
	// server reads only those around the start it placed and stores none. Nil
	// means nobody recorded them.
	MovieSilences []mediasample.Interval
}

// ReplayPlacement is the marker detection gives one file and the evidence it
// had.
type ReplayPlacement struct {
	FileID int
	// Segment holds the marker when Placed is set.
	Segment Segment
	Placed  bool
	// HeldOut reports a file whose stored marker outranks local analysis,
	// which leaves it alone and compares nothing with it.
	HeldOut bool
	// Episodes is how many episodes the file's season group has, and Partners
	// how many of the others had a usable fingerprint.
	Episodes int
	Partners int
	// Fingerprint reports a usable fingerprint of the file itself, over
	// SampleStart to SampleEnd.
	Fingerprint            bool
	SampleStart, SampleEnd float64
	// Silences reports that the silences of the sample were recorded, even if
	// it has none.
	Silences bool
	// Keyframes and TextRuns count the tail's classified keyframes and the
	// stretches of them that read as credits.
	Keyframes, TextRuns int
	// Audio rates the season's audio match in the tail: "", ReplayAudioWeak,
	// ReplayAudioUnrated or ReplayAudioStrong.
	Audio string
	// StartFrom is the evidence a credits start was taken from, one of the
	// ReplayStart values.
	StartFrom string
}

const (
	// ReplayAudioWeak is a match one partner episode confirmed.
	ReplayAudioWeak = "weak"
	// ReplayAudioUnrated is a short match the season does not share.
	ReplayAudioUnrated = "unrated"
	// ReplayAudioStrong is a match that can place credits without video.
	ReplayAudioStrong = "strong"

	ReplayStartChapter     = "chapter title"
	ReplayStartChapterEdge = "chapter edge"
	ReplayStartAudio       = "audio match"
	ReplayStartText        = "first text"
	ReplayStartBlack       = "black before text"
	ReplayStartSilence     = "silence before text"
)

// replayIdentityTolerance forgives the rounding of exported times when an
// artifact is checked against its file.
const replayIdentityTolerance = 0.01

// ReplaySeason places the intros and credits of one season of one library. The
// files must be all of the season's, as for groupUntaggedAudio. Placements
// come back in the order of files.
func ReplaySeason(files []ReplayFile) (intros, credits []ReplayPlacement) {
	candidates := make([]Candidate, len(files))
	index := make(map[int]int, len(files))
	for i, file := range files {
		candidates[i] = file.Candidate
		index[file.Candidate.FileID] = i
	}
	groupUntaggedAudio(candidates, candidates)
	r := replay{
		files: files, index: index,
		analyzer: &Analyzer{config: DefaultConfig("").normalized(), logger: slog.New(slog.DiscardHandler)},
	}
	intros, credits = make([]ReplayPlacement, len(files)), make([]ReplayPlacement, len(files))
	for _, group := range seasonGroupFiles(candidates) {
		episodes := distinctEpisodeCount(group)
		for _, candidate := range group {
			i := index[candidate.FileID]
			base := ReplayPlacement{FileID: candidate.FileID, HeldOut: true, Episodes: episodes}
			intros[i], credits[i] = base, base
		}
		r.intros(newCandidateGroup(group, kindIntro), intros)
		r.credits(newCandidateGroup(group, kindCredits), credits)
	}
	return intros, credits
}

type replay struct {
	files    []ReplayFile
	index    map[int]int
	analyzer *Analyzer
}

// intros fills in the placements of an intro group's candidates.
func (r replay) intros(group candidateGroup, placements []ReplayPlacement) {
	cfg := r.analyzer.config
	complete := !group.HeldOut
	var inputs, manual []fingerprintInput
	// load appends the candidate's fingerprint to inputs and returns it, or nil
	// when it has none to compare.
	load := func(candidate Candidate, inputs *[]fingerprintInput) *Fingerprint {
		stored := r.files[r.index[candidate.FileID]].Intro
		fp := introFingerprint(replayArtifact(stored, introFingerprintIdentity(candidate, cfg)), candidate, cfg)
		if fp == nil {
			complete = complete && !candidate.hasAudio()
			return nil
		}
		*inputs = append(*inputs, fingerprintInput{Candidate: candidate, Points: fp.Points, WindowStart: fp.WindowStartSeconds, Silences: fp.Silences})
		return fp
	}
	for _, candidate := range group.Candidates {
		p := &placements[r.index[candidate.FileID]]
		window := headWindow(candidate, cfg)
		p.HeldOut, p.SampleStart, p.SampleEnd = false, window.Start, window.End
		if fp := load(candidate, &inputs); fp != nil {
			p.Fingerprint, p.Silences = true, fp.FingerprintFormat == chromaprintSilenceFormat
		}
	}
	for _, candidate := range group.ManualAnchors {
		load(candidate, &manual)
	}
	sortInputsByFile(inputs)
	sortInputsByFile(manual)

	all := slices.Concat(inputs, manual)
	var segments map[int]Segment
	if distinctFingerprintEpisodeCount(all) >= 2 {
		segments = group.seasonIntros(inputs, manual, cfg, complete)
	}
	for _, candidate := range group.Candidates {
		p := &placements[r.index[candidate.FileID]]
		p.Partners = partnerEpisodes(all, candidate)
		p.Segment, p.Placed = segments[candidate.FileID]
		chapter, ok := DetectChapterIntro(candidate.Chapters, group.OpeningNamed)
		if ok && (!p.Placed || !replacesChapterIntro(chapter, p.Segment, candidate.Chapters)) {
			p.Segment, p.Placed = chapter, true
		}
	}
}

// replacesChapterIntro reports whether the marker writer lets the season's
// result replace the file's own chapter intro.
func replacesChapterIntro(chapter, season Segment, chapters []models.MediaChapter) bool {
	payload := func(s Segment) markers.SegmentPayload {
		return markers.SegmentPayload{
			Start: &s.Start, End: &s.End, Source: models.MarkerSourceScanner,
			Confidence: &s.Confidence, Algorithm: s.Algorithm,
		}
	}
	return markers.IsDisplacedIntro(season.Algorithm) ||
		markers.CanWriteMarkerUpdate(payload(chapter), payload(season), chapters)
}

// credits fills in the placements of a credits group's candidates.
func (r replay) credits(group candidateGroup, placements []ReplayPlacement) {
	inputs := creditsInputs{tails: map[int]*creditsTail{}}
	for _, candidate := range group.Candidates {
		p := &placements[r.index[candidate.FileID]]
		window := tailWindow(candidate)
		p.HeldOut, p.SampleStart, p.SampleEnd = false, window.Start, window.End
		if artifact := replayArtifact(r.files[r.index[candidate.FileID]].Credits, window.identity(candidate)); artifact != nil {
			if fp, _ := r.analyzer.creditsFingerprint(artifact, candidate); fp != nil {
				p.Fingerprint = true
				inputs.fingerprints = append(inputs.fingerprints,
					fingerprintInput{Candidate: candidate, Points: fp.Points, WindowStart: fp.WindowStartSeconds})
			}
		}
		if chapter, ok := DetectChapterCredits(candidate.Chapters, candidate.DurationSeconds, false); ok {
			p.Segment, p.Placed, p.StartFrom = chapter, true, ReplayStartChapter
		}
	}
	sortInputsByFile(inputs.fingerprints)
	targets := creditsTargets(group.Candidates, nil)
	for _, candidate := range targets {
		if tail := r.analyzer.replayTail(r.files[r.index[candidate.FileID]].Tail, candidate, episodeTailSpec(candidate)); tail != nil {
			inputs.tails[candidate.FileID] = tail
		}
	}
	for _, candidate := range group.Candidates {
		placements[r.index[candidate.FileID]].Partners = partnerEpisodes(inputs.fingerprints, candidate)
	}
	matches := matchSeasonCredits(inputs)
	for _, candidate := range targets {
		p := &placements[r.index[candidate.FileID]]
		placed := placeSeasonCredits(candidate, matches, inputs)
		p.Segment, p.Placed = placed.Segment, placed.Placed
		p.describe(candidate, placed.Evidence, true, inputs.tails[candidate.FileID] != nil)
		if placed.Placed {
			p.StartFrom = creditsStartFrom(placed.UnsnappedStart, placed.Evidence)
			if placed.Segment.Start != placed.UnsnappedStart {
				p.StartFrom = ReplayStartChapterEdge
			}
		}
	}
}

// ReplayMovie places a movie's credits.
func ReplayMovie(file ReplayFile) ReplayPlacement {
	candidate := file.Candidate
	window := movieTailWindow(candidate)
	p := ReplayPlacement{FileID: candidate.FileID, SampleStart: window.Start, SampleEnd: window.End}
	if !candidate.ownsMarker(kindCredits) {
		p.HeldOut = true
		return p
	}
	if p.Segment, p.Placed = DetectChapterCredits(candidate.Chapters, candidate.DurationSeconds, true); p.Placed {
		p.StartFrom = ReplayStartChapter
		return p
	}
	a := &Analyzer{logger: slog.New(slog.DiscardHandler)}
	tail := a.replayTail(file.Tail, candidate, movieTailSpec(candidate))
	if tail == nil {
		return p
	}
	evidence := creditsEvidence{Keyframes: classifyKeyframes(tail.Frames, false)}
	p.describe(candidate, evidence, false, false)
	var silences func(fingerprintWindow) ([]mediasample.Interval, error)
	if file.MovieSilences != nil && candidate.hasAudio() {
		p.Silences = true
		silences = func(window fingerprintWindow) ([]mediasample.Interval, error) {
			return silencesWithin(file.MovieSilences, window), nil
		}
	}
	// The only error placeMovieCredits returns is the reader's, and this one
	// has none.
	p.Segment, p.Placed, _ = placeMovieCredits(candidate, evidence.Keyframes, silences)
	if p.Placed {
		p.StartFrom = creditsStartFrom(p.Segment.Start, evidence)
	}
	return p
}

// silencesWithin returns the silences a read of window alone would report: a
// silence cut by the window counts from the cut, if what is left is still long
// enough to be one.
func silencesWithin(silences []mediasample.Interval, window fingerprintWindow) []mediasample.Interval {
	var within []mediasample.Interval
	for _, silence := range silences {
		start, end := math.Max(silence.Start, window.Start), math.Min(silence.End, window.End)
		if end-start >= tailSilenceSeconds {
			within = append(within, mediasample.Interval{Start: start, End: end})
		}
	}
	return within
}

// replayTail returns a candidate's tail pass, or nil when there is none
// detection could use.
func (a *Analyzer) replayTail(artifact *mediaartifact.Artifact, candidate Candidate, spec creditsTailSpec) *creditsTail {
	artifact = replayArtifact(artifact, spec.window.identity(candidate))
	if artifact == nil || tailUnusableBeforeSampling(candidate) != "" {
		return nil
	}
	tail, _ := a.creditsTailArtifact(artifact, candidate, spec)
	return tail
}

// describe records the tail evidence behind a credits placement.
func (p *ReplayPlacement) describe(candidate Candidate, evidence creditsEvidence, episode, silences bool) {
	p.Keyframes = len(evidence.Keyframes)
	p.TextRuns = len(buildRuns(evidence.Keyframes, episode))
	p.Silences = silences && candidate.hasAudio()
	switch audio := evidence.Audio; {
	case audio == nil:
	case audio.strong():
		p.Audio = ReplayAudioStrong
	case audio.weak():
		p.Audio = ReplayAudioWeak
	default:
		p.Audio = ReplayAudioUnrated
	}
}

// creditsStartFrom names the evidence at start, where combineCredits put the
// start of credits.
func creditsStartFrom(start float64, evidence creditsEvidence) string {
	if evidence.Audio != nil && evidence.Audio.Start == start {
		return ReplayStartAudio
	}
	for _, keyframe := range evidence.Keyframes {
		if keyframe.Seconds == start {
			if keyframe.Class == keyframeBlack {
				return ReplayStartBlack
			}
			return ReplayStartText
		}
	}
	return ReplayStartSilence
}

// replayArtifact unpacks a stored artifact and gives it identity when the
// times agree, so that the checks every artifact passes see an exact match.
func replayArtifact(stored *mediaartifact.Artifact, identity mediaartifact.Identity) *mediaartifact.Artifact {
	if stored == nil {
		return nil
	}
	artifact := unpackArtifact(*stored)
	near := func(a, b float64) bool { return math.Abs(a-b) <= replayIdentityTolerance }
	if near(artifact.DurationSeconds, identity.DurationSeconds) &&
		near(artifact.WindowStartSeconds, identity.WindowStartSeconds) && near(artifact.WindowEndSeconds, identity.WindowEndSeconds) {
		artifact.Identity = identity
	}
	return &artifact
}

// sortInputsByFile puts inputs in the order the analyzer compares them in.
func sortInputsByFile(inputs []fingerprintInput) {
	slices.SortFunc(inputs, func(a, b fingerprintInput) int { return cmp.Compare(a.Candidate.FileID, b.Candidate.FileID) })
}

// partnerEpisodes counts the episodes among inputs other than candidate's.
func partnerEpisodes(inputs []fingerprintInput, candidate Candidate) int {
	seen := map[string]struct{}{}
	for _, input := range inputs {
		if input.Candidate.EpisodeID != candidate.EpisodeID {
			seen[input.Candidate.EpisodeID] = struct{}{}
		}
	}
	return len(seen)
}
