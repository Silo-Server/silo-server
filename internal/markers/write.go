package markers

import (
	"math"
	"slices"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// SegmentPayload is the storage-agnostic per-segment marker write: its bounds
// plus the provenance (provider/confidence/algorithm) of the marker that
// produced it. A merged multi-provider result carries a different provider per
// segment; a single-source result repeats the same provider across segments.
type SegmentPayload struct {
	Start, End *float64
	Ranges     []models.MarkerSegment
	Source     string
	Provider   *string
	Confidence *float64
	Algorithm  string
}

// Present reports whether the segment carries a bound to write.
func (s SegmentPayload) Present() bool { return len(s.Ranges) > 0 || s.Start != nil || s.End != nil }

// Absent reports whether the segment is a tombstone: a source without bounds,
// saying the file has no segment of the kind. A manual clear stores one, and so
// does a provider's absent answer. Neither is a marker to play.
func (s SegmentPayload) Absent() bool { return !s.Present() && s.Source != "" }

// CanWriteMarkerUpdate applies source precedence and local detector refinement.
// Online provider selection has already happened in the registry; a refreshed
// selection is authoritative even when a provider's confidence has not risen.
// Local evidence can resolve conflicting intro timings. Otherwise a
// chapter and an online marker compete by confidence. The file's chapters
// identify intro timings that still need audio verification.
func CanWriteMarkerUpdate(existing, incoming SegmentPayload, chapters []models.MediaChapter) bool {
	// Manual provenance also represents a deliberate absence: clearing a kind
	// keeps it suppressed until another manual write supplies a range.
	if existing.Source == models.MarkerSourceManual && incoming.Source != models.MarkerSourceManual {
		return false
	}
	// A provider's absent answer holds its kind like a provider marker would.
	if !existing.Present() && !existing.Absent() {
		return true
	}
	// Compare both ways so a later refresh cannot restore a displaced intro.
	if existing.Source == models.MarkerSourceScanner && isProviderMarker(incoming) {
		return !scannerBeatsProvider(existing, incoming, chapters)
	}
	if incoming.Source == models.MarkerSourceScanner && isProviderMarker(existing) {
		return scannerBeatsProvider(incoming, existing, chapters)
	}
	existingPriority := models.MarkerSourcePriority(existing.Source)
	incomingPriority := models.MarkerSourcePriority(incoming.Source)
	if existingPriority != incomingPriority {
		return incomingPriority > existingPriority
	}
	switch incoming.Source {
	case models.MarkerSourceManual, models.MarkerSourceOnline, models.MarkerSourcePlugin:
		return true
	case models.MarkerSourceScanner:
		if existing.Confidence == nil || existing.Algorithm == "" {
			return true
		}
		// Chromaprint intro and credits audio results are scored against the
		// whole season on every analysis, so the latest result of the same
		// detector version replaces the stored one even at lower confidence:
		// a season that no longer agrees must not keep an older, higher
		// score. A plain and a refined result of one version count as the
		// same detector, so a file that loses its subtitle or video evidence
		// also loses the refined score.
		if sameSeasonScoredVersion(existing.Algorithm, incoming.Algorithm) {
			// A short recurring cue cannot disprove a verified theme.
			if existing.Algorithm == ChromaprintRecapAlgorithm && (incoming.Confidence == nil || *incoming.Confidence < minIntroEvidence) {
				return false
			}
			return incoming.Algorithm != existing.Algorithm ||
				confidenceGreater(incoming.Confidence, existing.Confidence) ||
				confidenceGreater(existing.Confidence, incoming.Confidence) ||
				!sameMarkerRanges(existing, incoming)
		}
		currentRank, nextRank := scannerAlgorithmPriority(existing.Algorithm), scannerAlgorithmPriority(incoming.Algorithm)
		if currentRank != nextRank {
			return nextRank > currentRank
		}
		if confidenceGreater(incoming.Confidence, existing.Confidence) {
			return true
		}
		if confidenceGreater(existing.Confidence, incoming.Confidence) {
			return false
		}
		if incoming.Algorithm != existing.Algorithm {
			return nextRank == 0
		}
		return !sameMarkerRanges(existing, incoming)
	default:
		if confidenceGreater(incoming.Confidence, existing.Confidence) {
			return true
		}
		if confidenceGreater(existing.Confidence, incoming.Confidence) {
			return false
		}
		return !sameMarkerRanges(existing, incoming)
	}
}

// AmbiguousIntroPair reports two separate intro ranges that could be the
// same opening shifted by a recap. Other kinds may occur alongside them.
// The pair alone is insufficient to decide which intro belongs to the file.
func AmbiguousIntroPair(segments []models.MarkerSegment) bool {
	var first, second *models.MarkerSegment
	for i := range segments {
		s := &segments[i]
		if s.Kind != models.MarkerSegmentIntro {
			continue
		}
		if second != nil || !s.Valid() {
			return false
		}
		if first == nil {
			first = s
		} else {
			second = s
		}
	}
	if second == nil {
		return false
	}
	if first.StartSeconds > second.StartSeconds {
		first, second = second, first
	}
	shift := second.StartSeconds - first.StartSeconds
	firstLength := first.EndSeconds - first.StartSeconds
	secondLength := second.EndSeconds - second.StartSeconds
	return first.EndSeconds < second.StartSeconds && shift >= 30 && shift <= maxLeadingRecapEnd && math.Abs(firstLength-secondLength) <= 1
}

// A chapter after a recap may be the source of the provider's late timing.
// Neither its confidence nor agreement with that timing verifies it.
func scannerBeatsProvider(local, provider SegmentPayload, chapters []models.MediaChapter) bool {
	if fromFileChapters(local) {
		if local.Algorithm != creditsChapterAlgorithm && local.Start != nil && LeadingRecapEnd(chapters, *local.Start) > 0 {
			return false
		}
		if confidenceGreater(local.Confidence, provider.Confidence) {
			return true
		}
	}
	if local.Start == nil || local.End == nil || local.Confidence == nil || *local.Confidence < minIntroEvidence {
		return false
	}
	if len(local.Ranges) != 0 && (len(local.Ranges) != 1 || local.Ranges[0].Kind != models.MarkerSegmentIntro) {
		return false
	}
	switch local.Algorithm {
	case ChromaprintRecapAlgorithm:
		// A provider may still report just the displaced chapter.
		if provider.Start != nil && provider.End != nil && len(provider.Ranges) <= 1 {
			shift := *provider.Start - *local.Start
			return shift >= 30 && shift <= maxLeadingRecapEnd && math.Abs((*provider.End-*local.End)-shift) <= 5
		}
	case "chromaprint:v5", "chromaprint:anchor:v5", ChromaprintDisplacedAlgorithm, ChromaprintDisplacedCopyAlgorithm,
		ChromaprintColdOpenAlgorithm, ChromaprintColdOpenSilenceAlgorithm, chapterAlgorithm, chapterSilenceAlgorithm:
	default:
		return false
	}
	if !AmbiguousIntroPair(provider.Ranges) {
		return false
	}
	for _, r := range provider.Ranges {
		if r.Kind != models.MarkerSegmentIntro {
			continue
		}
		overlap := min(*local.End, r.EndSeconds) - max(*local.Start, r.StartSeconds)
		if overlap >= 0.8*max(*local.End-*local.Start, r.EndSeconds-r.StartSeconds) {
			return true
		}
	}
	return false
}

// markerRangeTolerance is the largest bound difference that still counts as the
// same occurrence. Provider and detector timestamps are second-resolution but
// arrive through floats, so sub-half-second noise is not a change.
const markerRangeTolerance = 0.5

// sameMarkerRanges reports whether two payloads describe the same occurrences.
// A kind can occur several times, so an equal-confidence update is only
// redundant when every occurrence on one side has a counterpart on the other.
// Comparing just the first occurrence (the pre-multi-occurrence behavior, where
// the singular bounds were the whole answer) discarded corrections to any later
// range; comparing positionally after an exact-value sort paired the wrong
// occurrences whenever sub-tolerance noise reordered two starts, which reported
// a change for an equivalent set and could flip the legacy projection onto the
// other occurrence.
//
// Matching is greedy and tolerance-aware in both bounds, so it does not depend on
// input order at all. Greedy can report a difference where another pairing would
// have matched, which errs toward writing the row rather than skipping a real
// change.
func sameMarkerRanges(existing, incoming SegmentPayload) bool {
	existingRanges := markerRanges(existing)
	incomingRanges := markerRanges(incoming)
	if len(existingRanges) != len(incomingRanges) {
		return false
	}
	matched := make([]bool, len(incomingRanges))
	for _, want := range existingRanges {
		found := false
		for index, have := range incomingRanges {
			if matched[index] {
				continue
			}
			if math.Abs(want.StartSeconds-have.StartSeconds) > markerRangeTolerance ||
				math.Abs(want.EndSeconds-have.EndSeconds) > markerRangeTolerance {
				continue
			}
			matched[index] = true
			found = true
			break
		}
		if !found {
			return false
		}
	}
	return true
}

// markerRanges returns a payload's occurrences, treating singular bounds as a
// single occurrence so rows and callers written before multi-occurrence support
// stay comparable.
func markerRanges(payload SegmentPayload) []models.MarkerSegment {
	ranges := slices.Clone(payload.Ranges)
	if len(ranges) == 0 && payload.Start != nil && payload.End != nil {
		ranges = []models.MarkerSegment{{StartSeconds: *payload.Start, EndSeconds: *payload.End}}
	}
	return ranges
}

// seasonScoredFamilies are the scanner detectors whose results are rated
// against a whole season, each with the infixes its other results carry:
// Chromaprint intros refined by subtitles, placed from an anchor or corrected
// for a missing recap, and credits audio refined by video.
var seasonScoredFamilies = []struct {
	family string
	infix  []string
}{
	{"chromaprint:", []string{"dialogue:", "anchor:", "recap:", "displaced:", "displaced-copy:", "cold-open:", "cold-open-silence:"}}, //nolint:misspell // Persisted algorithm identifier.
	{"credits-audio:", []string{"video:"}},
}

// sameSeasonScoredVersion reports whether two scanner algorithms are results
// of one version of a season-scored detector, plain, refined, or placed from
// an anchor, whose result is recomputed from the whole season each time it is
// analyzed.
func sameSeasonScoredVersion(a, b string) bool {
	for _, f := range seasonScoredFamilies {
		version := func(algorithm string) (string, bool) {
			rest, ok := strings.CutPrefix(algorithm, f.family)
			if !ok {
				return "", false
			}
			for _, infix := range f.infix {
				rest = strings.TrimPrefix(rest, infix)
			}
			return rest, true
		}
		va, okA := version(a)
		vb, okB := version(b)
		if okA || okB {
			return okA && okB && va == vb
		}
	}
	return false
}

// fromFileChapters reports whether p is a local result placed from the file's
// own chapters. A copy from another version of the episode is not.
func fromFileChapters(p SegmentPayload) bool {
	if p.Source != models.MarkerSourceScanner {
		return false
	}
	switch p.Algorithm {
	case chapterAlgorithm, legacyChapterSilenceAlgorithm, chapterSilenceAlgorithm, creditsChapterAlgorithm:
		return true
	default:
		return false
	}
}

// The scanner needs to distinguish a removed chapter from a corrected
// copy on a file that never had an intro chapter of its own.
const (
	ChromaprintDisplacedAlgorithm       = "chromaprint:displaced:v5"
	ChromaprintDisplacedCopyAlgorithm   = "chromaprint:displaced-copy:v5"
	ChromaprintColdOpenAlgorithm        = "chromaprint:cold-open:v5"
	ChromaprintColdOpenSilenceAlgorithm = "chromaprint:cold-open-silence:v5"
)

// IsDisplacedIntro reports whether direct audio disproved a chapter or copy.
func IsDisplacedIntro(algorithm string) bool {
	return algorithm == ChromaprintDisplacedAlgorithm || algorithm == ChromaprintDisplacedCopyAlgorithm ||
		algorithm == ChromaprintColdOpenAlgorithm || algorithm == ChromaprintColdOpenSilenceAlgorithm
}

// Intro chapter detector identifiers, as local analysis persists them.
const (
	minIntroEvidence              = 0.65
	chapterAlgorithm              = "chapter:v1"
	chapterSilenceAlgorithm       = "chapter:silence:v2"
	legacyChapterSilenceAlgorithm = "chapter:silence:v1"
)

// Credits detector identifiers, as local analysis persists them.
const (
	creditsChapterAlgorithm          = "credits-chapter:v1"
	creditsVersionCopyAlgorithm      = "credits-version-copy:v1"
	creditsAudioVideoAlgorithm       = "credits-audio:video:v2"
	creditsAudioAlgorithm            = "credits-audio:v2" //nolint:gosec // G101: a detector identifier, not a credential.
	creditsVideoAlgorithm            = "credits-video:v2"
	legacyCreditsAudioVideoAlgorithm = "credits-audio:video:v1"
	legacyCreditsAudioAlgorithm      = "credits-audio:v1"
	legacyCreditsVideoAlgorithm      = "credits-video:v1"
)

// scannerAlgorithmPriority ranks local detector outputs. A superseded version
// ranks below its replacement so re-analysis can overwrite what it wrote.
func scannerAlgorithmPriority(algorithm string) int {
	switch algorithm {
	case ChromaprintRecapAlgorithm:
		// The season found the theme at the offset of a missing recap.
		return 45
	case chapterSilenceAlgorithm:
		return 40
	case chapterAlgorithm:
		return 30
	case legacyChapterSilenceAlgorithm: // Extended chapter ends too far; below chapter:v1.
		return 25
	case copiedIntroAlgorithm:
		return 24
	case "chromaprint:v5", "chromaprint:anchor:v5", ChromaprintDisplacedAlgorithm, ChromaprintDisplacedCopyAlgorithm,
		ChromaprintColdOpenAlgorithm, ChromaprintColdOpenSilenceAlgorithm:
		return 23
	case "chromaprint:dialogue:v4": //nolint:misspell // Persisted algorithm identifier.
		return 22
	case "chromaprint:v4":
		return 21
	case "chromaprint:dialogue:v3": //nolint:misspell // Persisted algorithm identifier.
		return 20
	case "chromaprint:v3":
		return 19
	case "chromaprint:dialogue:v2": //nolint:misspell // Persisted algorithm identifier.
		return 18
	case "chromaprint:v2":
		return 17
	case "chromaprint:dialogue:v1": //nolint:misspell // Persisted algorithm identifier.
		return 15
	case "chromaprint:v1":
		return 10
	// Credits detectors rank like their intro counterparts: chapters, then
	// version copies, then season-scored audio, then video alone. Every v2
	// detector outranks every v1 detector so re-analysis replaces stale v1
	// markers even when the winning signal changes.
	case creditsChapterAlgorithm:
		return 30
	case creditsVersionCopyAlgorithm:
		return 28
	case creditsAudioVideoAlgorithm:
		return 26
	case creditsAudioAlgorithm:
		return 25
	case creditsVideoAlgorithm:
		return 23
	case legacyCreditsAudioVideoAlgorithm:
		return 22
	case legacyCreditsAudioAlgorithm:
		return 21
	case legacyCreditsVideoAlgorithm:
		return 12
	default:
		return 0
	}
}

// MarkerUpdatePayload is the storage-agnostic shape produced from a provider
// Result. Repositories convert it into their concrete write column set. Source
// is the shared source class (online/scanner/manual/...); each SegmentPayload
// carries its own provider/confidence/algorithm so a merged multi-provider
// result records correct per-segment provenance.
type MarkerUpdatePayload struct {
	Intro              SegmentPayload
	Credits            SegmentPayload
	Recap              SegmentPayload
	Preview            SegmentPayload
	Source             string
	RefreshedProviders []string
}

// SummaryConfidence returns the highest per-segment confidence present, for the
// legacy shared markers_confidence column. Returns nil when no segment carries
// a confidence.
func (p MarkerUpdatePayload) SummaryConfidence() *float64 {
	var max float64
	found := false
	for _, s := range []SegmentPayload{p.Intro, p.Credits, p.Recap, p.Preview} {
		if s.Confidence != nil && (!found || *s.Confidence > max) {
			max = *s.Confidence
			found = true
		}
	}
	if !found {
		return nil
	}
	return &max
}

// SummarySource returns the highest-priority source class present in the
// per-segment payloads, using confidence as the tie-breaker. This keeps the
// legacy shared markers_source column coherent even when individual segment
// provenance differs.
func (p MarkerUpdatePayload) SummarySource() string {
	source := strings.TrimSpace(p.Source)
	confidence := p.SummaryConfidence()
	found := source != ""
	for _, s := range []SegmentPayload{p.Intro, p.Credits, p.Recap, p.Preview} {
		if !s.Present() || strings.TrimSpace(s.Source) == "" {
			continue
		}
		if !found ||
			models.MarkerSourcePriority(s.Source) > models.MarkerSourcePriority(source) ||
			(models.MarkerSourcePriority(s.Source) == models.MarkerSourcePriority(source) && confidenceGreater(s.Confidence, confidence)) {
			source = s.Source
			confidence = s.Confidence
			found = true
		}
	}
	return source
}

// BuildUpdatePayload converts a provider Result into the storage payload. Each
// marker maps to its segment with its own provenance: ProviderID/Algorithm fall
// back to the Result-level values (used for single-provider results), and the
// algorithm finally falls back to external:<source> so every write carries an
// algorithm tag. An absent answer maps to a tombstone, which a range of the
// same kind replaces.
func BuildUpdatePayload(result Result) MarkerUpdatePayload {
	payload := MarkerUpdatePayload{Source: result.SourceClass, RefreshedProviders: result.RefreshedProviders}
	for _, m := range result.Markers {
		start := m.Start.Seconds()
		end := m.End.Seconds()
		rangeValue := models.MarkerSegment{Kind: markerKindName(m.Kind), StartSeconds: start, EndSeconds: end}
		source := markerSource(m, result)
		if (!m.Absent && !rangeValue.Valid()) || (m.Absent && source == "") {
			continue
		}
		seg := SegmentPayload{
			Source:    source,
			Provider:  markerProvider(m, result),
			Algorithm: markerAlgorithm(m, result.Algorithm, source),
		}
		if !m.Absent {
			startPtr, endPtr := start, end
			seg.Start, seg.End = &startPtr, &endPtr
			seg.Ranges = []models.MarkerSegment{rangeValue}
		}
		if m.Confidence > 0 {
			conf := m.Confidence
			seg.Confidence = &conf
		}
		var target *SegmentPayload
		switch m.Kind {
		case MarkerKindIntro:
			target = &payload.Intro
		case MarkerKindCredits:
			target = &payload.Credits
		case MarkerKindRecap:
			target = &payload.Recap
		case MarkerKindPreview:
			target = &payload.Preview
		}
		switch {
		case target == nil || (m.Absent && target.Present()):
		case !target.Present():
			*target = seg
		default:
			target.Ranges = append(target.Ranges, rangeValue)
		}
	}
	for kind, segment := range map[string]*SegmentPayload{
		models.MarkerSegmentIntro: &payload.Intro, models.MarkerSegmentCredits: &payload.Credits,
		models.MarkerSegmentRecap: &payload.Recap, models.MarkerSegmentPreview: &payload.Preview,
	} {
		models.SortMarkerSegments(segment.Ranges)
		if singular := models.SingularMarkerSegment(kind, segment.Ranges); singular != nil {
			segment.Start, segment.End = &singular.StartSeconds, &singular.EndSeconds
		}
	}
	return payload
}

// ApplyResult projects a provider response onto a copy of the file. On-demand
// lookups use the same source precedence as persisted writes without changing
// the stored catalog row.
func ApplyResult(file *models.MediaFile, result Result) *models.MediaFile {
	if file == nil {
		return nil
	}
	next := *file
	byKind := segmentsByKind(file)
	payload := BuildUpdatePayload(result)
	incomingByKind := map[string]SegmentPayload{
		models.MarkerSegmentIntro:   payload.Intro,
		models.MarkerSegmentCredits: payload.Credits,
		models.MarkerSegmentRecap:   payload.Recap,
		models.MarkerSegmentPreview: payload.Preview,
	}
	now := time.Now().UTC()
	for _, target := range fileSegmentFields(&next) {
		existing := target.payload(file, byKind[target.kind])
		incoming := incomingByKind[target.kind]
		if target.kind == models.MarkerSegmentCredits {
			// Intro is projected first, so this checks against the intro
			// the projection is left with.
			incoming = placedCredits(incoming, &next)
		}
		if !incoming.Present() && !incoming.Absent() {
			if existing.Source != models.MarkerSourceManual && existing.Provider != nil && slices.Contains(result.RefreshedProviders, *existing.Provider) {
				delete(byKind, target.kind)
				target.clear()
			}
			continue
		}
		valid := true
		for _, segment := range incoming.Ranges {
			if file.Duration > 0 && segment.EndSeconds > float64(file.Duration)+1 {
				valid = false
			}
		}
		if !valid || !CanWriteMarkerUpdate(existing, incoming, file.Chapters) {
			continue
		}
		if incoming.Absent() {
			delete(byKind, target.kind)
		} else {
			byKind[target.kind] = incoming.Ranges
		}
		*target.start, *target.end = incoming.Start, incoming.End
		*target.source, *target.provider, *target.algorithm = &incoming.Source, incoming.Provider, &incoming.Algorithm
		*target.confidence, *target.detectedAt = incoming.Confidence, &now
	}
	setSegments(&next, byKind)
	summarizeSources(&next, file.MarkersSource, file.MarkersConfidence)
	return &next
}

// placedCredits drops the credits in incoming that fail
// CheckCreditsPlacement for file. Dropping them before precedence lets a
// refresh that returns only misplaced credits clear the provider's stored ones
// like any other withdrawn range. KeepPlaced keeps BuildUpdatePayload's
// sorted order, so the singular bounds name the end credits among those kept.
func placedCredits(incoming SegmentPayload, file *models.MediaFile) SegmentPayload {
	if incoming.Absent() {
		return incoming
	}
	kept := CreditsLimitsForFile(file).KeepPlaced(incoming.Ranges, float64(file.Duration), file.IntroEnd)
	if len(kept) == 0 {
		return SegmentPayload{}
	}
	incoming.Ranges = kept
	end := models.SingularMarkerSegment(models.MarkerSegmentCredits, kept)
	incoming.Start, incoming.End = &end.StartSeconds, &end.EndSeconds
	return incoming
}

func markerSource(m Marker, result Result) string {
	source := strings.TrimSpace(m.SourceClass)
	if source == "" {
		source = strings.TrimSpace(result.SourceClass)
	}
	return source
}

// markerProvider returns the per-marker provider, falling back to the
// Result-level provider (single-provider results), or nil when neither is set.
func markerProvider(m Marker, result Result) *string {
	provider := strings.TrimSpace(m.ProviderID)
	if provider == "" {
		provider = strings.TrimSpace(result.ProviderID)
	}
	if provider == "" {
		return nil
	}
	return &provider
}

// markerAlgorithm returns the per-marker algorithm, falling back to the
// already-resolved Result-level algorithm.
func markerAlgorithm(m Marker, resultAlgorithm, source string) string {
	if a := strings.TrimSpace(m.Algorithm); a != "" {
		return a
	}
	if strings.TrimSpace(resultAlgorithm) == "" && strings.TrimSpace(source) != "" {
		return "external:" + source
	}
	return resultAlgorithm
}

func confidenceGreater(a, b *float64) bool {
	if a == nil {
		return false
	}
	if b == nil {
		return true
	}
	return *a > *b
}
