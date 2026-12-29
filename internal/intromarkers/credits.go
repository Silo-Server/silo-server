package intromarkers

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/markers"
	"github.com/Silo-Server/silo-server/internal/mediaartifact"
)

// Credits detection bounds. The tail window and length bounds are shared
// with every other marker source (markers.CreditsLimits); an end this close
// to the end of the file is the end of the file.
const (
	creditsEOFSnapSeconds = 15.0
	creditsMinimumSeconds = markers.CreditsMinimumSeconds

	episodeCreditsTailSeconds  = markers.EpisodeCreditsTailSeconds
	episodeCreditsTailFraction = markers.EpisodeCreditsTailFraction
	// episodeCreditsVideoEOFSeconds is how far before the end of an episode
	// credits placed by video alone may end. An earlier text run was a dark
	// letterboxed scene or a title card inside the story. A strong lettered
	// credits roll (at least 30 s and 6 lettered keyframes) may end further
	// before EOF when a long post-credits preview or featurette follows.
	episodeCreditsVideoEOFSeconds       = 120.0
	episodeCreditsVideoStrongEOFSeconds = 300.0

	movieCreditsTailSeconds     = markers.MovieCreditsTailSeconds
	movieCreditsTailFraction    = markers.MovieCreditsTailFraction
	movieCreditsVideoEOFSeconds = 180.0
)

// Credits confidences. Chapter credits are authoritative; a copy to another
// version of the episode rates below the chapter it came from.
const (
	creditsChapterConfidence     = 0.95
	creditsVersionCopyConfidence = 0.85
	// creditsMinimumConfidence is the lowest confidence a credits marker is
	// written with.
	creditsMinimumConfidence = 0.55
)

// creditsLimits are the shared tail window and length bounds for one kind
// of file, plus the detector's own video placement bounds.
type creditsLimits struct {
	markers.CreditsLimits
	// videoEOFSeconds bounds how far before the end of the file credits
	// placed by video alone may end.
	videoEOFSeconds float64
	// videoStrongEOFSeconds extends videoEOFSeconds for a long, predominantly
	// lettered credits roll followed by a long post-credits segment.
	videoStrongEOFSeconds float64
	// episode enables episode-only rules (run head break and trailing-story /
	// interior-silence end checks) that movies do not share.
	episode bool
}

func creditsLimitsFor(isMovie bool) creditsLimits {
	if isMovie {
		return creditsLimits{
			CreditsLimits:         markers.CreditsLimitsFor(true),
			videoEOFSeconds:       movieCreditsVideoEOFSeconds,
			videoStrongEOFSeconds: movieCreditsVideoEOFSeconds,
		}
	}
	return creditsLimits{
		CreditsLimits:         markers.CreditsLimitsFor(false),
		videoEOFSeconds:       episodeCreditsVideoEOFSeconds,
		videoStrongEOFSeconds: episodeCreditsVideoStrongEOFSeconds,
		episode:               true,
	}
}

// tailWindow is the end of an episode that credits detection fingerprints.
func tailWindow(candidate Candidate) fingerprintWindow {
	duration := candidate.DurationSeconds
	if duration <= 0 {
		return fingerprintWindow{}
	}
	return fingerprintWindow{Start: creditsLimitsFor(false).WindowStart(duration), End: duration}
}

// snapCreditsEnd moves an end within the EOF snap to the end of the file.
func snapCreditsEnd(end, duration float64) float64 {
	if duration > 0 && duration-end <= creditsEOFSnapSeconds {
		return duration
	}
	return end
}

// reachesEOF reports whether credits ending at end run to the end of a file
// of duration seconds, within the EOF snap.
func reachesEOF(end, duration float64) bool {
	return duration > 0 && duration-end <= creditsEOFSnapSeconds
}

// ArtifactKindCreditsFingerprint is the raw Chromaprint of an episode's tail
// window.
const ArtifactKindCreditsFingerprint = "credits_fingerprint"

// creditsFingerprintParams are the parameters that shape a credits
// fingerprint. Changing them discards every cached credits fingerprint.
var creditsFingerprintParams = fmt.Sprintf("tail=%.0f:%.2f;format=%s",
	episodeCreditsTailSeconds, episodeCreditsTailFraction, ChromaprintFormat)

// creditsFingerprintKey keys an episode's cached credits fingerprint.
func creditsFingerprintKey() mediaartifact.Key {
	return mediaartifact.Key{
		Kind:             ArtifactKindCreditsFingerprint,
		AlgorithmVersion: AlgorithmVersion,
		ConfigHash:       mediaartifact.ConfigHash(ArtifactKindCreditsFingerprint, creditsFingerprintParams),
	}
}

