package handlers

import (
	"cmp"
	"context"
	"log/slog"
	"net/http"
	"slices"
	"time"
	"unicode/utf8"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/logredact"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/playback/connectionstore"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

// connectionDeviceV3 is the X-Silo-Device-Id a connection observation is kept
// under. A value that is not valid UTF-8 cannot be stored, so it is no device
// identity: the request neither records nor applies a limit.
func connectionDeviceV3(header string) string {
	device := clampHeaderValue(header, 128)
	if !utf8.ValidString(device) {
		return ""
	}
	return device
}

func (h *PlaybackHandler) PlaybackConnection(ctx context.Context, device string, reset bool) (connectionstore.State, error) {
	device = connectionDeviceV3(device)
	key, label := connectionstore.Key(ctx, h.JWTSecret, connectionstore.ClassRegular, "")
	state := connectionstore.State{Connection: label}
	if reset {
		return state, h.Connections.Clear(ctx, apimw.GetUserID(ctx), device, key)
	}
	c, err := h.Connections.Connection(ctx, apimw.GetUserID(ctx), device, key)
	if err != nil || c == nil {
		return state, err
	}
	state.Probe, state.PlaybackSample, state.LearnedLimit = c.Probe, c.PlaybackSample, c.LearnedLimit
	// Both readings are returned for display whatever their age; only those
	// within the reading lifetime count toward the budget and retest schedule.
	settings := h.playbackConfig()
	probe, sample := h.currentReadings(state.Probe, state.PlaybackSample)
	state.AutoBudgetKbps = connectionstore.Budget(probe, sample, state.LearnedLimit, requestBitrateCapV3(ctx))
	state.RetestAfter = connectionstore.RetestAfter(probe, state.LearnedLimit, h.bandwidthProbeTargetKbps(ctx), !settings.AutomaticBandwidthProbeOff)
	return state, nil
}

// currentReadings keeps the readings younger than the reading lifetime.
func (h *PlaybackHandler) currentReadings(probe *connectionstore.Probe, sample *connectionstore.Sample) (*connectionstore.Probe, *connectionstore.Sample) {
	maxAge := h.playbackConfig().BandwidthProbeMaxAge()
	if probe != nil && time.Since(probe.MeasuredAt) > maxAge {
		probe = nil
	}
	if sample != nil && time.Since(sample.MeasuredAt) > maxAge {
		sample = nil
	}
	return probe, sample
}

// applyConnectionReading gives an Auto request without an estimate the
// connection's current reading as a probe estimate, so a client that starts
// before it has read its reading still plans under it. On a regular connection
// that is the reading GET /api/v2/playback/connection reports; on a direct
// connection a sample alone gives none (see connectionstore.PlanningReading).
// Call it only for the request the client sent; a seek replay keeps the stored
// request. A request that ignores the learned limit gets none, because a Cast
// start sends ignore and no estimate on purpose: the sender's reading is not
// the receiver's link. Nothing is recorded. key is the connection the reading
// is read under; empty applies none.
func (h *PlaybackHandler) applyConnectionReading(r *http.Request, req *playback.StartRequestV3, key string) error {
	_, _, err := h.applyConnectionReadingRow(r, req, key)
	return err
}

// applyConnectionReadingRow is applyConnectionReading returning the fetched
// connection row (and whether a lookup ran) so applyLearnedLimitWithRow can
// reuse its learned limit without a second playback_connections query.
func (h *PlaybackHandler) applyConnectionReadingRow(r *http.Request, req *playback.StartRequestV3, key string) (*connectionstore.AdminConnection, bool, error) {
	if !playback.HasFeatureV3(req.ClientFeatures, playback.FeatureBufferingQualityV1) ||
		req.QualityPreference != playback.QualityAutoV3 || req.BandwidthEstimateKbps != nil || req.LearnedLimit == playback.LearnedLimitIgnoreV3 {
		return nil, false, nil
	}
	device, _ := r.Context().Value(playbackConnectionDeviceContextKey{}).(string)
	c, err := h.Connections.Connection(r.Context(), apimw.GetUserID(r.Context()), connectionDeviceV3(device), key)
	if err != nil {
		return nil, false, err
	}
	if c == nil {
		return nil, true, nil
	}
	probe, sample := h.currentReadings(c.Probe, c.PlaybackSample)
	if kbps := connectionstore.PlanningReading(key, probe, sample); kbps > 0 {
		req.BandwidthEstimateKbps, req.BandwidthEstimateSource = &kbps, playback.BandwidthEstimateProbeV3
	}
	return c, true, nil
}

// clearKeysV3 is the connections a clear removes the limit of: record first,
// then each clearAlso key, each once. A key that is empty or repeats an earlier
// one is skipped, so a regular start whose two host classes share one key
// clears it once.
func clearKeysV3(record string, clearAlso ...string) []string {
	var keys []string
	for _, key := range append([]string{record}, clearAlso...) {
		if key != "" && !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	return keys
}

// applyLearnedLimit plans Auto under the device's learned limit and returns the
// limit when it replaced the request's estimate. clientSent says whether req is
// the request the client just sent; only then are its clear and its
// observed_rebuffer estimate written to the store. A seek-scoped replan replays
// the stored start request instead, and this function may have rewritten that
// request's estimate to the limit, so recording it would renew the limit.
// outputBound, called only when the request would record, says the stall it
// reports was paced by the server's transcode rather than the link (see
// transcodeOutputBoundV3): the request still plans under its estimate, but the
// device learns no limit from it. nil means no transcode is playing.
//
// key is the connection the limit is read under. record is the connection a
// clear or an observed rebuffer is written under: the connection of the plan
// that was buffering, which a replan takes from its session. A clear also
// removes the limit of clearAlso, the connection the plan may be served over
// instead. An empty key or record applies or writes nothing.
func (h *PlaybackHandler) applyLearnedLimit(r *http.Request, req *playback.StartRequestV3, clientSent bool, key, record string, outputBound func() bool, clearAlso ...string) (*playback.BandwidthLimitV3, error) {
	return h.applyLearnedLimitWithRow(r, req, clientSent, key, record, outputBound, nil, false, clearAlso...)
}

func (h *PlaybackHandler) applyLearnedLimitWithRow(r *http.Request, req *playback.StartRequestV3, clientSent bool, key, record string, outputBound func() bool, prefetched *connectionstore.AdminConnection, hasPrefetched bool, clearAlso ...string) (*playback.BandwidthLimitV3, error) {
	if !playback.HasFeatureV3(req.ClientFeatures, playback.FeatureBufferingQualityV1) {
		return nil, nil
	}
	if observed := req.ObservedThroughputKbps; observed != nil && req.BandwidthEstimateKbps != nil && *observed < *req.BandwidthEstimateKbps {
		// The plan that kept buffering received less than the client's step
		// down from it: that throughput is what the link carried.
		req.BandwidthEstimateKbps = new(*observed)
	}
	user := apimw.GetUserID(r.Context())
	device, _ := r.Context().Value(playbackConnectionDeviceContextKey{}).(string)
	device = connectionDeviceV3(device)
	if req.LearnedLimit == playback.LearnedLimitClearV3 {
		if !clientSent {
			return nil, nil
		}
		for _, cleared := range clearKeysV3(record, clearAlso...) {
			if err := h.Connections.Clear(r.Context(), user, device, cleared); err != nil {
				return nil, err
			}
		}
		return nil, nil
	}
	if req.LearnedLimit == playback.LearnedLimitIgnoreV3 {
		return nil, nil
	}
	wrote := false
	if clientSent && req.BandwidthEstimateSource == playback.BandwidthEstimateObservedRebufferV3 && req.BandwidthEstimateKbps != nil && req.QualityPreference == playback.QualityAutoV3 {
		switch {
		case device == "" || record == "":
			// Observe stores nothing without a device and a connection, so
			// the replan need not wait on a node to ask.
		case outputBound != nil && outputBound():
			slog.InfoContext(r.Context(), "learned limit not recorded: the server paced playback, or whether it did is unknown", "component", "playback",
				"estimate_kbps", *req.BandwidthEstimateKbps)
		default:
			if err := h.Connections.Observe(r.Context(), user, device, record, *req.BandwidthEstimateKbps); err != nil {
				return nil, err
			}
			wrote = true
		}
	}
	if req.QualityPreference != playback.QualityAutoV3 {
		return nil, nil
	}
	var (
		limit *connectionstore.Limit
		err   error
	)
	if hasPrefetched && !wrote {
		if prefetched != nil {
			limit = prefetched.LearnedLimit
		}
	} else {
		limit, err = h.Connections.Get(r.Context(), user, device, key)
	}
	if err != nil || limit == nil {
		return nil, err
	}
	if req.BandwidthEstimateKbps != nil && *req.BandwidthEstimateKbps < limit.Kbps {
		// The stricter request estimate wins; the limit did not lower the plan.
		return nil, nil
	}
	req.BandwidthEstimateKbps = new(limit.Kbps)
	req.BandwidthEstimateSource = playback.BandwidthEstimateObservedRebufferV3
	return &playback.BandwidthLimitV3{Kbps: limit.Kbps, Source: playback.BandwidthEstimateObservedRebufferV3, ExpiresAt: limit.ExpiresAt.UTC().Format(time.RFC3339)}, nil
}

// transcodeOutputBoundV3 says whether sessionID's transcode has no lead over
// its client, so a stall the client reports now was paced by the encoder, not
// the link. A transcode on a remote node is judged by that node; one on this
// replica by its live session. A session with neither, such as direct play,
// is not bound, and neither is a progressive remux, which has no segment lead
// wherever it runs.
//
// An unknown answer counts as bound, so no limit is learned. A node on the
// session's route does not answer (unreachable lists the transcode node and
// egress proxy the replan already found not answering, whatever the delivery),
// the node no longer runs the transport or failed the read, an HLS session
// has no transcode on this replica and none on a node, as while one is being
// rebuilt, or the playback session itself is gone, as after a crash tore it
// down while the replan ran: each is a server-side fault that stalls the client whatever its
// link, as a node dying mid-stream does. Not learning loses only memory, since
// the replan still plans under the client's estimate and a slow link stalls
// and is learned again; a wrong limit pins every file the device plays to a
// lower quality for a day.
func (h *PlaybackHandler) transcodeOutputBoundV3(ctx context.Context, sessionID string, unreachable map[string]struct{}) bool {
	if len(unreachable) > 0 {
		return true
	}
	if h.tm == nil {
		return false
	}
	session, err := h.sessionMgr.GetSession(sessionID)
	if err != nil || session.TranscodeNodeURL == "" {
		if local := h.tm.GetTranscodeSession(sessionID); local != nil {
			return local.OutputBoundsClient()
		}
		return err != nil || session.OutputProtocol == playback.OutputProtocolHLS
	}
	if session.OutputProtocol == playback.OutputProtocolHTTP {
		return false
	}
	bound, err := h.tm.RemoteOutputBound(ctx, remoteTransportID(session), session.TranscodeNodeURL)
	if err != nil {
		slog.WarnContext(ctx, "transcode node did not say whether its encoder paced the client; treating the stall as the server's", "component", "playback",
			"playback_session_id", sessionID, "node", logredact.SanitizeURL(session.TranscodeNodeURL), "error", logredact.SanitizeText(err.Error()))
		return true
	}
	return bound
}

func markLearnedLimit(result *playback.PlannerResultV3, limit *playback.BandwidthLimitV3, source *models.MediaFile, request playback.StartRequestV3, serverCap int) {
	if limit == nil || result.Plan == nil || source == nil {
		return
	}
	descriptor := playback.SourceDescriptorFromFileV3(source, 0)
	original := descriptor.BitrateKbps
	request.BandwidthEstimateKbps = nil
	if serverCap > 0 && (request.BandwidthCapKbps == nil || serverCap < *request.BandwidthCapKbps) {
		request.BandwidthCapKbps = new(serverCap)
	}
	baseline := playback.ResolveQualityPolicyV3(request, descriptor)
	baselineKbps := baseline.BitrateKbps
	// Under Auto with a bandwidth cap, lowerBufferedVersion may pick a stored
	// sibling up to the cap rather than transcode the source to a lower ladder
	// bitrate; the caller's unlimited-plan comparison then confirms whether the
	// learned limit actually lowered delivery.
	if request.QualityPreference == playback.QualityAutoV3 && request.AllowsAlternateVersions() && request.BandwidthCapKbps != nil && *request.BandwidthCapKbps > baselineKbps {
		baselineKbps = *request.BandwidthCapKbps
	}
	delivered := deliveredKbpsV3(result.Plan)
	if original > playback.StreamBudgetKbpsV3(limit.Kbps) && delivered > 0 && delivered < original && delivered < baselineKbps {
		result.Plan.BandwidthLimit = limit
	}
}

// deliveredKbpsV3 is the bitrate a plan sends: its recipe's when it sets one,
// else its source's.
func deliveredKbpsV3(plan *playback.PlanV3) int {
	if plan.EffectiveRecipe.BitrateKbps != nil {
		return *plan.EffectiveRecipe.BitrateKbps
	}
	return plan.Source.BitrateKbps
}

// withoutObservedEstimateV3 is req as it plans without the learned limit. A
// stall the request reports becomes the limit, so its estimate goes too; a
// probe estimate stays.
func withoutObservedEstimateV3(req playback.StartRequestV3) playback.StartRequestV3 {
	if req.BandwidthEstimateSource == playback.BandwidthEstimateObservedRebufferV3 {
		req.BandwidthEstimateKbps, req.BandwidthEstimateSource = nil, ""
	}
	return req
}

func bufferedVersionBudgetV3(req playback.StartRequestV3) int {
	var budget int
	if req.BandwidthEstimateKbps != nil {
		budget = playback.StreamBudgetKbpsV3(*req.BandwidthEstimateKbps)
	}
	if req.BandwidthCapKbps != nil && *req.BandwidthCapKbps > 0 {
		if budget <= 0 || *req.BandwidthCapKbps < budget {
			budget = *req.BandwidthCapKbps
		}
	}
	return budget
}

// An Auto budget, whatever set it (a speed test, the connection's reading, a
// viewer's bitrate cap, a stall, or a learned limit), first tries a lower
// original of the same edition: it costs the server nothing and keeps its
// picture. Of the versions within the budget it tries those that keep the
// source's dynamic range first, so an HDR source stays HDR when a lower HDR
// version plays as it is, then the highest bitrate. Candidate planning proves
// that the client can copy the video, including HDR, audio and subtitle
// constraints; a matching bitrate alone is insufficient.
// The mounted file supplies the bitrate and track context. The requested
// edition anchors discovery when playback is already on an alias. A resume or
// replan carries the original track choices (p.desired) even when the mounted
// copy lacks them. Carry an audio refusal into the ordinary fallback search in
// the same pass.
func (h *PlaybackHandler) lowerBufferedVersion(r *http.Request, req playback.StartRequestV3, base, edition *models.MediaFile, audio int, p *planningV3) (*models.MediaFile, playback.StartRequestV3, int) {
	p.audioLanguage = ""
	if req.QualityPreference != playback.QualityAutoV3 || !req.AllowsAlternateVersions() && p.sameTracksAs == nil {
		return base, req, audio
	}
	budget, retry := bufferedVersionBudgetV3(req), keyRetryFromContext(r.Context())
	if p.lastResort && retry != nil && (budget <= 0 || p.lowestBudget && retry.budgetKbps < budget) {
		// Only the search is narrowed. The plan keeps the request's own cap
		// and estimate.
		budget = retry.budgetKbps
	}
	if budget <= 0 {
		return base, req, audio
	}
	if serverCap := serverBitrateCapV3(r.Context()); serverCap > 0 {
		budget = min(budget, serverCap)
	}
	source := playback.SourceDescriptorFromFileV3(base, audio)
	unknownVideoRate := source.BitrateKbps <= 0 && source.VideoCodec != ""
	// Once the conversion of base was refused, fitting the budget no longer
	// makes base playable.
	if !p.lastResort && !unknownVideoRate && source.BitrateKbps <= budget {
		return base, req, audio
	}
	filter := requestAccessFilter(r)
	alternates, err := h.findAlternateFiles(r.Context(), edition, filter)
	if err != nil {
		return base, req, audio
	}
	if edition.ID != base.ID && !slices.ContainsFunc(alternates, func(candidate *models.MediaFile) bool { return candidate.ID == base.ID }) {
		// The mounted alias no longer shares the requested timeline.
		return base, req, audio
	}
	// In a retried start, metadata repair and file checks end with the
	// request's other missing-file checks.
	checkCtx := r.Context()
	if p.sameTracksAs != nil {
		var cancel context.CancelFunc
		checkCtx, cancel = missingFileCheckContext(scanner.WithRepairStartLimit(checkCtx))
		defer cancel()
	}
	type fittingVersion struct {
		file       *models.MediaFile
		keepsRange bool
		bitrate    int
	}
	var fitting []fittingVersion
	for _, candidate := range alternates {
		if candidate.PresentationPartIndex != base.PresentationPartIndex {
			continue
		}
		if checkCtx.Err() != nil {
			return base, req, audio
		}
		candidate = h.ensurePlaybackProbe(checkCtx, candidate)
		if !fillsSlotV3(req, edition, candidate) {
			continue
		}
		descriptor := playback.SourceDescriptorFromFileV3(candidate, 0)
		if descriptor.BitrateKbps <= 0 || descriptor.BitrateKbps > budget || !catalog.FileAllowedByAccess(candidate, filter) {
			continue
		}
		keepsRange := isHDRRangeV3(descriptor.DynamicRange) == isHDRRangeV3(source.DynamicRange)
		fitting = append(fitting, fittingVersion{file: candidate, keepsRange: keepsRange, bitrate: descriptor.BitrateKbps})
	}
	slices.SortStableFunc(fitting, func(a, b fittingVersion) int {
		// What is left of a version that failed comes after the others.
		if tried := retry.versionTried(a.file.ID); tried != retry.versionTried(b.file.ID) {
			if tried {
				return 1
			}
			return -1
		}
		if a.keepsRange != b.keepsRange {
			if a.keepsRange {
				return -1
			}
			return 1
		}
		return cmp.Compare(b.bitrate, a.bitrate)
	})
	// Held back while a version that keeps more may follow (planningV3.lastResort).
	var sameAudio, otherAudio *alternateCandidateV3
	for _, version := range fitting {
		candidate := version.file
		aligned := req
		alignEndV3(&aligned, base, candidate)
		if multipartSeekPastEnd(candidate, aligned.StartPosition) || p.cannotReplaceConversion(candidate, aligned.StartPosition) {
			continue
		}
		next, nextAudio, ok := h.bufferedCandidateTracksV3(r, aligned, base, candidate, audio, p.desired)
		if !ok {
			continue
		}
		if p.sameTracksAs != nil {
			next.SubtitleTrackIndex, next.SubtitleTrackID = req.SubtitleTrackIndex, req.SubtitleTrackID
			if !selectSameSubtitleV3(base, candidate, &next) || !reachableSelectedSidecarV3(checkCtx, candidate, next.SubtitleTrackIndex) {
				continue
			}
		}
		if err := preflightPlaybackFile(checkCtx, candidate, h.MissingMarker, h.EventsHub); err != nil {
			continue
		}
		switch {
		case p.sameTracksAs != nil && p.serverAudio:
			if nextAudio = h.retriedStartAudioV3(r.Context(), p, next, base, candidate, audio, nextAudio); nextAudio < 0 {
				continue
			}
		case p.preferredAudio != nil:
			nextAudio = h.alternateStartAudioV3(r.Context(), *p, next, candidate)
		}
		if p.audioLanguage != "" && fallbackAudioLanguageV3(candidate, nextAudio) != p.audioLanguage {
			continue
		}
		input := h.plannerInputV3(r.Context(), planningV3{plannerRequestedFile: base, settings: p.settings}, next, candidate, nextAudio)
		var result playback.PlannerResultV3
		if p.sameTracksAs != nil {
			// Settle the route that will run, since a failed one isn't tried again.
			result = h.planStartAudioV3(r.Context(), input, nextAudio)
		} else {
			result, _ = h.planPlaybackWithCapabilitiesV3(r.Context(), input)
		}
		if result.Terminal != nil && result.Terminal.Reason == playback.TerminalAudioTranscodingDisabledV3 {
			// As in ordinary fallback, a smaller copy must keep the selected
			// language when it replaces a route that cannot convert audio.
			p.audioLanguage = p.selectedAudioLanguage(base, audio)
		}
		if result.Plan == nil || result.Plan.Delivery == playback.DeliveryTranscodeHLSV3 {
			continue
		}
		planned := &alternateCandidateV3{file: candidate, request: next, audioIndex: nextAudio, result: result}
		switch {
		case p.sameTracksAs == nil || keepsTracksV3(*p.sameTracksAs, *planned, !p.serverAudio):
			return candidate, next, nextAudio
		case !p.lastResort:
		case keepsSelectedAudioV3(*p.sameTracksAs, *planned, !p.serverAudio):
			sameAudio = cmp.Or(sameAudio, planned)
		case p.otherAudioLanguage && playsMainAudioV3(*planned):
			otherAudio = cmp.Or(otherAudio, planned)
		}
	}
	if p.audioLanguage != "" {
		// An audio refusal after a copy was held back still rules it out.
		otherAudio = nil
	}
	if held := cmp.Or(sameAudio, otherAudio); held != nil {
		return held.file, held.request, held.audioIndex
	}
	return base, req, audio
}

// retriedStartAudioV3 picks the track of candidate, a lower original, that may
// play instead of the conversion p.sameTracksAs when the server chose the
// audio, or returns -1. A track plays only if the video isn't converted for it.
// The selected language comes first, whichever of its tracks plays. Another
// language follows where p allows it, unless the selected one is only refused
// because the viewer may not have audio converted. mapped is the track closest
// to audio, base's own.
func (h *PlaybackHandler) retriedStartAudioV3(ctx context.Context, p *planningV3, req playback.StartRequestV3, base, candidate *models.MediaFile, audio, mapped int) int {
	if p.preferredAudio != nil {
		mapped = remapAudioIndexV3(p.plannerRequestedFile, candidate, *p.preferredAudio)
	}
	input := h.plannerInputV3(ctx, planningV3{plannerRequestedFile: base, settings: p.settings}, req, candidate, mapped)
	conversionRefused := false
	outcome := func(index int) playback.StartAudioOutcomeV3 {
		result := h.planStartAudioV3(ctx, input, index)
		if result.Terminal != nil && result.Terminal.Reason == playback.TerminalAudioTranscodingDisabledV3 {
			conversionRefused = true
		}
		if result.Plan != nil && result.Plan.Delivery == playback.DeliveryTranscodeHLSV3 {
			return playback.StartAudioOutcomeV3{}
		}
		return playback.StartAudioOutcomeFromResultV3(result)
	}
	index := startAudioAmongV3(candidate, mapped, outcome, func(index int) bool {
		return keepsSelectedAudioV3(*p.sameTracksAs, alternateCandidateV3{file: candidate, audioIndex: index}, false)
	})
	if index >= 0 {
		return index
	}
	if conversionRefused {
		p.audioLanguage = p.selectedAudioLanguage(base, audio)
	}
	if !p.otherAudioLanguage || p.audioLanguage != "" {
		return -1
	}
	return startAudioAmongV3(candidate, mapped, outcome, func(index int) bool {
		return playsMainAudioV3(alternateCandidateV3{file: candidate, audioIndex: index})
	})
}

// startAudioAmongV3 picks the track a start plays among those of file that are
// eligible, or -1 when none of them plays. chosen and the tracks that can
// replace it (playback.PreferUnconvertedAudioTrackV3) come before the others,
// which follow in file order.
func startAudioAmongV3(file *models.MediaFile, chosen int, outcome func(int) playback.StartAudioOutcomeV3, eligible func(int) bool) int {
	outcomes := map[int]playback.StartAudioOutcomeV3{}
	among := func(index int) playback.StartAudioOutcomeV3 {
		known, ok := outcomes[index]
		if !ok {
			if eligible(index) {
				known = outcome(index)
			}
			outcomes[index] = known
		}
		return known
	}
	for i := -1; i < len(file.AudioTracks); i++ {
		start := i
		if i < 0 {
			start = chosen
		}
		if index := playback.PreferUnconvertedAudioTrackV3(file, start, among); among(index).Playable {
			return index
		}
	}
	return -1
}

// bufferedCandidateTracksV3 moves req's audio and subtitle to candidate, from
// desired when the replan has it. ok is false when candidate would drop the
// subtitle being shown, or the selection cannot be moved.
func (h *PlaybackHandler) bufferedCandidateTracksV3(r *http.Request, req playback.StartRequestV3, base, candidate *models.MediaFile, audio int, desired *playback.DesiredTracksV3) (playback.StartRequestV3, int, bool) {
	next := req
	if desired != nil {
		showsSubtitle := req.SubtitleTrackIndex != nil || req.SubtitleTrackID != ""
		dropped, err := h.applyDesiredTracksV3(r.Context(), desired, candidate, &next)
		if err != nil || (dropped && showsSubtitle) {
			return next, 0, false
		}
		return next, requestAudioIndexV3(candidate, next), true
	}
	dropped, err := h.remapSubtitleSelectionV3(r.Context(), base, candidate, &next)
	if err != nil || dropped {
		return next, 0, false
	}
	// The returned request is the one later replans resolve against, so
	// its audio selection moves to the candidate with the file.
	if err := remapAudioSelectionV3(base, candidate, &next); err != nil {
		return next, 0, false
	}
	return next, remapAudioIndexV3(base, candidate, audio), true
}

func isHDRRangeV3(dynamicRange string) bool {
	return dynamicRange != "" && dynamicRange != playback.DynamicRangeSDRV3
}

// ReportPlaybackProbe stores a device's speed test under the connection its
// receipt names. receipt is the Silo-Connection-Receipt value the client got
// with the probe bytes; probeResultKeyV3 says which results need one.
func (h *PlaybackHandler) ReportPlaybackProbe(ctx context.Context, device string, result connectionstore.ProbeResult, receipt string) error {
	user, device := apimw.GetUserID(ctx), connectionDeviceV3(device)
	key, err := h.probeResultKeyV3(ctx, user, device, receipt)
	if err != nil {
		return err
	}
	return h.Connections.ReportProbe(ctx, user, device, key, result, h.bandwidthProbeTargetKbps(ctx))
}
func (h *PlaybackHandler) AdminPlaybackConnections(ctx context.Context, user int, device string) ([]connectionstore.AdminConnection, error) {
	return h.Connections.List(ctx, user, device)
}
func (h *PlaybackHandler) ClearAdminPlaybackLimit(ctx context.Context, user int, device, key string) error {
	return h.Connections.Clear(ctx, user, device, key)
}
