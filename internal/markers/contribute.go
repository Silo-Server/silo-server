package markers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/logredact"
	"github.com/Silo-Server/silo-server/internal/models"
)

// OutcomeStatus values for a contribution attempt, in addition to the provider
// SubmissionStatus* values.
const (
	OutcomeStatusConflict    = "conflict"
	OutcomeStatusError       = "error"
	OutcomeStatusInvalid     = "invalid"
	OutcomeStatusRateLimited = "rate_limited"
	OutcomeStatusSkipped     = "skipped"
	contributionStatusClaim  = "submitting"
	contributionSubmitLimit  = 2 * time.Minute
	contributionClaimLease   = 15 * time.Minute
	contributionRecordLimit  = 5 * time.Second
	// contributionInvalidRecheck is how long a target the provider refused as
	// invalid stays claimed before one more attempt. The refusal usually
	// reflects the provider's catalog (a season TMDB does not list yet), which
	// can change without any local edit.
	contributionInvalidRecheck = 30 * 24 * time.Hour
)

// contributionInFlightReason is the skip reason for an amend target another
// worker's submission holds; the daily task sends the marker once that
// submission settles. contributionSupersededReason is the skip reason for a
// payload the file's current state no longer gives: a later save or
// detection replaced the marker, or the file's duration or IDs changed.
// contributionSplitPartReason tells an admin who asked to send the marker why
// it was not sent.
const (
	contributionInFlightReason   = "another submission for this item is in flight"
	contributionSupersededReason = "the file changed since this marker was read"
	contributionSplitPartReason  = "the file is one part of a split movie or episode, so markers on it do not apply to the whole title"
)

// ContributeOptions scopes a contribution run.
type ContributeOptions struct {
	// Provider restricts the run to a single provider id ("" = all enabled).
	Provider string
	// Segments restricts the run to specific kinds (nil = every present
	// segment and manual clear).
	Segments []MarkerKind
	// Auto marks a background run: a segment is only contributed when the
	// provider has contribute_auto_local enabled and the segment is a local
	// (scanner) intro or credits at or above the provider's confidence
	// threshold.
	Auto bool
	// Corrections marks the daily task's resend of manual markers: only a
	// manual marker is contributed, only to a provider that supports amend,
	// and only as a correction of an earlier submission for the file's segment
	// (see ContributionRow.Correction).
	Corrections bool
	// Manual marks the daily task's resend of a manual marker to a provider
	// that does not support amend, so no correction can carry it: only a
	// manual marker is contributed, and the file is only offered while the
	// provider's claim on it is still owed
	// (ContributionStore.CandidateFailedManualSubmissions).
	Manual bool
}

// ContributionOutcome is the per (provider, segment) result of a run.
type ContributionOutcome struct {
	Provider     string
	Segment      MarkerKind
	Status       string // pending | accepted | rejected | conflict | invalid | error | rate_limited | skipped
	SubmissionID string
	Reason       string // skip reason or error message
	RetryAfter   time.Duration
}

// providerConfigReader is the read surface ContributionService needs from the
// provider config store (satisfied by *ProviderConfigStore). Load reads the
// stored rows, so a node that missed the change event for a sharing opt-out
// saved elsewhere does not share on its cached flags.
type providerConfigReader interface {
	Load(ctx context.Context) (map[string]ProviderConfig, error)
}

// contributionRecorder is the audit surface ContributionService needs
// (satisfied by *ContributionStore).
type contributionRecorder interface {
	Claim(ctx context.Context, row ContributionRow, staleAfter time.Duration) (ContributionClaim, bool, error)
	Record(ctx context.Context, row ContributionRow) error
}

// ContributionService submits a file's eligible markers to enabled submitter
// providers, idempotently and audited. Both the on-demand admin path and the
// daily auto-submission task funnel through ContributeFile.
type ContributionService struct {
	registry *Registry
	resolver ExternalIDResolver
	config   providerConfigReader
	store    contributionRecorder
	logger   *slog.Logger
}

// NewContributionService constructs the service.
func NewContributionService(registry *Registry, resolver ExternalIDResolver, config providerConfigReader, store contributionRecorder, logger *slog.Logger) *ContributionService {
	if logger == nil {
		logger = slog.Default()
	}
	return &ContributionService{registry: registry, resolver: resolver, config: config, store: store, logger: logger}
}

