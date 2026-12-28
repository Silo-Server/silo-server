package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/playback/parttimeline"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
	"github.com/Silo-Server/silo-server/internal/watchtogether"
)

const (
	// partyGuestTokenType marks the claims a guest's playback request runs
	// under. No credential has this type.
	partyGuestTokenType = "watch_party_guest"
	// partyGuestLockWait bounds how long a start waits for the guest's previous
	// start or its end.
	partyGuestLockWait = 10 * time.Second
	// partyGuestEndTimeout bounds one attempt to end a guest's stream.
	partyGuestEndTimeout = 5 * time.Second

	partyGuestUnavailableMessage = "Watch Party guest playback is temporarily unavailable"
)

// partyGuestUnsupportedFeatures are the playback features a guest does not get:
// a guest has no account credential to send with media requests, no device whose
// connection is measured and remembered, and no part in the party's own streams.
var partyGuestUnsupportedFeatures = []string{
	playback.FeatureHeaderAuthenticatedMediaV3,
	playback.FeatureAuthorizedMediaOriginsV3,
	playback.FeatureConnectionSpeedV1,
	playback.FeatureParallelBandwidthProbeV1,
	"bandwidth_probe_v1",
	"marker_segments_v1",
	"trickplay_v1",
	"watch_party_source_fallback_v1",
	"watch_party_coordinator_v1",
}

// PartyGuestPlayback plays the party's current title for a Watch Party guest
// under the host's account.
type PartyGuestPlayback struct {
	playback *PlaybackHandler
	resolver apimw.ViewerResolver
	// queuedStarts and queuedReplans hold the guests with a start or a replan
	// here that waits for the guest's previous one.
	queuedStarts, queuedReplans sync.Map
}

func NewPartyGuestPlayback(h *PlaybackHandler, resolver apimw.ViewerResolver) *PartyGuestPlayback {
	return &PartyGuestPlayback{playback: h, resolver: resolver}
}

func (g *PartyGuestPlayback) Capabilities(ctx context.Context, p watchtogether.GuestPrincipal) (PlaybackCapabilitiesView, error) {
	ctx, err := g.hostScope(ctx, p)
	if err != nil {
		return PlaybackCapabilitiesView{}, err
	}
	view, err := g.playback.PlaybackCapabilities(ctx, p.HostUserID, p.ProfileID())
	view.Features = partyGuestFeatures(view.Features)
	return view, err
}

