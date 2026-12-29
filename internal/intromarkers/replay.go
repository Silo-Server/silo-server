package intromarkers

import (
	"cmp"
	"context"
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
	// HeldOut reports a file whose marker of the kind comes from another source
	// that outranks the result, or was cleared by a person. The server keeps
	// that marker, so nothing is placed.
	HeldOut bool
	// Kept reports that Segment is the stored marker itself: one the analyzer
	// neither replaces nor withdraws although this comparison does not repeat
	// it, or a copy from another version, which a replay does not make.
	Kept bool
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

// ReplayGroup is a season group: the files detection compares with each other,
// as indexes into the season's.
type ReplayGroup struct {
	Files []int
	// OpeningNamed reports that a file of the group has an opening song
	// chapter, which makes an Intro chapter a cold open (chaptersNameOpening).
	OpeningNamed bool
}

// ReplayGroups splits the files of a season the way ReplaySeason compares them.
func ReplayGroups(season []Candidate) []ReplayGroup {
	candidates := slices.Clone(season)
	groupUntaggedAudio(candidates, candidates)
	index := fileIndex(candidates)
	named := openingNamedGroups(candidates)
	var groups []ReplayGroup
	for _, files := range seasonGroupFiles(candidates) {
		group := ReplayGroup{OpeningNamed: named[seasonGroupKey(files[0])]}
		for _, candidate := range files {
			group.Files = append(group.Files, index[candidate.FileID])
		}
		groups = append(groups, group)
	}
	return groups
}

func fileIndex(candidates []Candidate) map[int]int {
	index := make(map[int]int, len(candidates))
	for i := range candidates {
		index[candidates[i].FileID] = i
	}
	return index
}

// ReplaySeason places the intros and credits of one season of one library. The
// files must be all of the season's, as for groupUntaggedAudio. Placements
// come back in the order of files.
func ReplaySeason(files []ReplayFile) (intros, credits []ReplayPlacement) {
	candidates := make([]Candidate, len(files))
	for i, file := range files {
		candidates[i] = file.Candidate
	}
	groupUntaggedAudio(candidates, candidates)
	r := replay{
		files: files, index: fileIndex(candidates),
		analyzer: &Analyzer{config: DefaultConfig("").normalized(), logger: slog.New(slog.DiscardHandler)},
	}
	intros, credits = make([]ReplayPlacement, len(files)), make([]ReplayPlacement, len(files))
	chapterIntros, withdrawn := r.chapterPass(candidates)
	for _, group := range seasonGroupFiles(candidates) {
		episodes := distinctEpisodeCount(group)
		for _, candidate := range group {
			i := r.index[candidate.FileID]
			intros[i] = ReplayPlacement{FileID: candidate.FileID, Episodes: episodes, HeldOut: true}
			credits[i] = intros[i]
			// A chapter that replaced another source's marker is placed, but
			// the file joins the comparison only on the next analysis.
			if patch, ok := chapterIntros[candidate.FileID]; ok {
				intros[i].place(patchSegment(patch))
			}
			r.chapterCredits(candidate, &credits[i])
		}
		job := groupJob{group: newCandidateGroup(group, kindIntro), chapterIntros: chapterIntros, unsettledFileIDs: withdrawn}
		job.applyChapterPass()
		r.intros(job.group, intros)
		r.credits(newCandidateGroup(group, kindCredits), credits)
	}
	return intros, credits
}

func (p *ReplayPlacement) place(segment Segment) {
	p.Segment, p.Placed, p.HeldOut = segment, true, false
}

// keep reports the candidate's stored marker of kind as what the server holds.
func (p *ReplayPlacement) keep(m candidateMarker) {
	p.place(Segment{Start: *m.Start, End: *m.End, Algorithm: *m.Algorithm})
	if m.Confidence != nil {
		p.Segment.Confidence = *m.Confidence
	}
	p.Kept = true
}

func patchSegment(patch MarkerPatch) Segment {
	return Segment{Start: patch.Start, End: patch.End, Confidence: patch.Confidence, Algorithm: patch.Algorithm}
}

type replay struct {
	files    []ReplayFile
	index    map[int]int
	analyzer *Analyzer
}

// chapterPass is processChapterCandidates without its writes, the silences it
// reads and the copies between versions: the chapter intros it would place, and
// the files whose stored intro it would withdraw.
func (r replay) chapterPass(candidates []Candidate) (map[int]MarkerPatch, map[int]struct{}) {
	placed, withdrawn := map[int]MarkerPatch{}, map[int]struct{}{}
	opts := chapterProcessingOptions{openingNamed: openingNamedGroups(candidates)}
	detected, found, sources := detectChapterIntros(candidates, opts.openingNamed)
	for i, candidate := range candidates {
		segment, ok := detected[i], found[i]
		if staleChapterIntro(candidate, segment, ok, sources[candidate.EpisodeID]) {
			withdrawn[candidate.FileID] = struct{}{}
			candidate.clearIntro()
		}
		// Without withdrawStale this only decides.
		if !r.analyzer.chapterMayPlaceIntro(context.Background(), candidate, segment, ok, nil, opts, nil, nil) || !ok {
			continue
		}
		if candidate.holdsDisplacedCorrection() || candidate.writerTakes(kindIntro, segment) {
			placed[candidate.FileID] = introPatch(candidate, segment)
		}
	}
	return placed, withdrawn
}

// intros fills in the placements of an intro group's candidates.
func (r replay) intros(group candidateGroup, placements []ReplayPlacement) {
	cfg := r.analyzer.config
	fingerprintsComplete := true
	var inputs, manual []fingerprintInput
	// load appends the candidate's fingerprint to inputs and returns it, or nil
	// when it has none to compare.
	load := func(candidate Candidate, inputs *[]fingerprintInput) *Fingerprint {
		stored := r.files[r.index[candidate.FileID]].Intro
		fp := introFingerprint(replayArtifact(stored, introFingerprintIdentity(candidate, cfg)), candidate, cfg)
		if fp == nil {
			fingerprintsComplete = fingerprintsComplete && !candidate.hasAudio()
			return nil
		}
		*inputs = append(*inputs, fingerprintInput{Candidate: candidate, Points: fp.Points, WindowStart: fp.WindowStartSeconds, Silences: fp.Silences})
		return fp
	}
	for _, candidate := range group.Candidates {
		p := &placements[r.index[candidate.FileID]]
		window := headWindow(candidate, cfg)
		p.SampleStart, p.SampleEnd = window.Start, window.End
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
	compared := distinctFingerprintEpisodeCount(all) >= 2
	complete := fingerprintsComplete && !group.HeldOut
	var segments map[int]Segment
	if compared {
		segments = group.seasonIntros(inputs, manual, cfg, complete)
	}
	for _, candidate := range group.Candidates {
		p := &placements[r.index[candidate.FileID]]
		p.Partners = partnerEpisodes(all, candidate)
		p.HeldOut = false
		segment, found := segments[candidate.FileID]
		stored := candidate.marker(kindIntro)
		switch {
		case found && !candidate.keepsCorrection(segment, complete) &&
			(markers.IsDisplacedIntro(segment.Algorithm) || candidate.writerTakes(kindIntro, segment) || stored.matches(segment)):
			p.place(segment)
			continue
		case !found && compared && p.Fingerprint && group.mayWithdraw(candidate, fingerprintsComplete):
			switch outcome, chapter := candidate.unmatchedIntro(group.OpeningNamed, cfg); outcome {
			case unmatchedRestored:
				p.place(chapter)
				continue
			case unmatchedWithdrawn:
				continue
			case unmatchedKept:
			}
		}
		// The file keeps what it has. Its own chapter is given as authored.
		chapter, ok := DetectChapterIntro(candidate.Chapters, group.OpeningNamed)
		_, current := currentChapterIntro(candidate, chapter, ok)
		switch {
		case current:
			p.place(chapter)
		case candidate.effectiveSource(kindIntro) == models.MarkerSourceScanner && stored.present() && stored.Algorithm != nil:
			// Neither replaced nor withdrawn above.
			p.keep(stored)
		case candidate.effectiveSource(kindIntro) != "" && candidate.effectiveSource(kindIntro) != models.MarkerSourceScanner:
			p.HeldOut = true
		}
	}
}

// copiedMarker reports a marker copied from another version of the episode.
func copiedMarker(m candidateMarker) bool {
	return m.present() && m.Algorithm != nil && (*m.Algorithm == EpisodeVersionCopyAlgorithm || *m.Algorithm == CreditsVersionCopyAlgorithm)
}

// locallyWritable reports whether a local credits result reaches the file: its
// stored credits are local, or the writer takes the result over another
// source's. A result a stored local one outranks still counts, so that a
// comparison with the stored marker shows the difference.
func locallyWritable(c Candidate, segment Segment) bool {
	return c.effectiveSource(kindCredits) == models.MarkerSourceScanner || c.writerTakes(kindCredits, segment)
}

// chapterCredits places a file's own credits chapter, as processCreditsChapters
// does.
func (r replay) chapterCredits(candidate Candidate, p *ReplayPlacement) {
	chapter, ok := DetectChapterCredits(candidate.Chapters, candidate.DurationSeconds, false)
	if ok && (candidate.ownsMarker(kindCredits) || candidate.yieldsToChapter(kindCredits, chapter)) && locallyWritable(candidate, chapter) {
		p.place(chapter)
		p.StartFrom = ReplayStartChapter
	}
}

// credits fills in the placements of a credits group's candidates.
func (r replay) credits(group candidateGroup, placements []ReplayPlacement) {
	inputs := creditsInputs{tails: map[int]*creditsTail{}}
	for _, candidate := range group.Candidates {
		p := &placements[r.index[candidate.FileID]]
		window := tailWindow(candidate)
		p.SampleStart, p.SampleEnd = window.Start, window.End
		if artifact := replayArtifact(r.files[r.index[candidate.FileID]].Credits, window.identity(candidate)); artifact != nil {
			if fp, _ := r.analyzer.creditsFingerprint(artifact, candidate); fp != nil {
				p.Fingerprint = true
				inputs.fingerprints = append(inputs.fingerprints,
					fingerprintInput{Candidate: candidate, Points: fp.Points, WindowStart: fp.WindowStartSeconds})
			}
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
		p.describe(candidate, placed.Evidence, true, inputs.tails[candidate.FileID] != nil)
		stored := candidate.marker(kindCredits)
		if source := candidate.effectiveSource(kindCredits); source != "" && source != models.MarkerSourceScanner {
			// Only a cleared marker leaves a target with another source.
			continue
		}
		p.HeldOut = false
		switch {
		case copiedMarker(stored):
			p.keep(stored)
		case placed.Placed:
			p.place(placed.Segment)
			p.StartFrom = creditsStartFrom(placed.UnsnappedStart, placed.Evidence)
			if placed.Segment.Start != placed.UnsnappedStart {
				p.StartFrom = ReplayStartChapterEdge
			}
		case keepsLocalCredits(candidate):
			p.keep(stored)
		}
	}
}

// keepsLocalCredits reports stored credits that stay when local analysis places
// none: it withdraws only what a file's own chapters no longer give.
func keepsLocalCredits(c Candidate) bool {
	stored := c.marker(kindCredits)
	return c.effectiveSource(kindCredits) == models.MarkerSourceScanner && stored.present() && stored.Algorithm != nil &&
		*stored.Algorithm != CreditsChapterAlgorithm
}

// ReplayMovie places a movie's credits.
func ReplayMovie(file ReplayFile) ReplayPlacement {
	candidate := file.Candidate
	window := movieTailWindow(candidate)
	p := ReplayPlacement{FileID: candidate.FileID, SampleStart: window.Start, SampleEnd: window.End}
	chapter, chaptered := DetectChapterCredits(candidate.Chapters, candidate.DurationSeconds, true)
	if !candidate.ownsMarker(kindCredits) && (!chaptered || !candidate.yieldsToChapter(kindCredits, chapter)) {
		p.HeldOut = true
		return p
	}
	if chaptered {
		if p.HeldOut = !locallyWritable(candidate, chapter); !p.HeldOut {
			p.place(chapter)
			p.StartFrom = ReplayStartChapter
		}
		return p
	}
	a := &Analyzer{logger: slog.New(slog.DiscardHandler)}
	tail := a.replayTail(file.Tail, candidate, movieTailSpec(candidate))
	if tail == nil {
		if keepsLocalCredits(candidate) {
			p.keep(candidate.marker(kindCredits))
		}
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
	segment, ok, _ := placeMovieCredits(candidate, evidence.Keyframes, silences)
	switch {
	case ok && !locallyWritable(candidate, segment):
		p.HeldOut = true
	case ok:
		p.place(segment)
		p.StartFrom = creditsStartFrom(p.Segment.Start, evidence)
	case keepsLocalCredits(candidate):
		p.keep(candidate.marker(kindCredits))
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