type segmentData struct {
	kind       MarkerKind
	name       string
	start      *float64
	end        *float64
	source     *string
	confidence *float64
	algorithm  *string
}

func fileSegments(file *models.MediaFile) []segmentData {
	return []segmentData{
		{MarkerKindIntro, models.MarkerSegmentIntro, file.IntroStart, file.IntroEnd, file.IntroMarkersSource, file.IntroMarkersConfidence, file.IntroMarkersAlgorithm},
		{MarkerKindCredits, models.MarkerSegmentCredits, file.CreditsStart, file.CreditsEnd, file.CreditsMarkersSource, file.CreditsMarkersConfidence, file.CreditsMarkersAlgorithm},
		{MarkerKindRecap, models.MarkerSegmentRecap, file.RecapStart, file.RecapEnd, file.RecapMarkersSource, file.RecapMarkersConfidence, file.RecapMarkersAlgorithm},
		{MarkerKindPreview, models.MarkerSegmentPreview, file.PreviewStart, file.PreviewEnd, file.PreviewMarkersSource, file.PreviewMarkersConfidence, file.PreviewMarkersAlgorithm},
	}
}

// Manual marker algorithms. A manual save stores ManualWithheldAlgorithm
// instead of ManualAlgorithm for a kind that may repeat a provider's marker
// (KeepsProviderMarker). No contribution path ever sends such a marker, to any
// provider; everything else treats the two alike.
const (
	ManualAlgorithm         = "manual:v1"
	ManualWithheldAlgorithm = "manual:withheld:v1"
)

// manualKeepTolerance is how far, in seconds, each bound of a manual save may
// move from a marker and still count as keeping it.
const manualKeepTolerance = 1.0

// KeepsProviderMarker reports whether a manual save of kind from start to end
// keeps a provider's marker: shown, the file as the user saw it before the
// save, held an online or plugin marker of kind, or a manual one an earlier
// save withheld, and neither bound moved by more than a second from any of
// its occurrences (models.EffectiveMarkerSegments).
func KeepsProviderMarker(shown *models.MediaFile, kind MarkerKind, start, end float64) bool {
	if shown == nil {
		return false
	}
	for _, seg := range fileSegments(shown) {
		if seg.kind != kind || seg.source == nil {
			continue
		}
		fromProvider := *seg.source == models.MarkerSourceOnline || *seg.source == models.MarkerSourcePlugin ||
			(seg.algorithm != nil && *seg.algorithm == ManualWithheldAlgorithm)
		return fromProvider && slices.ContainsFunc(models.EffectiveMarkerSegments(shown), func(o models.MarkerSegment) bool {
			return o.Kind == seg.name && math.Abs(o.StartSeconds-start) <= manualKeepTolerance && math.Abs(o.EndSeconds-end) <= manualKeepTolerance
		})
	}
	return false
}

// HoldsSharedManualMarker reports whether file holds a manual marker of kind
// with algorithm ManualAlgorithm. No online or plugin marker replaces it
// (CanWriteMarkerUpdate), so a player is shown the stored kind whatever an
// on-demand lookup returns. A withheld marker or a manual clear does not
// count: a player that loaded the file before the save that wrote one may
// still show a provider's marker. With on-demand lookups every save over
// anything else is withheld, so the kind can only hold a ManualAlgorithm
// marker now if it held one when any open editor loaded the file.
func HoldsSharedManualMarker(file *models.MediaFile, kind MarkerKind) bool {
	if file == nil {
		return false
	}
	for _, seg := range fileSegments(file) {
		if seg.kind == kind {
			return seg.start != nil && seg.end != nil && seg.source != nil && *seg.source == models.MarkerSourceManual &&
				seg.algorithm != nil && *seg.algorithm == ManualAlgorithm
		}
	}
	return false
}

// KeepsProviderAbsence reports whether a manual clear of kind repeats a
// provider's answer that the file has none of it: shown, the file as the user
// saw it before the clear, held an online or plugin tombstone of kind, or a
// manual clear an earlier save withheld. A manual save stores
// ManualWithheldAlgorithm on such a clear, as on a marker KeepsProviderMarker
// matches.
func KeepsProviderAbsence(shown *models.MediaFile, kind MarkerKind) bool {
	if shown == nil {
		return false
	}
	for _, seg := range fileSegments(shown) {
		if seg.kind != kind || seg.start != nil || seg.end != nil || seg.source == nil {
			continue
		}
		return *seg.source == models.MarkerSourceOnline || *seg.source == models.MarkerSourcePlugin ||
			(seg.algorithm != nil && *seg.algorithm == ManualWithheldAlgorithm)
	}
	return false
}