// Start plays what the room plays now. The party decides the file, the position
// and the account; the guest's request only describes their player.
//
// Starts of one guest run one at a time, under a lock every server shares, and
// only the newest one may ask for a stream: with one free stream left on the
// host's account, two starts of the guest must not compete for it.
func (g *PartyGuestPlayback) Start(ctx context.Context, p watchtogether.GuestPrincipal, caller PlaybackCaller, revision int64, req playback.StartRequestV3) (playback.DecisionResponseV3, error) {
	refuse := func(err error) (playback.DecisionResponseV3, error) { return playback.DecisionResponseV3{}, err }
	if g.playback.StreamDeny == nil {
		// Without markers a stream could outlive the guest's place in the party.
		return refuse(dependencyUnavailableErrorV3(partyGuestUnavailableMessage))
	}
	caller = partyGuestCaller(p, caller)
	if err := g.playback.validatePlaybackCaller(partyGuestContext(ctx, p), caller); err != nil {
		return refuse(err)
	}
	// A waiting start keeps one of the slots every replan of this server shares,
	// so a guest who starts again and again must not get more than one.
	leaveQueue, err := joinPartyGuestQueue(&g.queuedStarts, p.GuestID)
	if err != nil {
		return refuse(err)
	}
	defer leaveQueue()
	attemptID := req.PlaybackAttemptID
	stream, err := g.playback.PartyGuests.ReserveGuestStart(ctx, p, attemptID, revision)
	if err != nil {
		return refuse(partyGuestError(ctx, err))
	}
	release, err := g.playback.lockPartyGuest(ctx, p.GuestID)
	if err != nil {
		return refuse(partyGuestError(ctx, err))
	}
	defer release()
	leaveQueue()

	allowed, err := g.playback.PartyGuests.GuestStreamAllowed(ctx, attemptID)
	if err != nil {
		return refuse(partyGuestError(ctx, err))
	}
	if !allowed {
		// The row was read before the wait for the lock.
		if stream, err = g.playback.PartyGuests.ReserveGuestStart(ctx, p, attemptID, revision); err != nil {
			return refuse(partyGuestError(ctx, err))
		}
		// A stream that ended without losing its authority is a refused start,
		// and its repeat gets the same refusal.
		if stream.Revoked || !stream.Ended {
			return refuse(partyGuestEndedError())
		}
	}
	open, err := g.playback.PartyGuests.OpenGuestStreams(ctx, p.GuestID)
	if err != nil {
		return refuse(partyGuestError(ctx, err))
	}
	for _, earlier := range open {
		// One that is not revoked is a newer start waiting for this lock.
		if earlier.AttemptID == attemptID || !earlier.Revoked {
			continue
		}
		if err := g.playback.endGuestStream(ctx, earlier); err != nil {
			return refuse(partyGuestError(ctx, err))
		}
	}

	ctx, err = g.hostScope(ctx, p)
	if err != nil {
		return refuse(err)
	}
	started := playback.WithAttemptBinder(ctx, func(ctx context.Context, sessionID string, effectiveFileID int) error {
		return g.playback.PartyGuests.BindGuestSession(ctx, attemptID, sessionID, effectiveFileID)
	})
	response, err := g.playback.StartPlaybackV2(started, caller, partyGuestStartRequest(req, p, stream))
	if err != nil {
		if allowed, checkErr := g.playback.PartyGuests.GuestStreamAllowed(ctx, attemptID); checkErr == nil && !allowed {
			return refuse(partyGuestEndedError())
		}
		return refuse(err)
	}
	if response.Outcome != playback.OutcomePlayableV3 {
		if err := g.finishRefusedStart(ctx, p, attemptID); err != nil {
			return refuse(partyGuestError(ctx, err))
		}
		return response, nil
	}
	_, authorized, err := g.playback.PartyGuests.GuestStreamAuthorized(ctx, response.SessionID)
	if err != nil {
		return refuse(partyGuestError(ctx, err))
	}
	if !authorized {
		stream.SessionID = response.SessionID
		if err := g.playback.endGuestStream(ctx, stream); err != nil {
			slog.WarnContext(ctx, "watch party guest stream not ended yet; the sweep tries again", "component", "api",
				"playback_session_id", response.SessionID, "error", err)
		}
		return refuse(partyGuestEndedError())
	}
	return g.withSidecarReferences(ctx, response)
}

// joinPartyGuestQueue lets one request of a guest wait in queue, and refuses
// another until leave is called.
func joinPartyGuestQueue(queue *sync.Map, guestID string) (leave func(), err error) {
	if _, waits := queue.LoadOrStore(guestID, true); waits {
		return nil, dependencyUnavailableErrorV3(partyGuestUnavailableMessage)
	}
	return sync.OnceFunc(func() { queue.Delete(guestID) }), nil
}

// finishRefusedStart closes the stream of a start that was refused. A refusal
// can also answer the repeat of a start whose session this server does not
// have; that session is ended, so it does not keep the host's stream.
func (g *PartyGuestPlayback) finishRefusedStart(ctx context.Context, p watchtogether.GuestPrincipal, attemptID string) error {
	open, err := g.playback.PartyGuests.OpenGuestStreams(ctx, p.GuestID)
	if err != nil {
		return err
	}
	for _, stream := range open {
		if stream.AttemptID != attemptID {
			continue
		}
		if stream.SessionID != "" {
			return g.playback.endGuestStream(ctx, stream)
		}
		return g.playback.PartyGuests.FinishGuestStream(ctx, attemptID, false)
	}
	return nil
}