// CreditsAnalysisConfigHash keys credits season analysis state: the credits
// fingerprint key, the tail key when the analysis ran tail passes, and
// CreditsBehaviorVersion. A group settled without tail passes, while ffmpeg
// lacked what they need, is analyzed again once they can run. It never
// equals an intro analysis hash, so the two kinds keep separate season state.
func CreditsAnalysisConfigHash(creditsTail bool) string {
	return creditsAnalysisConfigHash(creditsTail, CreditsBehaviorVersion)
}

func creditsAnalysisConfigHash(creditsTail bool, behaviorVersion int) string {
	tailHash := "none"
	if creditsTail {
		tailHash = creditsTailKey().ConfigHash
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("credits:%s:%s:%d",
		creditsFingerprintKey().ConfigHash,
		tailHash,
		behaviorVersion,
	)))
	return hex.EncodeToString(sum[:])[:16]
}

// creditsFirstTailBehaviorVersion is the first CreditsBehaviorVersion whose
// analyses ran tail passes.
const creditsFirstTailBehaviorVersion = 2

// creditsTailSettledHashes keys the season state a tail-capable run settles a
// group under, for this and every earlier behavior version with tail passes.
// A run without tail passes keeps off all of them: a behavior bump re-runs
// settled groups, and its audio-only result would replace the audio and video
// credits an earlier version wrote.
func creditsTailSettledHashes() []string {
	hashes := make([]string, 0, CreditsBehaviorVersion-creditsFirstTailBehaviorVersion+1)
	for version := CreditsBehaviorVersion; version >= creditsFirstTailBehaviorVersion; version-- {
		hashes = append(hashes, creditsAnalysisConfigHash(true, version))
	}
	return hashes
}

// creditsSettledHashes keys the season states that keep a credits run off a
// group while they stand, the run's own first. A run without tail passes also
// keeps off a group a tail-capable run settled, under any behavior version:
// its audio-only result could replace the audio and video credits written
// there, and that run would not come back.
func creditsSettledHashes(creditsTail bool) []string {
	hashes := []string{CreditsAnalysisConfigHash(creditsTail)}
	if !creditsTail {
		hashes = append(hashes, creditsTailSettledHashes()...)
	}
	return hashes
}

// creditsStateStands reports whether existing, a state stored under one of
// creditsSettledHashes, still stands for a group whose inputs have signature.
// own is whether that is the run's own hash. Changed chapters alone don't
// reopen a group another hash settled (creditsSignatureWithoutChapters).
func creditsStateStands(existing *SeasonState, own bool, signature string, now time.Time) bool {
	if existing == nil || own {
		return existing.standsFor(signature, now)
	}
	return creditsSignatureWithoutChapters(existing.InputSignature) == creditsSignatureWithoutChapters(signature) && existing.settled(now)
}

// creditsInputSignature is creditsFileSignature plus, for a group with
// chapters, their titles and bounds: placed credits start on a nearby chapter
// boundary (snapCreditsStartToChapter), so a rescan that changes them analyzes
// a settled group again.
func creditsInputSignature(candidates []Candidate) string {
	signature := creditsFileSignature(candidates)
	if digest := chapterDigest(candidates); digest != "" {
		signature += creditsChaptersSignaturePart + digest
	}
	return signature
}

const creditsChaptersSignaturePart = ":chapters="

// creditsSignatureWithoutChapters drops the chapters creditsInputSignature
// adds, leaving creditsFileSignature. A run without tail passes compares this
// part alone with the groups a tail-capable run settled: changed chapters
// re-run those groups for a tail-capable run, but are no reason for an
// audio-only result to replace their audio and video credits.
func creditsSignatureWithoutChapters(signature string) string {
	files, _, _ := strings.Cut(signature, creditsChaptersSignaturePart)
	return files
}

// creditsFileSignature is InputSignature plus whether each file's probe
// metadata rules out its tail pass. A probe repair that fills in a missing
// or misread video codec changes it, so a settled group is analyzed again.
func creditsFileSignature(candidates []Candidate) string {
	parts := signatureParts{buf: make([]byte, 0, 24*len(candidates)), spans: make([]signatureSpan, 0, len(candidates))}
	for _, c := range candidates {
		buf := strconv.AppendInt(parts.buf, int64(c.FileID), 10)
		buf = append(buf, ':')
		parts.buf = append(buf, tailUnusableBeforeSampling(c)...)
		parts.end()
	}
	sum := parts.digest('\n', InputSignature(candidates))
	return hex.EncodeToString(sum[:])
}