// AutoContributedKinds lists the local segment kinds automatic contribution
// shares, in the order a run shares them. The scanner detects intros and
// credits; intros go first so a backlog of credits never holds back a new
// episode's intro when a provider's daily limit ends the run.
func AutoContributedKinds() []MarkerKind {
	return []MarkerKind{MarkerKindIntro, MarkerKindCredits}
}

func autoContributedKind(kind MarkerKind) bool {
	return slices.Contains(AutoContributedKinds(), kind)
}

const copiedIntroAlgorithm = "episode-version-copy:v1"

var introChapterAlgorithms = []string{chapterAlgorithm, legacyChapterSilenceAlgorithm, chapterSilenceAlgorithm}

// A stored chapter may predate the check for a recap missing from the
// file. A version copy does not retain its source's chapters, so there's
// no way to check that copy. Keep both out of automatic sharing even if
// the provider accepts their confidence. See localMarkerCandidateSQL.
func unverifiedIntro(file *models.MediaFile, seg segmentData) bool {
	if seg.kind != MarkerKindIntro || seg.algorithm == nil {
		return false
	}
	return *seg.algorithm == copiedIntroAlgorithm ||
		(slices.Contains(introChapterAlgorithms, *seg.algorithm) && LeadingRecapEnd(file.Chapters, *seg.start) > 0)
}

func (s *ContributionService) submitters() []Submitter {
	if s == nil || s.registry == nil {
		return nil
	}
	var out []Submitter
	for _, p := range s.registry.Providers() {
		if sub, ok := p.(Submitter); ok {
			out = append(out, sub)
		}
	}
	return out
}

// AutoContributors lists the registered submitters that share local markers
// automatically, with the settings ContributeFile applies to an automatic run.
// It reads the stored provider config; a failed read lists none.
func (s *ContributionService) AutoContributors(ctx context.Context) ([]AutoContributor, error) {
	if s == nil || s.config == nil {
		return nil, nil
	}
	configs, err := s.config.Load(ctx)
	if err != nil {
		return nil, err
	}
	var out []AutoContributor
	for _, sub := range s.submitters() {
		cfg, ok := configs[sub.ID()]
		if !ok || !cfg.ContributeEnabled || !cfg.ContributeAutoLocal {
			continue
		}
		reqs := submissionRequirements(sub)
		out = append(out, AutoContributor{
			Provider:            sub.ID(),
			MinConfidence:       cfg.ContributeMinConfidence,
			RequiredExternalIDs: reqs.RequiredExternalIDs,
			SupportsAmend:       reqs.SupportsAmend,
		})
	}
	return out, nil
}

// AmendContributors lists the registered submitters with contribution enabled
// that support amend. The daily task resends manual corrections to them
// whether or not they share local markers automatically. It reads the stored
// provider config; a failed read lists none.
func (s *ContributionService) AmendContributors(ctx context.Context) ([]AmendContributor, error) {
	if s == nil || s.config == nil {
		return nil, nil
	}
	configs, err := s.config.Load(ctx)
	if err != nil {
		return nil, err
	}
	var out []AmendContributor
	for _, sub := range s.submitters() {
		cfg, ok := configs[sub.ID()]
		if !ok || !cfg.ContributeEnabled {
			continue
		}
		if reqs := submissionRequirements(sub); reqs.SupportsAmend {
			out = append(out, AmendContributor{Provider: sub.ID(), SupportsAbsent: reqs.SupportsAbsent})
		}
	}
	return out, nil
}

// FailedSubmissionContributors lists the registered submitters with
// contribution enabled that take a manual marker but support no amend. A save
// sends such a provider the marker once, and the corrections pass cannot
// resend it, so a submission it refused as retryable is the daily task's to
// repeat (CandidateFailedManualSubmissions). It reads the stored provider
// config; a failed read lists none.
func (s *ContributionService) FailedSubmissionContributors(ctx context.Context) ([]FailedSubmissionContributor, error) {
	if s == nil || s.config == nil {
		return nil, nil
	}
	configs, err := s.config.Load(ctx)
	if err != nil {
		return nil, err
	}
	var out []FailedSubmissionContributor
	for _, sub := range s.submitters() {
		cfg, ok := configs[sub.ID()]
		if !ok || !cfg.ContributeEnabled {
			continue
		}
		if reqs := submissionRequirements(sub); !reqs.SupportsAmend {
			out = append(out, FailedSubmissionContributor{Provider: sub.ID(), SupportsAbsent: reqs.SupportsAbsent})
		}
	}
	return out, nil
}