// Replan runs one replan of a guest at a time and lets one more wait. The wait
// comes before the replan's slot, so a guest never has more than one of the
// slots every replan of this server shares.
func (g *PartyGuestPlayback) Replan(ctx context.Context, p watchtogether.GuestPrincipal, caller PlaybackCaller, sessionID string, cmd PlaybackReplanCommand) (playback.DecisionResponseV3, error) {
	stream, err := g.requireAuthority(ctx, p, sessionID)
	if err != nil {
		return playback.DecisionResponseV3{}, err
	}
	leaveQueue, err := joinPartyGuestQueue(&g.queuedReplans, p.GuestID)
	if err != nil {
		return playback.DecisionResponseV3{}, err
	}
	defer leaveQueue()
	unlock, err := g.playback.lockReplanV3(ctx, partyGuestLockID(p.GuestID))
	if err != nil {
		return playback.DecisionResponseV3{}, partyGuestError(ctx, err)
	}
	defer unlock()
	leaveQueue()
	ctx, err = g.hostScope(ctx, p)
	if err != nil {
		return playback.DecisionResponseV3{}, err
	}
	request := cmd.Request
	request.QualityPreference = playback.QualityAutoV3
	request.MediaTransport = ""
	if request.ClientFeatures != nil {
		request.ClientFeatures = partyGuestFeatures(request.ClientFeatures)
	}
	file, err := g.playback.fileResolver.GetByID(ctx, stream.FileID)
	if err != nil {
		return playback.DecisionResponseV3{}, playbackFileOperationError(err)
	}
	// A part of a multipart title is positioned on the whole title's timeline.
	if file != nil && file.Duration > 0 && !parttimeline.IsVideoPart(file) {
		request.PositionSeconds = min(request.PositionSeconds, float64(file.Duration))
	}
	response, err := g.playback.ReplanPlaybackV2(ctx, partyGuestCaller(p, caller), sessionID, PlaybackReplanCommand{Request: request, Digest: cmd.Digest})
	if err != nil {
		return playback.DecisionResponseV3{}, err
	}
	// The party can have moved on while the replacement was prepared.
	if _, err := g.requireAuthority(ctx, p, sessionID); err != nil {
		return playback.DecisionResponseV3{}, err
	}
	return g.withSidecarReferences(ctx, response)
}

func (g *PartyGuestPlayback) Progress(ctx context.Context, p watchtogether.GuestPrincipal, caller PlaybackCaller, sessionID string, cmd PlaybackProgressCommand) (PlaybackMutationView, error) {
	if _, err := g.requireAuthority(ctx, p, sessionID); err != nil {
		return PlaybackMutationView{}, err
	}
	return g.playback.ApplyProgressV2(partyGuestContext(ctx, p), partyGuestCaller(p, caller), sessionID, cmd)
}

// Stop needs no authority: a guest may always end their own stream.
func (g *PartyGuestPlayback) Stop(ctx context.Context, p watchtogether.GuestPrincipal, caller PlaybackCaller, sessionID string, cmd PlaybackStopCommand) (PlaybackMutationView, error) {
	return g.playback.StopPlaybackV2(partyGuestContext(ctx, p), partyGuestCaller(p, caller), sessionID, cmd)
}

func (g *PartyGuestPlayback) RouteEvent(ctx context.Context, p watchtogether.GuestPrincipal, caller PlaybackCaller, cmd PlaybackRouteEventCommand) error {
	return g.playback.ReportRouteEventV2(partyGuestContext(ctx, p), partyGuestCaller(p, caller), cmd)
}

// EndAll ends the guest's open streams now, for a guest who left or was
// removed. The sweep ends whatever it leaves, and a start that is still running
// ends its own.
func (g *PartyGuestPlayback) EndAll(ctx context.Context, guestID string) error {
	ctx, cancel := context.WithTimeout(ctx, partyGuestEndTimeout)
	defer cancel()
	release, ok, err := g.playback.tryLockPartyGuest(ctx, guestID)
	if err != nil || !ok {
		return err
	}
	defer release()
	open, err := g.playback.PartyGuests.OpenGuestStreams(ctx, guestID)
	for _, stream := range open {
		err = errors.Join(err, g.playback.endGuestStream(ctx, stream))
	}
	return err
}

// requireAuthority refuses a request on a session that is not a stream of the
// guest the party still lets run.
func (g *PartyGuestPlayback) requireAuthority(ctx context.Context, p watchtogether.GuestPrincipal, sessionID string) (watchtogether.GuestStream, error) {
	if err := validatePlaybackSessionID(sessionID); err != nil {
		return watchtogether.GuestStream{}, err
	}
	stream, ok, err := g.playback.PartyGuests.GuestStreamAuthorized(ctx, sessionID)
	switch {
	case err != nil:
		return stream, partyGuestError(ctx, err)
	case ok && stream.GuestID != p.GuestID:
		return stream, playbackSessionNotFoundOperationError()
	case !ok:
		return stream, partyGuestEndedError()
	}
	return stream, nil
}

