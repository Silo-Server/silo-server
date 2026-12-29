package intromarkers

import (
	"math"
	"strings"

	"github.com/Silo-Server/silo-server/internal/markers"
	"github.com/Silo-Server/silo-server/internal/models"
)

// markerKind is a marker segment local analysis detects. The zero value is no
// kind, so a patch that forgets to name one is rejected rather than written
// as an intro.
type markerKind int

const (
	kindIntro markerKind = iota + 1
	kindCredits
)

func (k markerKind) String() string {
	switch k {
	case kindIntro:
		return "intro"
	case kindCredits:
		return "credits"
	default:
		return "unknown"
	}
}

// candidateMarker is a file's stored marker of one kind, as loaded with its
// candidate.
type candidateMarker struct {
	Start      *float64
	End        *float64
	Source     *string
	Confidence *float64
	Algorithm  *string
}

func (m candidateMarker) present() bool {
	return m.Start != nil && m.End != nil
}

// startsAt reports whether the present marker m starts where segment does,
// within storedMarkerTolerance.
func (m candidateMarker) startsAt(segment Segment) bool {
	return math.Abs(*m.Start-segment.Start) <= storedMarkerTolerance
}

// providerAbsent reports whether m is an online provider's answer that the
// file has no segment of the kind: a provider source without bounds.
func (m candidateMarker) providerAbsent() bool {
	return m.Start == nil && m.End == nil && m.Source != nil &&
		(*m.Source == models.MarkerSourcePlugin || *m.Source == models.MarkerSourceOnline)
}

// marker returns the candidate's stored marker of kind.
func (c Candidate) marker(kind markerKind) candidateMarker {
	switch kind {
	case kindIntro:
		return candidateMarker{
			Start:      c.IntroStart,
			End:        c.IntroEnd,
			Source:     c.IntroMarkersSource,
			Confidence: c.IntroMarkersConfidence,
			Algorithm:  c.IntroMarkersAlgorithm,
		}
	case kindCredits:
		return candidateMarker{
			Start:      c.CreditsStart,
			End:        c.CreditsEnd,
			Source:     c.CreditsMarkersSource,
			Confidence: c.CreditsMarkersConfidence,
			Algorithm:  c.CreditsMarkersAlgorithm,
		}
	default:
		return candidateMarker{}
	}
}

// effectiveSource is the source of the candidate's marker of kind. A marker
// written before per-segment provenance carries only the file's shared
// markers_source.
func (c Candidate) effectiveSource(kind markerKind) string {
	m := c.marker(kind)
	if m.Source != nil && strings.TrimSpace(*m.Source) != "" {
		return strings.TrimSpace(*m.Source)
	}
	if m.present() && c.MarkersSource != nil {
		return strings.TrimSpace(*c.MarkersSource)
	}
	return ""
}

// hasHigherPriority reports whether the candidate's marker of kind came from
// a source that outranks source. A provider's absent answer counts as its
// marker, so local analysis leaves the kind alone as it would a provider
// marker.
func (c Candidate) hasHigherPriority(kind markerKind, source string) bool {
	if m := c.marker(kind); !m.present() && !m.providerAbsent() {
		return false
	}
	return models.MarkerSourcePriority(c.effectiveSource(kind)) > models.MarkerSourcePriority(source)
}

// yieldsToChapter asks the writer whether this chapter can replace the
// provider's answer, including when the answer has two possible timings.
func (c Candidate) yieldsToChapter(kind markerKind, segment Segment) bool {
	if !c.hasHigherPriority(kind, models.MarkerSourceScanner) {
		return false
	}
	return c.writerTakes(kind, segment)
}

// writerTakes reports whether the marker writer would store a local result of
// kind over the candidate's stored marker.
func (c Candidate) writerTakes(kind markerKind, segment Segment) bool {
	stored := c.marker(kind)
	existing := markers.SegmentPayload{Start: stored.Start, End: stored.End, Source: c.effectiveSource(kind), Confidence: stored.Confidence}
	if kind == kindIntro {
		existing.Ranges = c.ProviderIntros
	}
	if stored.Algorithm != nil {
		existing.Algorithm = *stored.Algorithm
	}
	return markers.CanWriteMarkerUpdate(existing, markers.SegmentPayload{
		Start: &segment.Start, End: &segment.End, Source: models.MarkerSourceScanner,
		Confidence: &segment.Confidence, Algorithm: segment.Algorithm,
	}, c.Chapters)
}

// An ambiguous provider answer lets the season compare the file's audio.
func (c Candidate) ambiguousIntro() bool {
	return c.providerIntro() && markers.AmbiguousIntroPair(c.ProviderIntros)
}

func (c Candidate) providerIntro() bool {
	return c.marker(kindIntro).present() && c.IntroMarkersSource != nil &&
		(*c.IntroMarkersSource == models.MarkerSourceOnline || *c.IntroMarkersSource == models.MarkerSourcePlugin)
}

func (c Candidate) holdsRecapCorrection() bool {
	return c.IntroMarkersAlgorithm != nil && *c.IntroMarkersAlgorithm == ChromaprintRecapAlgorithm
}

// ownsMarker reports whether local analysis can place this kind.
func (c Candidate) ownsMarker(kind markerKind) bool {
	if c.hasHigherPriority(kind, models.MarkerSourceScanner) {
		return kind == kindIntro && (c.ambiguousIntro() ||
			(c.recap.prefix > 0 && c.providerIntro() && c.marker(kind).startsAt(c.recap.chapter)))
	}
	return !c.marker(kind).present() || c.effectiveSource(kind) == models.MarkerSourceScanner
}

// ownsEveryMarker reports whether local analysis can place this kind on every
// file, none of which carries a recap hint.
func ownsEveryMarker(files []Candidate, kind markerKind) bool {
	for i := range files {
		if files[i].recap.prefix > 0 || !files[i].ownsMarker(kind) {
			return false
		}
	}
	return true
}

// ownCandidates returns the candidates whose marker of kind local analysis
// may write. Each kind is judged on its own, so a file whose intro came from
// a higher-priority source can still get a local credits marker.
func ownCandidates(candidates []Candidate, kind markerKind) []Candidate {
	var recaps map[int]recapChapter
	if kind == kindIntro {
		recaps = recapChapters(candidates, false)
	}
	remaining := make([]Candidate, 0, len(candidates))
	for _, candidate := range candidates {
		candidate.recap = recaps[candidate.FileID]
		if candidate.ownsMarker(kind) {
			remaining = append(remaining, candidate)
		}
	}
	return remaining
}