// ContributeFile submits the file's eligible markers and returns one outcome
// per (provider, segment) attempted (including explicit skips). It reads the
// stored provider config for each call, so an opt-out saved on another node
// applies to the next save or file even if this node missed its change event;
// a failed read shares nothing.
func (s *ContributionService) ContributeFile(ctx context.Context, file *models.MediaFile, opts ContributeOptions) ([]ContributionOutcome, error) {
	if s == nil || file == nil || s.registry == nil || s.resolver == nil || s.config == nil || s.store == nil {
		return nil, nil
	}
	ids, err := s.resolver.ResolveForFile(ctx, file)
	if err != nil {
		return nil, errors.New(submissionErrorText(err))
	}
	if !ids.HasAnyID() {
		return nil, nil
	}
	configs, err := s.config.Load(ctx)
	if err != nil {
		return nil, fmt.Errorf("load marker sharing settings: %w", err)
	}

	want := func(k MarkerKind) bool {
		if len(opts.Segments) == 0 {
			return true
		}
		for _, kind := range opts.Segments {
			if kind == k {
				return true
			}
		}
		return false
	}

	var outcomes []ContributionOutcome
	for _, sub := range s.submitters() {
		providerID := sub.ID()
		if opts.Provider != "" && opts.Provider != providerID {
			continue
		}
		cfg, ok := configs[providerID]
		if !ok || !cfg.ContributeEnabled {
			continue
		}
		for _, seg := range fileSegments(file) {
			if !want(seg.kind) {
				continue
			}
			if outcome, attempted := s.contributeSegment(ctx, sub, providerID, cfg, file, ids, seg, opts); attempted {
				outcomes = append(outcomes, outcome)
				if outcome.Status == OutcomeStatusRateLimited {
					return outcomes, nil
				}
			}
		}
	}
	return outcomes, nil
}

// urlInText matches a URL token of any scheme (postgres://, HTTPS://) inside
// free text, stopping at whitespace or surrounding quote/markup delimiters.
// Unparseable URLs fail closed.
var urlInText = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s'"<>]+`)

// authSchemeInText matches the word after an HTTP auth scheme word. That word
// is always masked unless it is one of authSchemeProse, a fixed list of words
// that cannot be credentials, so "basic authentication required" keeps its
// noun while any token, however short or plain, fails closed. A quoted value
// is masked whole, spaces and all; an unterminated quote masks to the end.
var authSchemeInText = regexp.MustCompile(`(?i)\b(bearer|basic)(\s+)(?:[\\]*"((?:\\.|[^"\\])*)"?|[\\]*'((?:\\.|[^'\\])*)'?|([^\s"',;]+))`)

var authSchemeProse = func() map[string]bool {
	words := map[string]bool{}
	for _, w := range strings.Fields("auth authentication authorization credential credentials header realm scheme token") {
		words[w] = true
	}
	return words
}()

// keyValueInText matches a key followed by ":" or "=" and its value, as in
// "api_key=abc" or `"x-api-key": "abc"`. Whether the key names a secret is
// delegated to submissionSecretKey, which follows the shared secret markers.
var keyValueInText = regexp.MustCompile(`([\w.-]+)("?\s*[:=]\s*"?)([^\s"',]+)`)

// quotedKeyValueInText matches a key and its single- or double-quoted value,
// as in "api_key='abc'" or `password="two words"`. keyValueInText alone would
// stop a quoted value at its first space or miss a single-quoted one. An
// unterminated quote runs to the end.
var quotedKeyValueInText = regexp.MustCompile(`([\w.-]+)("?\s*[:=]\s*)(?:"((?:\\.|[^"\\])*)"?|'((?:\\.|[^'\\])*)'?)`)