// withSidecarReferences adds a stream reference to the plan's subtitle and font
// URLs. Every other client sends its account token with them.
func (g *PartyGuestPlayback) withSidecarReferences(ctx context.Context, response playback.DecisionResponseV3) (playback.DecisionResponseV3, error) {
	if response.PlaybackPlan == nil {
		return response, nil
	}
	plan := *response.PlaybackPlan
	reference := ""
	var err error
	add := func(raw *string) {
		if err != nil || !strings.HasPrefix(*raw, "/stream/") && !strings.HasPrefix(*raw, "/playback/transcode/") || planStreamReference(*raw) != "" {
			return
		}
		if reference == "" {
			if reference, err = g.sidecarReference(ctx, response.SessionID, plan.Stream.URL); err != nil {
				return
			}
		}
		*raw = appendStreamToken(*raw, reference)
	}
	// Copied, because the response can share its plan with a stored attempt.
	plan.Subtitle.Inventory = slices.Clone(plan.Subtitle.Inventory)
	for i := range plan.Subtitle.Inventory {
		add(&plan.Subtitle.Inventory[i].URL)
		add(&plan.Subtitle.Inventory[i].FontBundleURL)
	}
	if plan.Subtitle.Artifact != nil {
		artifact := *plan.Subtitle.Artifact
		add(&artifact.URL)
		plan.Subtitle.Artifact = &artifact
	}
	if err != nil {
		return playback.DecisionResponseV3{}, err
	}
	response.PlaybackPlan = &plan
	return response, nil
}

// sidecarReference is a reference this server accepts for the session's
// sidecars: the one its own media URL carries or, when a proxy serves the
// media, one made from the session's stored recipe. Either describes the
// session as it plays, so another server that rebuilds the session from it
// cannot turn a transcode into the original file.
func (g *PartyGuestPlayback) sidecarReference(ctx context.Context, sessionID, streamURL string) (string, error) {
	if reference := planStreamReference(streamURL); reference != "" {
		return reference, nil
	}
	h := g.playback
	if h.SessionRecipeStore != nil && h.SessionRecipeStore.Enabled() {
		readCtx, cancel := context.WithTimeout(ctx, sessionRecipeReadTimeoutV3)
		defer cancel()
		card, ok, err := h.SessionRecipeStore.Lookup(readCtx, sessionID)
		if err == nil && ok && card != nil && card.SessionID == sessionID {
			if reference := h.signSessionToken(*card, card.RequireMediaAuthorization); reference != "" {
				return reference, nil
			}
		}
	}
	return "", dependencyUnavailableErrorV3(partyGuestUnavailableMessage)
}

// planStreamReference is the stream reference a media URL of this server
// carries in its path or query, or "".
func planStreamReference(raw string) string {
	if !strings.HasPrefix(raw, "/") {
		return ""
	}
	path, query, _ := strings.Cut(raw, "?")
	if _, rest, ok := strings.Cut(path, "/"+streamtoken.HLSPathSegment+"/"); ok && strings.HasPrefix(path, "/playback/transcode/") {
		segment, _, _ := strings.Cut(rest, "/")
		if reference, err := url.PathUnescape(segment); err == nil {
			return reference
		}
	}
	values, err := url.ParseQuery(query)
	if err != nil {
		return ""
	}
	return values.Get(streamTokenParam)
}

// hostScope is partyGuestContext with the access of the party's host. Playback
// without it would run without the host's limits, so a scope that cannot be
// resolved refuses the request.
func (g *PartyGuestPlayback) hostScope(ctx context.Context, p watchtogether.GuestPrincipal) (context.Context, error) {
	ctx, err := HostScopeForGuest(partyGuestContext(ctx, p), g.resolver, p)
	if err != nil {
		return ctx, partyGuestError(ctx, err)
	}
	return ctx, nil
}