// submissionErrorText is a provider error's message safe to log and store.
// URL errors are sanitized structurally; in other error text (gRPC status
// text from a plugin, say) a quoted URL loses its query, fragment and
// userinfo, and auth-scheme or key=value secrets are masked. It is best
// effort over free text, not a guarantee: a bare secret with no key and no
// auth scheme ("invalid token sk-abc") is left as is, since masking every
// word after "token" would also eat ordinary diagnostics. Also unmasked: a
// scheme-relative URL ("//user:pass@host"), and the tail of a quoted query
// value containing a space or quote, which ends the URL match.
func submissionErrorText(err error) string {
	msg := logredact.SanitizeURLError(err).Error()
	// Mask labeled secrets before a URL can encode adjacent diagnostic text.
	msg = maskKeyValueSecrets(msg)
	msg = urlInText.ReplaceAllStringFunc(msg, logredact.SanitizeURL)
	msg = authSchemeInText.ReplaceAllStringFunc(msg, func(match string) string {
		m := authSchemeInText.FindStringSubmatch(match)
		if quote := match[len(m[1])+len(m[2])]; quote == '"' || quote == '\'' {
			// Quoted: the whole value is the credential, with no prose exemption.
			if m[3] == logredact.Placeholder || m[4] == logredact.Placeholder {
				return match
			}
			return m[1] + m[2] + string(quote) + logredact.Placeholder + string(quote)
		}
		if m[5] == logredact.Placeholder || authSchemeProse[strings.ToLower(m[5])] {
			return match
		}
		return m[1] + m[2] + logredact.Placeholder
	})
	return maskKeyValueSecrets(msg)
}

// Encoded JSON keys cannot be safely delimited by the ordinary quoted-value
// matcher. Keep context through the first encoded secret key and omit the rest.
var escapedKeyInText = regexp.MustCompile(`([\w.-]+)([\\]+"\s*[:=]\s*)`)

// A cookie header contains multiple credentials, so omit its whole value.
var cookieInText = regexp.MustCompile(`(?im)(\b(?:set-cookie|cookie)\s*[:=]\s*)[^\r\n]*`)

func submissionSecretKey(key string) bool {
	key = strings.ReplaceAll(key, "-", "_")
	return logredact.SecretKey(key) || strings.Contains(strings.ToLower(key), "passwd")
}

// maskKeyValueSecrets masks the values of secret-named key=value pairs. The
// value of a pair whose key is not secret is scanned again, as it can hold an
// assignment of its own: gRPC renders a status as "desc = api_key=...", where
// the outer pair's value is the inner one.
func maskKeyValueSecrets(msg string) string {
	msg = cookieInText.ReplaceAllString(msg, "${1}"+logredact.Placeholder)
	for _, m := range escapedKeyInText.FindAllStringSubmatchIndex(msg, -1) {
		if submissionSecretKey(msg[m[2]:m[3]]) {
			msg = msg[:m[1]] + logredact.Placeholder
			break
		}
	}
	// A secret's quoted value is masked whole first, quotes kept. Another
	// pair's quoted value is scanned in place, since this match consumes it
	// and the pass below would only see up to its first inner quote:
	// desc="api_key='...' rejected".
	msg = quotedKeyValueInText.ReplaceAllStringFunc(msg, func(pair string) string {
		m := quotedKeyValueInText.FindStringSubmatchIndex(pair)
		if !submissionSecretKey(pair[m[2]:m[3]]) {
			valueStart, valueEnd := m[6], m[7]
			if valueStart < 0 {
				valueStart, valueEnd = m[8], m[9]
			}
			return pair[:valueStart] + maskKeyValueSecrets(pair[valueStart:valueEnd]) + pair[valueEnd:]
		}
		quote := pair[m[5]]
		return pair[:m[5]] + string(quote) + logredact.Placeholder + string(quote)
	})
	return keyValueInText.ReplaceAllStringFunc(msg, func(pair string) string {
		m := keyValueInText.FindStringSubmatch(pair)
		// Header-style names ("x-api-key") use hyphens where SecretKey's
		// markers use underscores.
		if !submissionSecretKey(m[1]) {
			return m[1] + m[2] + maskKeyValueSecrets(m[3])
		}
		// "Authorization: Bearer [REDACTED]": the scheme word is not the
		// secret, and the pass above already masked what follows it.
		if strings.EqualFold(m[3], "bearer") || strings.EqualFold(m[3], "basic") {
			return pair
		}
		return m[1] + m[2] + logredact.Placeholder
	})
}

func (s *ContributionService) contributeSegment(
	ctx context.Context,
	sub Submitter,
	providerID string,
	cfg ProviderConfig,
	file *models.MediaFile,
	ids ExternalIDs,
	seg segmentData,
	opts ContributeOptions,
) (ContributionOutcome, bool) {
	source := ""
	if seg.source != nil {
		source = *seg.source
	}
	// A manual clear says the item has no segment of the kind, and goes to
	// providers that accept that. A detector that found nothing is no
	// evidence of absence, and stores no clear.
	absent := seg.start == nil && seg.end == nil && source == models.MarkerSourceManual
	reqs := submissionRequirements(sub)
	if absent && !reqs.SupportsAbsent {
		return ContributionOutcome{}, false
	}
	if !absent && (seg.start == nil || seg.end == nil) {
		return ContributionOutcome{}, false
	}
	// Only ever contribute our own data; never round-trip online markers.
	if source != models.MarkerSourceScanner && source != models.MarkerSourceManual {
		return ContributionOutcome{}, false
	}
	// Nor a manual marker that may repeat a provider's.
	if seg.algorithm != nil && *seg.algorithm == ManualWithheldAlgorithm {
		return ContributionOutcome{}, false
	}
	if opts.Corrections && (source != models.MarkerSourceManual || !reqs.SupportsAmend) {
		return ContributionOutcome{}, false
	}
	// A manual resend is for a provider no correction can carry; an amend
	// provider's corrections pass owns its markers.
	if opts.Manual && (source != models.MarkerSourceManual || reqs.SupportsAmend) {
		return ContributionOutcome{}, false
	}
	if opts.Auto {
		if !cfg.ContributeAutoLocal || source != models.MarkerSourceScanner || !autoContributedKind(seg.kind) {
			return ContributionOutcome{}, false
		}
		confidence := 0.0
		if seg.confidence != nil {
			confidence = *seg.confidence
		}
		if confidence < cfg.ContributeMinConfidence || unverifiedIntro(file, seg) {
			return ContributionOutcome{}, false
		}
	}
	if missing := missingRequiredExternalIDs(sub, ids); len(missing) > 0 {
		return ContributionOutcome{
			Provider: providerID,
			Segment:  seg.kind,
			Status:   OutcomeStatusSkipped,
			Reason:   strings.Join(missing, ",") + " id required",
		}, true
	}
	// Providers key episodes by show plus season and episode number, so an
	// unnumbered episode has no submittable target. Season 0 holds specials.
	if ids.Kind == ItemKindEpisode && (ids.SeasonNumber < 0 || ids.EpisodeNumber <= 0) {
		return ContributionOutcome{
			Provider: providerID,
			Segment:  seg.kind,
			Status:   OutcomeStatusSkipped,
			Reason:   "season and episode numbers required",
		}, true
	}

	row := newContributionRow(sub, file, ids, seg, source)
	row.Correction = opts.Corrections
	claim, claimed, err := s.store.Claim(ctx, row, contributionClaimLease)
	if errors.Is(err, errContributionNotCorrection) {
		return ContributionOutcome{}, false
	}
	if errors.Is(err, errContributionInFlight) {
		return ContributionOutcome{Provider: providerID, Segment: seg.kind, Status: OutcomeStatusSkipped, Reason: contributionInFlightReason}, true
	}
	if errors.Is(err, errContributionSplitPart) {
		return ContributionOutcome{Provider: providerID, Segment: seg.kind, Status: OutcomeStatusSkipped, Reason: contributionSplitPartReason}, true
	}
	if errors.Is(err, errContributionSuperseded) {
		return ContributionOutcome{Provider: providerID, Segment: seg.kind, Status: OutcomeStatusSkipped, Reason: contributionSupersededReason}, true
	}
	if err != nil {
		// Reason reaches the task error; a store error can quote a DSN.
		return ContributionOutcome{Provider: providerID, Segment: seg.kind, Status: OutcomeStatusError, Reason: submissionErrorText(err)}, true
	}
	if !claimed {
		return ContributionOutcome{Provider: providerID, Segment: seg.kind, Status: OutcomeStatusSkipped, Reason: "already submitted for this item"}, true
	}
	row.ID = claim.ID
	row.ClaimToken = claim.Token

	algorithm, confidence := row.Algorithm, 0.0
	if seg.confidence != nil {
		confidence = *seg.confidence
	}
	if absent {
		// A clear saved before clears carried provenance has none.
		algorithm, confidence = ManualAlgorithm, 1
	}
	req := SubmissionRequest{
		Kind:               ids.Kind,
		ExternalIDs:        ids.AsRequestMap(),
		SeasonNumber:       ids.SeasonNumber,
		EpisodeNumber:      ids.EpisodeNumber,
		EpisodeExternalIDs: ids.Episode.AsRequestMap(),
		EpisodeNumbering:   ids.EpisodeNumbering,
		EpisodeTitle:       ids.EpisodeTitle,
		Segment:            seg.kind,
		Duration:           time.Duration(file.Duration) * time.Second,
		FileHash:           file.FileHash,
		FileSize:           file.FileSize,
		Source:             source,
		Algorithm:          algorithm,
		Confidence:         confidence,
		Absent:             absent,
	}
	if !absent {
		req.Start = new(time.Duration(*seg.start * float64(time.Second)))
		req.End = new(time.Duration(*seg.end * float64(time.Second)))
	}

	submitCtx, cancel := context.WithTimeout(ctx, contributionSubmitLimit)
	result, err := sub.SubmitMarker(submitCtx, req)
	cancel()
	if err != nil {
		// Sanitized once here: the message is stored on the contribution
		// row, returned as the outcome's Reason (which the task can surface
		// as its own error) and logged below.
		msg := submissionErrorText(err)
		row.Error = &msg
		var conflict *SubmissionConflictError
		var invalid *SubmissionInvalidError
		switch {
		case errors.As(err, &conflict) && conflict != nil:
			row.Status = OutcomeStatusConflict
			if conflict.HTTPStatus > 0 {
				status := conflict.HTTPStatus
				row.HTTPStatus = &status
			}
		case errors.As(err, &invalid) && invalid != nil:
			row.Status = OutcomeStatusInvalid
			if invalid.HTTPStatus > 0 {
				status := invalid.HTTPStatus
				row.HTTPStatus = &status
			}
		default:
			row.Status = OutcomeStatusError
		}
		if row.Status != OutcomeStatusConflict {
			s.logger.WarnContext(ctx, "marker submission failed", "file_id", row.MediaFileID, "provider", providerID, "segment", seg.kind, "error", msg)
		}
		s.recordContribution(ctx, row)
		if row.Status == OutcomeStatusConflict || row.Status == OutcomeStatusInvalid {
			return ContributionOutcome{Provider: providerID, Segment: seg.kind, Status: row.Status, Reason: msg}, true
		}
		if after, ok := RetryAfter(err); ok {
			return ContributionOutcome{Provider: providerID, Segment: seg.kind, Status: OutcomeStatusRateLimited, Reason: msg, RetryAfter: after}, true
		}
		return ContributionOutcome{Provider: providerID, Segment: seg.kind, Status: OutcomeStatusError, Reason: msg}, true
	}

	row.Status = result.Status
	if row.Status == "" {
		row.Status = SubmissionStatusPending
	}
	if result.ID != "" {
		id := result.ID
		row.SubmissionID = &id
	}
	s.recordContribution(ctx, row)
	return ContributionOutcome{Provider: providerID, Segment: seg.kind, Status: row.Status, SubmissionID: result.ID}, true
}