// HostScopeForGuest returns ctx with the access of the party's host, which
// decides what a guest may play and see.
func HostScopeForGuest(ctx context.Context, resolver apimw.ViewerResolver, p watchtogether.GuestPrincipal) (context.Context, error) {
	if resolver == nil {
		return ctx, watchtogether.ErrGuestsUnavailable
	}
	var policy access.ResolvedUserPolicy
	scope, err := resolver.Resolve(ctx, access.ResolveInput{
		UserID:                p.HostUserID,
		ProfileID:             p.HostProfileID,
		SkipPINVerification:   true,
		SkipViewerPreferences: true,
		EffectivePolicyOut:    &policy,
	})
	if err != nil {
		return ctx, err
	}
	scope.ProfileID = p.ProfileID()
	return access.SetResolvedUserPolicy(access.SetScope(ctx, scope), policy), nil
}

// partyGuestContext is the identity a guest's playback runs under: the host's
// account as a plain user, whatever role the host has, and the guest's own
// profile ID.
func partyGuestContext(ctx context.Context, p watchtogether.GuestPrincipal) context.Context {
	ctx = apimw.SetClaims(ctx, &auth.Claims{UserID: p.HostUserID, Role: models.RoleUser, ProfileID: p.ProfileID(), TokenType: partyGuestTokenType})
	return apimw.SetProfileID(ctx, p.ProfileID())
}

// partyGuestCaller keeps the guest's own client and network facts. Without a
// connection device nothing is read from or learned for the host's devices.
func partyGuestCaller(p watchtogether.GuestPrincipal, caller PlaybackCaller) PlaybackCaller {
	caller.UserID, caller.ProfileID = p.HostUserID, p.ProfileID()
	caller.ConnectionDeviceID, caller.LoginSessionID, caller.MayReachOtherDevices = "", "", nil
	return caller
}

// partyGuestStartRequest is the guest's request with everything the party
// decides taken from the reserved stream, so that a repeat is the same request.
func partyGuestStartRequest(req playback.StartRequestV3, p watchtogether.GuestPrincipal, stream watchtogether.GuestStream) playback.StartRequestV3 {
	req.FileID = stream.FileID
	req.StartPosition = &stream.StartPosition
	req.ProfileID = p.ProfileID()
	req.QualityPreference = playback.QualityAutoV3
	req.AllowAlternateVersions = new(false)
	req.ProgressPersistence = playback.ProgressPersistenceClientV3
	req.WatchPartyPreparation, req.MultipartStart, req.MediaTransport = nil, nil, ""
	req.Origin = playback.PlayOriginLibraryV3
	req.ClientFeatures = partyGuestFeatures(req.ClientFeatures)
	return req
}

func partyGuestFeatures(features []string) []string {
	out := append([]string{}, features...)
	for _, feature := range partyGuestUnsupportedFeatures {
		out = playback.WithoutFeatureV3(out, feature)
	}
	return out
}

// playbackCodePartyGuestNotReady refuses a start while the host is not playing
// the title the guest asked for.
const playbackCodePartyGuestNotReady = "watch_party_guest_not_ready"

// partyGuestError is the answer to a guest whose request the party refused or
// could not decide. Repeating an undecided one is safe.
func partyGuestError(ctx context.Context, err error) error {
	if answer, ok := errors.AsType[*PlaybackOperationError](err); ok {
		return answer
	}
	if ended, ok := errors.AsType[*watchtogether.GuestEndedError](err); ok {
		answer := playbackOperationError(http.StatusGone, apimw.CodePartyGuestEnded, "This guest's place in the party has ended")
		answer.Reason = ended.Reason
		return answer
	}
	switch {
	case errors.Is(err, watchtogether.ErrGuestNotReady):
		return playbackOperationError(http.StatusConflict, playbackCodePartyGuestNotReady, "The host is not playing this title")
	case errors.Is(err, watchtogether.ErrGuestAttemptReused):
		return playbackOperationError(http.StatusConflict, "playback_attempt_reused", "The playback attempt ID belongs to a different request")
	case errors.Is(err, watchtogether.ErrGuestStreamRevoked):
		return partyGuestEndedError()
	}
	if ctx.Err() == nil {
		slog.WarnContext(ctx, "watch party guest playback unavailable", "component", "api", "error", err)
	}
	return dependencyUnavailableErrorV3(partyGuestUnavailableMessage)
}