// newContributionRow is the claim row for submitting seg's marker, from
// source, to sub. An amend provider replaces this file's earlier submission,
// so the file alone is its target (amendTargetKey), and its hash covers
// everything the request identifies the episode and the file's bytes by, a
// new detection version, and a rescored confidence, each a change worth
// sending. currentAmendHashSQL
// derives the same amend hash in SQL, and CandidateLocalMarkerFiles the same
// keys.
func newContributionRow(sub Submitter, file *models.MediaFile, ids ExternalIDs, seg segmentData, source string) ContributionRow {
	reqs := submissionRequirements(sub)
	// A manual clear carries no times.
	var startMs, endMs *int64
	if seg.start != nil && seg.end != nil {
		startMs, endMs = new(int64(*seg.start*1000)), new(int64(*seg.end*1000))
	}
	durMs := int64(file.Duration) * 1000
	algorithm := ""
	if seg.algorithm != nil {
		algorithm = *seg.algorithm
	}
	// The detector is part of the row's identity as it is part of the target:
	// the same item, segment and bounds found by a new detector is a different
	// submission, and the unique (file, provider, kind, content_hash) key must
	// let it in. An amend row already hashes it, from currentAmendHashSQL's own
	// order.
	hashParts := contributionTargetParts(ids)
	if !reqs.SupportsAmend {
		hashParts = append(hashParts, algorithm)
	}
	targetKey := contributionTargetKey(ids, reqs.RequiredExternalIDs, algorithm)
	if reqs.SupportsAmend {
		hashParts = append(hashParts,
			ids.Episode.TmdbID, ids.Episode.ImdbID, ids.Episode.TvdbID, ids.EpisodeNumbering,
			file.FileHash, strconv.FormatInt(file.FileSize, 10),
			source, algorithm, confidenceHashPart(seg.confidence))
		targetKey = amendTargetKey(file.ID)
	}
	return ContributionRow{
		MediaFileID:      file.ID,
		Provider:         sub.ID(),
		SegmentKind:      seg.name,
		Source:           source,
		SubmittedStartMs: startMs,
		SubmittedEndMs:   endMs,
		VideoDurationMs:  &durMs,
		ContentHash:      ContentHash(seg.name, startMs, endMs, &durMs, hashParts...),
		TargetKey:        targetKey,
		Status:           contributionStatusClaim,
		Amend:            reqs.SupportsAmend,
		Algorithm:        algorithm,
	}
}

func (s *ContributionService) recordContribution(ctx context.Context, row ContributionRow) {
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), contributionRecordLimit)
	defer cancel()
	if err := s.store.Record(recordCtx, row); err != nil {
		s.logger.WarnContext(recordCtx, "record contribution failed", "file_id", row.MediaFileID, "provider", row.Provider, "segment", row.SegmentKind, "status", row.Status, "error", err)
	}
}

func contributionTargetParts(ids ExternalIDs) []string {
	return []string{
		itemTypeName(ids.Kind),
		ids.TmdbID,
		ids.ImdbID,
		ids.TvdbID,
		intPart(ids.SeasonNumber),
		intPart(ids.EpisodeNumber),
	}
}

// amendTargetKey is the target of every claim an amend provider holds for a
// file's segment. It names no external ID, so a claim taken before a metadata
// change still holds the target and serializes the next submission behind it.
func amendTargetKey(fileID int) string {
	return "file:" + strconv.Itoa(fileID)
}

// contributionTargetKey names the provider-side item and detector a segment is
// submitted against, independent of the submitted times. Most providers accept
// one submission per account for each item and segment and offer no way to
// amend it, so an active claim on this key blocks every later payload for the
// same item. The detector belongs to the key because a changed one carries
// different timings: a marker chromaprint:v5 found again is a submission the
// provider has not seen, while a re-analysis that lands on the same detector
// (same times, a new confidence) is not. A provider that supports amend uses
// amendTargetKey instead.
//
// The item is identified by the first external ID the provider keys
// submissions by, or else by TMDB, TVDB, then IMDb. The candidate query
// derives the same key in SQL; the migration that introduced the column
// derived only the second form.
func contributionTargetKey(ids ExternalIDs, keyedBy []string, algorithm string) string {
	id := ""
	values := ids.AsRequestMap()
	for _, key := range append(append([]string(nil), keyedBy...), ExternalIDKeyTMDB, ExternalIDKeyTVDB, ExternalIDKeyIMDB) {
		if value := strings.TrimSpace(values[key]); value != "" {
			id = key + ":" + value
			break
		}
	}
	return strings.Join([]string{itemTypeName(ids.Kind), id, strconv.Itoa(ids.SeasonNumber), strconv.Itoa(ids.EpisodeNumber), algorithm}, "|")
}

// submissionRequirements returns what the provider declares, or nothing for a
// provider without requirements. Its required IDs are the ones it keys
// submissions by.
func submissionRequirements(sub Submitter) SubmissionRequirements {
	provider, ok := sub.(SubmissionRequirementProvider)
	if !ok {
		return SubmissionRequirements{}
	}
	return provider.SubmissionRequirements()
}

func intPart(v int) string {
	if v == 0 {
		return ""
	}
	return strconv.Itoa(v)
}

func missingRequiredExternalIDs(sub Submitter, ids ExternalIDs) []string {
	required := submissionRequirements(sub).RequiredExternalIDs
	if len(required) == 0 {
		return nil
	}
	values := ids.AsRequestMap()
	var missing []string
	for _, key := range required {
		if strings.TrimSpace(values[key]) == "" {
			missing = append(missing, key)
		}
	}
	return missing
}
