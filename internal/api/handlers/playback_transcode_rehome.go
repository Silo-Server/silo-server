package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/logredact"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/nodesource"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/tonemap"
	"github.com/Silo-Server/silo-server/internal/transcodenode"
)

// A transcode whose node dies mid-stream is moved, not failed.
//
// When this server relays a remote transcode (API egress) and the relay cannot
// reach the session's transcode node, the transcode is rebuilt from the same
// recipe on another executor — another pooled transcode node, or this process
// when policy lets the API execute — and the request is served from there. The
// client keeps its URLs: they name the playback session, never the node, and
// the transport identity the node serves under does not change either.
//
// The boundary is deliberate. Only a relay that never got an HTTP response
// counts: a refused or failed connection, a node that left the relay waiting
// and then did not answer a health probe either (transcodeproxy.DoNode), or any
// transport failure while the pool already lists the node as unhealthy or no
// longer has it. A node that
// answers with an HTTP error is alive, and its answer is relayed as before.
// Sessions whose media URLs point at a proxy origin are not relayed here; they
// keep the replan-and-remint rule for failover.

// errTranscodeNodeUnreachable marks a relay that never reached its transcode
// node, so nothing was written to the client.
var errTranscodeNodeUnreachable = errors.New("transcode node unreachable")

var errRehomeRecipeUnavailable = errors.New("no recipe to rebuild the transcode from")

// maxRehomeAttemptsV3 bounds how many executors one move tries. Each failed
// executor is excluded from the next selection, so the bound only matters in a
// large pool where many nodes reject the recipe.
const maxRehomeAttemptsV3 = 8

type transcodeExecutorMoverV3 interface {
	MoveTranscodeExecutor(sessionID string, expected playback.TranscodeRoute, move playback.TranscodeExecutorMove) (bool, error)
}

type sessionReservationHandleReleaserV3 interface {
	ReleaseReservation(sessionID string, held nodepool.Reservation)
}

type transcodeNodeHealthMarkerV3 interface {
	MarkTranscodeNodeUnreachable(nodeURL string) bool
}

type transcodeNodeHealthReaderV3 interface {
	TranscodeNodeHealthy(nodeURL string) bool
}

// transcodeNodeUnreachable reports whether a relay transport error means the
// node is gone rather than slow or mid-response. A connection that could not be
// opened, or a node that stopped answering the relay and a health probe
// (nodepool.ErrNodeNotAnswering), always counts. Any other transport failure
// counts only when the pool already lists the node as unhealthy or no longer
// pools it.
func (h *PlaybackHandler) transcodeNodeUnreachable(nodeURL string, err error) bool {
	if isConnectFailure(err) || errors.Is(err, nodepool.ErrNodeNotAnswering) {
		return true
	}
	if reader, ok := h.NodePlanner.(transcodeNodeHealthReaderV3); ok {
		return !reader.TranscodeNodeHealthy(nodeURL)
	}
	return false
}

// netOpDial is the net.OpError operation for opening a connection.
const netOpDial = "dial"

// isConnectFailure reports whether err happened while opening the connection,
// before any request byte reached the node. A dial this process could not even
// attempt (out of file descriptors or socket buffers, no local address) says
// nothing about the node and does not count.
func isConnectFailure(err error) bool {
	if isLocalSocketFailure(err) {
		return false
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == netOpDial {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	return errors.Is(err, syscall.ECONNREFUSED)
}

// isLocalSocketFailure reports a dial that failed on this host's own resources.
// Go reports these as a dial OpError, the same shape as a refused connection.
func isLocalSocketFailure(err error) bool {
	return errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) ||
		errors.Is(err, syscall.EADDRNOTAVAIL) || errors.Is(err, syscall.ENOBUFS)
}

// isTerminalMoveError reports a refusal every executor would repeat, so the
// move stops trying and the client gets the documented terminal answer
// instead of a retryable 502: a tone-map refusal about the source file
// itself, or a session the deny marker ended while the move ran.
func isTerminalMoveError(err error) bool {
	return errors.Is(err, tonemap.ErrSourceRevisionChanged) || errors.Is(err, tonemap.ErrSourcePreflightRejected) ||
		errors.Is(err, errPlaybackSessionEnded)
}

// moveDeniedV3 reports whether the deny marker ended the playback session or
// the transport a move rebuilds. The relay checked both before it found the
// node dead, but a move can run for many seconds, and the relays, not the
// nodes, are where the marker is enforced.
func (h *PlaybackHandler) moveDeniedV3(ctx context.Context, sessionID, transportID string) bool {
	return h.StreamDeny.Denied(ctx, sessionID) || (transportID != sessionID && h.StreamDeny.Denied(ctx, transportID))
}

// writeMoveDenied answers a move the deny marker stopped: as a denied session
// when the playback session's own marker is set, and with transportDenied's
// 410 when only the transport it rebuilds is denied.
func (h *PlaybackHandler) writeMoveDenied(w http.ResponseWriter, r *http.Request, sessionID string) {
	if h.StreamDeny.Denied(r.Context(), sessionID) {
		writeDeniedPlaybackSession(w, r, h.PlanStoreV3, sessionID)
		return
	}
	writePlaybackSessionEnded(w)
}

// remoteTransportDenied answers 410 when the deny marker revokes the remote
// transport a relay is about to sign a node request for. The serve lookup
// already checked the playback session id; a plan-scoped transport has an id
// of its own, the one the node serves, and a marker under it refuses the
// relay too.
func (h *PlaybackHandler) remoteTransportDenied(w http.ResponseWriter, r *http.Request, session *playback.Session) bool {
	return h.transportDenied(w, r, session.ID, remoteTransportID(session))
}

// transportDenied is remoteTransportDenied for a transport named by a recipe
// card rather than by the session.
func (h *PlaybackHandler) transportDenied(w http.ResponseWriter, r *http.Request, sessionID, transportID string) bool {
	if transportID == sessionID || !h.StreamDeny.Denied(r.Context(), transportID) {
		return false
	}
	writePlaybackSessionEnded(w)
	return true
}

// recipeTransportID is the transport a recipe card describes: its
// plan-scoped transport id, or the session id for a card that predates them.
func recipeTransportID(card playback.RecipeCard) string {
	if card.TranscodeTransportID != "" {
		return card.TranscodeTransportID
	}
	return card.SessionID
}

// movedHereFromCardNode reports whether this replica's copy of the session is
// the transport the node card describes, moved to this server. Every node
// route has a plan-scoped transport id, a replan mints a new one (and clears
// it for a local route), and a move keeps it. So a copy that names no node
// but still carries the card's transport id is that transport after
// moveTranscodeToLocalV3, and the client's token still names the node it
// left. Any other copy predates a replan made on another replica.
func movedHereFromCardNode(session *playback.Session, card playback.RecipeCard) bool {
	return session != nil && session.TranscodeNodeURL == "" && session.TranscodeTransportID != "" &&
		session.TranscodeTransportID == recipeTransportID(card)
}

// localTranscodeCard is a node card rewritten to run in this process: no node,
// API execution, and none of the node's resolved hardware backends, which
// reconstruction resolves again from the live configuration.
func localTranscodeCard(card playback.RecipeCard) playback.RecipeCard {
	local := card
	local.TranscodeNodeURL = ""
	local.HWAccel, local.EncoderHWAccel, local.HWDevice, local.ToneMapFilter = "", "", "", ""
	if local.RoutingWorkload != "" {
		local.RoutingExecution = string(noderouting.ExecutionAPI)
		local.RoutingExecutionNodeID = 0
	}
	return local
}

// relayStaleCopyToCardNode serves a manifest or segment request from the node
// the request's recipe card names when this replica's copy of the session
// names no node. Without session affinity that copy can predate a replan made
// on another replica. It reports whether a response was written.
//
// It only relays. The card may be older than this copy, so neither a local
// rebuild nor a move to another executor is safe from it. A move off a node
// keeps the transport id and the client's token, which still names the node
// it left, but records the new node in the shared node recipe store, so the
// relay goes where that record says the transport runs now and falls back to
// the card's node without one. When that node cannot be reached the session
// is reported missing so the client replans.
func (h *PlaybackHandler) relayStaleCopyToCardNode(
	w http.ResponseWriter,
	r *http.Request,
	session *playback.Session,
	card *playback.RecipeCard,
	suffix string,
) bool {
	if session == nil || session.TranscodeNodeURL != "" || card == nil || card.TranscodeNodeURL == "" {
		return false
	}
	transportID := recipeTransportID(*card)
	if h.transportDenied(w, r, session.ID, transportID) {
		return true
	}
	h.touchSessionActivity(session.ID)
	nodeURL := card.TranscodeNodeURL
	if stored := h.storedTransportNodeV3(r, session, transportID); stored != "" {
		nodeURL = stored
	}
	if err := h.relayToTranscodeNode(w, r, nodeURL, "/transcode/"+transportID+suffix); err != nil {
		if marker, ok := h.NodePlanner.(transcodeNodeHealthMarkerV3); ok && marker.MarkTranscodeNodeUnreachable(nodeURL) {
			slog.WarnContext(r.Context(), "transcode node marked unhealthy after the relay could not reach it",
				"component", "api", "node", logredact.SanitizeURL(nodeURL), "playback_session_id", session.ID)
		}
		slog.WarnContext(r.Context(), "could not relay a stale session copy to its transcode node",
			"component", "api", "node", logredact.SanitizeURL(nodeURL),
			"playback_session_id", session.ID, "error", logredact.SanitizeText(err.Error()))
		writeError(w, http.StatusNotFound, "not_found", "Transcode session not found")
	}
	return true
}

// storedTransportNodeV3 is the node the shared node recipe store says runs
// transportID now, or "" when it has no complete recipe for this session's
// transport.
func (h *PlaybackHandler) storedTransportNodeV3(r *http.Request, session *playback.Session, transportID string) string {
	if h.NodeRecipeStore == nil || !h.NodeRecipeStore.Enabled() {
		return ""
	}
	stored, ok := h.NodeRecipeStore.Get(r.Context(), transportID)
	if !ok || stored == nil || !rehomeRecipeServesV3(*stored, session, transportID) {
		return ""
	}
	return stored.TranscodeNodeURL
}

// relayOrRehomeTranscode serves a manifest or segment request for a transcode
// that runs on a transcode node and leaves through this server. suffix is the
// node route after the transport id ("/master.m3u8" or "/segment/<name>").
//
// It returns served=true once a response has been written. Otherwise the
// transcode now runs in this process and the caller serves the returned runtime
// through its ordinary local path.
func (h *PlaybackHandler) relayOrRehomeTranscode(
	w http.ResponseWriter,
	r *http.Request,
	session *playback.Session,
	card *playback.RecipeCard,
	requestedSegment int,
	suffix string,
) (*playback.TranscodeSession, bool) {
	if h.remoteTransportDenied(w, r, session) {
		return nil, true
	}
	err := h.relayToTranscodeNode(w, r, session.TranscodeNodeURL, "/transcode/"+remoteTransportID(session)+suffix)
	if err == nil {
		return nil, true
	}
	if marker, ok := h.NodePlanner.(transcodeNodeHealthMarkerV3); ok && marker.MarkTranscodeNodeUnreachable(session.TranscodeNodeURL) {
		slog.WarnContext(r.Context(), "transcode node marked unhealthy after the relay could not reach it",
			"component", "api", "node", logredact.SanitizeURL(session.TranscodeNodeURL), "playback_session_id", session.ID)
	}
	dead := playback.TranscodeRoute{NodeURL: session.TranscodeNodeURL, TransportID: session.TranscodeTransportID}
	if card == nil {
		// A live session is served without decoding its token, so the recipe the
		// client carries has not been read yet.
		card, _ = verifiedStreamCardFromToken(streamTokenFromRequest(r), session.ID, h.JWTSecret)
	}
	moveErr := h.tm.RehomeTranscode(r.Context(), session.ID, func(ctx context.Context) error {
		return h.moveTranscodeOffNodeV3(ctx, session.ID, dead, card, requestedSegment)
	})
	if errors.Is(moveErr, errPlaybackSessionEnded) {
		h.writeMoveDenied(w, r, session.ID)
		return nil, true
	}
	if moveErr != nil {
		slog.WarnContext(r.Context(), "could not move the transcode off an unreachable node",
			"component", "api", "node", logredact.SanitizeURL(dead.NodeURL), "playback_session_id", session.ID, "error", logredact.SanitizeText(moveErr.Error()))
		if errors.Is(moveErr, playback.ErrKeyframePlanChanged) {
			// No executor serves the keyframe playlist the player holds, so a
			// retry can't either: end the session, as a rebuild does.
			writePlaybackSessionEnded(w)
		} else if !writePlaybackToneMapExecutionError(w, moveErr) {
			writeTranscodeNodeUnavailable(w)
		}
		return nil, true
	}

	// Serve from wherever the transcode runs now. This request may have joined
	// a move another request led, or found the session already moved. The
	// session's deny check ran before the move, which can take a while.
	if h.moveDeniedV3(r.Context(), session.ID, remoteTransportID(session)) {
		h.writeMoveDenied(w, r, session.ID)
		return nil, true
	}
	if runtime := h.tm.GetTranscodeSession(session.ID); runtime != nil {
		return runtime, false
	}
	current, getErr := h.sessionMgr.GetSession(session.ID)
	if getErr != nil || current.TranscodeNodeURL == "" ||
		(current.TranscodeNodeURL == dead.NodeURL && current.TranscodeTransportID == dead.TransportID) {
		writeTranscodeNodeUnavailable(w)
		return nil, true
	}
	if err := h.relayToTranscodeNode(w, r, current.TranscodeNodeURL, "/transcode/"+remoteTransportID(current)+suffix); err != nil {
		writeTranscodeNodeUnavailable(w)
	}
	return nil, true
}

// moveTranscodeOffNodeV3 rebuilds a session's transcode on a reachable
// executor. It returns nil when the session no longer runs on the dead route,
// whether this call moved it or something else did first.
func (h *PlaybackHandler) moveTranscodeOffNodeV3(
	ctx context.Context,
	sessionID string,
	dead playback.TranscodeRoute,
	tokenCard *playback.RecipeCard,
	requestedSegment int,
) error {
	mover, ok := h.sessionMgr.(transcodeExecutorMoverV3)
	if !ok {
		return errors.New("session manager cannot move a transcode")
	}
	session, err := h.sessionMgr.GetSession(sessionID)
	if err != nil {
		return err
	}
	if session.TranscodeNodeURL != dead.NodeURL || session.TranscodeTransportID != dead.TransportID {
		return nil
	}
	transportID := remoteTransportID(session)
	card, fromStore := h.rehomeRecipeCardV3(ctx, session, transportID, tokenCard)
	if card == nil {
		return errRehomeRecipeUnavailable
	}
	workload, delivery := noderouting.WorkloadVideoTranscode, noderouting.DeliveryHLSVideo
	if card.VideoStreamCopy() {
		workload, delivery = noderouting.WorkloadRemux, noderouting.DeliveryHLSRemux
	}
	// The moved transport continues the same timeline under the same URLs, so
	// its executor must run the same recipe versions a fresh start of this
	// plan would require: the same capability filter applies.
	plan := h.rehomePlanV3(ctx, session, card)
	capable := h.transcodeEligibilityV3(ctx, plan, nil)
	excludedNodes := map[string]struct{}{nodepool.NormalizeNodeURL(dead.NodeURL): {}}
	excludedShapes := map[string]struct{}{}
	eligible := func(node *nodepool.Node) bool {
		if node == nil {
			return false
		}
		if _, skip := excludedNodes[nodepool.NormalizeNodeURL(node.URL)]; skip {
			return false
		}
		// The move keeps the transport id, and the core binds a card to its
		// node's row id. A row repointed at a replacement process keeps the
		// dead node's row id and key, so the old process could still resolve
		// and rebuild the replacement's card: a replan, which mints a new
		// transport id, reaches that row instead.
		if node.ID > 0 && node.ID == session.RoutingExecutionNodeID {
			return false
		}
		return capable == nil || capable(node)
	}
	// A transient failure leaves a possible executor on retry, regardless
	// of the order in which the other nodes refused the plan.
	var lastErr error
	recordFailure := func(err error) {
		if lastErr == nil || !errors.Is(err, playback.ErrKeyframePlanChanged) {
			lastErr = err
		}
	}
	for range maxRehomeAttemptsV3 {
		// An expired move must not count as one executor's refusal: return it
		// without excluding or stopping anything.
		if err := ctx.Err(); err != nil {
			return err
		}
		// The client fetches media from this server and keeps doing so, so only
		// API-egress shapes are candidates; the policy still decides between a
		// worker and this process, and a hard execution boundary is never crossed.
		decision, resolveErr := resolveRouteV3(ctx, noderouting.AdaptSessionPlanner(h.NodePlanner), noderouting.ResolveRequest{
			Request: noderouting.Request{
				Workload: workload, Delivery: delivery, Policy: h.playbackRoutingPolicyV3(), ProxyAllowed: false,
			},
			SessionID:            sessionID,
			EstimatedBitrateKbps: card.TargetBitrateKbps,
			TranscodeEligible:    eligible,
			ExcludedShapeIDs:     excludedShapes,
			TranscodesAudio:      playback.TranscodesAudio(card.TargetCodecAudio),
		})
		if resolveErr != nil {
			return resolveErr
		}
		if !decision.Selected() {
			if lastErr != nil {
				return fmt.Errorf("%s: %w", decision.Outcome, lastErr)
			}
			return fmt.Errorf("no executor for the transcode: %s", decision.Outcome)
		}
		if decision.Shape.Execution == noderouting.ExecutionAPI {
			moveErr := h.moveTranscodeToLocalV3(ctx, mover, session, dead, *card, plan, fromStore, requestedSegment)
			if moveErr == nil {
				return nil
			}
			if ctx.Err() != nil || isTerminalMoveError(moveErr) {
				return moveErr
			}
			recordFailure(moveErr)
			excludedShapes[decision.Shape.ID] = struct{}{}
			continue
		}
		node := decision.Plan.TranscodeNode
		moveErr := h.moveTranscodeToNodeV3(ctx, mover, session, dead, *card, plan, fromStore, node, decision.Plan.Reservation, requestedSegment)
		if moveErr == nil {
			return nil
		}
		h.releaseMoveReservationV3(sessionID, decision.Plan.Reservation)
		if ctx.Err() != nil || isTerminalMoveError(moveErr) {
			return moveErr
		}
		slog.WarnContext(ctx, "transcode node rejected a moved transcode", "component", "api",
			"node", logredact.SanitizeURL(node.URL), "playback_session_id", sessionID, "error", logredact.SanitizeText(moveErr.Error()))
		if isConnectFailure(moveErr) || errors.Is(moveErr, nodepool.ErrNodeNotAnswering) {
			// A candidate that cannot be reached is as dead as the node the
			// session left: keep every other move from trying it too.
			if marker, ok := h.NodePlanner.(transcodeNodeHealthMarkerV3); ok {
				marker.MarkTranscodeNodeUnreachable(node.URL)
			}
		}
		excludedNodes[nodepool.NormalizeNodeURL(node.URL)] = struct{}{}
		recordFailure(moveErr)
	}
	return fmt.Errorf("every executor refused the transcode: %w", lastErr)
}

// rehomePlanV3 is the planner result whose capability requirements the moved
// transport must keep meeting: the session's current v3 plan, with the
// tone-map identity, subtitle rendition, and video target (which names the
// rendition's transport feature) the recipe froze. A session with no
// recorded plan (the protocol store is absent or lost it) has no plan, which
// applies no other capability filter, as at that session's own start.
func (h *PlaybackHandler) rehomePlanV3(ctx context.Context, session *playback.Session, card *playback.RecipeCard) playback.PlannerResultV3 {
	result := playback.PlannerResultV3{ToneMapMode: card.ToneMapMode, ToneMapSourceKind: card.ToneMapSourceKind, SubtitleRendition: card.SubtitleRendition, SubtitleRenditionTracks: card.SubtitleRenditionTracks, SubtitleRenditionSource: card.SubtitleRenditionSource, TargetVideoCodec: card.TargetCodecVideo}
	if h.PlanStoreV3 == nil {
		return result
	}
	record, err := h.PlanStoreV3.GetAttempt(ctx, session.ID)
	if err != nil || record == nil {
		return result
	}
	plan := record.CurrentPlan
	result.Plan = &plan
	return result
}

// rehomeRecipeCardV3 finds the recipe of the transport being moved: the one the
// client carries in its stream token, or, for a session whose URLs carry no
// token, the one stored for the node to rebuild from. The second result is true
// when the card came from the store, which then has to follow the move.
func (h *PlaybackHandler) rehomeRecipeCardV3(
	ctx context.Context,
	session *playback.Session,
	transportID string,
	tokenCard *playback.RecipeCard,
) (*playback.RecipeCard, bool) {
	if tokenCard != nil && rehomeRecipeServesV3(*tokenCard, session, transportID) {
		card := *tokenCard
		h.withRecordedRenditionTracksV3(ctx, &card)
		h.withStoredKeyframePlanV3(ctx, &card, session, transportID)
		return &card, false
	}
	if h.NodeRecipeStore != nil && h.NodeRecipeStore.Enabled() {
		if stored, ok := h.NodeRecipeStore.Get(ctx, transportID); ok && stored != nil && rehomeRecipeServesV3(*stored, session, transportID) {
			card := *stored
			return &card, true
		}
	}
	return nil, false
}

// withStoredKeyframePlanV3 gives a card from a stream token the keyframe plan
// facts its stored copy has learned since the token was minted: a token from
// an executor that didn't report them, whose transport an earlier move
// recorded on a node that did.
func (h *PlaybackHandler) withStoredKeyframePlanV3(ctx context.Context, card *playback.RecipeCard, session *playback.Session, transportID string) {
	if card.KeyframePlanned && card.KeyframePlanTimeline != nil || h.NodeRecipeStore == nil || !h.NodeRecipeStore.Enabled() {
		return
	}
	stored, ok := h.NodeRecipeStore.Get(ctx, transportID)
	if !ok || stored == nil || !rehomeRecipeServesV3(*stored, session, transportID) {
		return
	}
	card.KeyframePlanned = card.KeyframePlanned || stored.KeyframePlanned
	if card.KeyframePlanTimeline == nil {
		card.KeyframePlanTimeline = stored.KeyframePlanTimeline
	}
}

// withRecordedRenditionTracksV3 gives the on-demand renditions of a card
// rebuilt from a stream token, which knows them only by number, the names,
// languages and FORCED of the attempt's frozen recipe, when that lists the
// same tracks in the same order. Without such a record they stay numbers.
func (h *PlaybackHandler) withRecordedRenditionTracksV3(ctx context.Context, card *playback.RecipeCard) {
	if h == nil || h.PlanStoreV3 == nil || card == nil || len(card.SubtitleRenditionTracks) == 0 {
		return
	}
	record, err := h.PlanStoreV3.GetAttempt(ctx, card.SessionID)
	if err != nil || record == nil {
		return
	}
	frozen := record.FrozenRecipe.SubtitleRenditionTracks
	if !slices.EqualFunc(frozen, card.SubtitleRenditionTracks, func(a, b playback.SubtitleRenditionTrack) bool {
		return a.TrackNumber == b.TrackNumber
	}) {
		return
	}
	card.SubtitleRenditionTracks = slices.Clone(frozen)
	if card.SubtitleRenditionSource.IsZero() {
		card.SubtitleRenditionSource = record.FrozenRecipe.SubtitleRenditionSource
	}
}

// rehomeRecipeServesV3 accepts only a complete transcode recipe for exactly the
// transport the session runs now and for the session's owner. A token minted
// for an earlier plan names another transport and is ignored.
func rehomeRecipeServesV3(card playback.RecipeCard, session *playback.Session, transportID string) bool {
	return card.SessionID == session.ID && card.UserID == session.UserID && recipeTransportID(card) == transportID &&
		card.IsTranscodeRecipe() && playback.ValidateCopyFMP4RecipeCard(card) == nil &&
		card.InputPath != "" && card.SegmentDuration > 0 && card.TargetCodecVideo != ""
}

// moveTranscodeToLocalV3 rebuilds the transport in this process through the
// same reconstruction a restart uses, then points the session at it.
func (h *PlaybackHandler) moveTranscodeToLocalV3(
	ctx context.Context,
	mover transcodeExecutorMoverV3,
	session *playback.Session,
	dead playback.TranscodeRoute,
	card playback.RecipeCard,
	plan playback.PlannerResultV3,
	fromStore bool,
	requestedSegment int,
) error {
	if capabilityErr := h.validateLocalTransportCapabilitiesV3(ctx, plan); capabilityErr != nil {
		return capabilityErr
	}
	local := localTranscodeCard(card)
	runtime, err := h.tm.ReconstructTranscodeWithError(ctx, session.ID, requestedSegment, local)
	if runtime == nil {
		if err == nil {
			err = errors.New("the transcode could not be rebuilt on this server")
		}
		return err
	}
	// A stop can land while the rebuild ran; nothing is published for a
	// session it ended.
	if h.moveDeniedV3(ctx, session.ID, remoteTransportID(session)) {
		h.tm.CloseTranscodeSessionIf(session.ID, runtime, "")
		return errPlaybackSessionEnded
	}
	moved, err := mover.MoveTranscodeExecutor(session.ID, dead, playback.TranscodeExecutorMove{
		Execution:        string(noderouting.ExecutionAPI),
		TranscodeHWAccel: runtime.Opts().EffectiveEncoderHWAccel(),
	})
	if err != nil || !moved {
		// The session left the dead route while this ran. A local runtime is
		// only stale when the session now runs on a node; a local successor owns
		// the slot otherwise and must be left alone.
		if current, getErr := h.sessionMgr.GetSession(session.ID); getErr != nil || current.TranscodeNodeURL != "" {
			h.tm.CloseTranscodeSessionIf(session.ID, runtime, "")
		}
		return err
	}
	// A local transport never reads the stored node card, and one left naming
	// the node the transport left would let that node rebuild it. A session
	// moved before carries a card even when its URLs carry a token.
	h.deleteNodeRecipeV3(ctx, remoteTransportID(session))
	if fromStore {
		h.followSessionRecipeMoveV3(ctx, session.ID, local)
	}
	h.retireUnreachableTransportV3(ctx, dead.NodeURL, remoteTransportID(session))
	slog.WarnContext(ctx, "moved a transcode off an unreachable node", "component", "api",
		"from_node", logredact.SanitizeURL(dead.NodeURL), "executor", "api",
		"playback_session_id", session.ID, "requested_segment", requestedSegment)
	return nil
}

// moveTranscodeToNodeV3 starts the same transport on another transcode node and
// points the session at it once the node has accepted it.
func (h *PlaybackHandler) moveTranscodeToNodeV3(
	ctx context.Context,
	mover transcodeExecutorMoverV3,
	session *playback.Session,
	dead playback.TranscodeRoute,
	card playback.RecipeCard,
	plan playback.PlannerResultV3,
	fromStore bool,
	node *nodepool.Node,
	reservation nodepool.Reservation,
	requestedSegment int,
) error {
	transportID := remoteTransportID(session)
	// Re-check the selected node against the plan with a fresh inventory, as a
	// fresh start does: the filter above may have read a cached one.
	if planRequiresServerTransformationsV3(plan.Plan) {
		transformations, err := h.remoteTransformationsV3(ctx, nodeauth.TargetTranscode, node.URL)
		if err == nil {
			err = validateAdvertisedTransformationsV3(plan.Plan, transformations)
		}
		if err != nil {
			return err
		}
	}
	hwAccel := node.EffectiveHWAccel(h.playbackConfig().HWAccel)
	toneMapFilter := ""
	if card.ToneMapMode != "" {
		capabilities, err := h.remoteToneMapCapabilitiesV3(ctx, node.URL, false)
		if err != nil {
			return err
		}
		if !capabilities.Supports(card.ToneMapMode, card.ToneMapSourceKind) {
			return fmt.Errorf("node lacks %s %s tone mapping", card.ToneMapMode, card.ToneMapSourceKind)
		}
		toneMapFilter = capabilities.FilterFor(card.ToneMapMode, card.ToneMapSourceKind)
		hwAccel = playback.HWAccelNone
		if card.ToneMapMode == tonemap.ModeHardware {
			hwAccel = capabilities.BackendFor(card.ToneMapMode, card.ToneMapSourceKind)
		}
	}
	req := rehomeStartRequestV3(card, transportID, hwAccel, requestedSegment)
	// The start's own id lets its rollback release this start alone.
	req.StartID = uuid.NewString()
	grant, err := h.rehomeSourceGrantV3(ctx, node.ID, card)
	if err != nil {
		return err
	}
	req.SourceGrant = grant

	var response transcodenode.TranscodeStartResponse
	var status int
	err = h.tm.WithReconstructSlot(ctx, func() error {
		var startErr error
		response, status, startErr = h.startRemotePlaybackTransport(ctx, node.URL, req)
		return startErr
	})
	if err == nil && status != http.StatusAccepted {
		err = fmt.Errorf("transcode node answered start with status %d", status)
	}
	if err == nil {
		err = errors.Join(
			transcodenode.ValidateAudioRecipeAttestation(req, response),
			transcodenode.ValidateCopyFMP4RecipeAttestation(req, response),
			transcodenode.ValidateKeyframePlaylistAttestation(req, response),
			transcodenode.ValidateCopyVideoMPEGTSAttestation(req, response),
			transcodenode.ValidateCopyAudioCodecAttestation(req, response),
			transcodenode.ValidateThrottleAttestation(req, response),
			transcodenode.ValidateSubtitleRenditionAttestation(req, response),
		)
	}
	if err == nil && req.ToneMapMode != "" && response.ToneMapMode != req.ToneMapMode {
		err = errors.New("transcode node did not confirm the tone-map recipe")
	}
	if err == nil {
		err = validateMovedKeyframePlanV3(card, response)
	}
	if err != nil {
		// A node that cannot rebuild a planned resume returns 410. An
		// older node may accept the start but omit the playlist echo.
		// Try the next executor in both cases. Only a player already
		// holding a plan needs a fresh session if none can serve it.
		if (card.KeyframePlanned || card.KeyframePlanResume) &&
			(status == http.StatusGone || errors.Is(err, transcodenode.ErrKeyframePlaylistAttestationMismatch)) {
			err = fmt.Errorf("%w: %w", playback.ErrKeyframePlanChanged, err)
		}
		// A start that timed out may still have begun; stopping is harmless when
		// it did not.
		h.rollBackMovedStartV3(ctx, transportID, node.URL, req.StartID)
		return err
	}

	// Commit under the session lifecycle lock, which a replan holds from
	// reading the route it replaces until it commits: either the replan sees
	// this move and stops the transport on its new node, or this compare-and-
	// swap sees the replan and fails. A stop marker written while the node
	// started is checked here, before anything is published.
	unlock := h.tm.LockSessionLifecycle(session.ID)
	if h.moveDeniedV3(ctx, session.ID, transportID) {
		unlock()
		h.releaseMoveReservationV3(session.ID, reservation)
		h.tm.StopRemoteTranscode(transportID, node.URL)
		return errPlaybackSessionEnded
	}
	moved, err := mover.MoveTranscodeExecutor(session.ID, dead, playback.TranscodeExecutorMove{
		NodeURL:          node.URL,
		Execution:        string(noderouting.ExecutionTranscode),
		ExecutionNodeID:  node.ID,
		TranscodeHWAccel: firstNonEmptyHandlerV3(strings.TrimSpace(response.EncoderHWAccel), strings.TrimSpace(response.HWAccel), req.HWAccel),
	})
	unlock()
	if err != nil || !moved {
		// The route changed under the move: give back the planner reservation
		// Resolve made on this node along with the job.
		h.releaseMoveReservationV3(session.ID, reservation)
		h.releaseMovedTransportV3(ctx, transportID, node.URL, req.StartID)
		return err
	}
	// The stored card names the transport's executor, whether or not the
	// session's URLs carry a token: a session without one rebuilds from it
	// after the new node restarts, and one with a token keeps presenting the
	// token minted for the node it left, which binds that node only, so the
	// card is what lets the new node resolve the transport.
	next := card
	next.TranscodeNodeURL = node.URL
	// A card without a routing workload predates node routing and is bound
	// by its URL; an execution node id it carries names the node it left.
	next.RoutingExecutionNodeID = 0
	if next.RoutingWorkload != "" {
		next.RoutingExecutionNodeID = node.ID
	}
	next.HWAccel = firstNonEmptyHandlerV3(strings.TrimSpace(response.HWAccel), req.HWAccel)
	next.EncoderHWAccel = strings.TrimSpace(response.EncoderHWAccel)
	next.SoftwareVideoDecode = req.SoftwareVideoDecode || response.SoftwareVideoDecode
	next.ToneMapFilter = toneMapFilter
	// The card names what the new node serves: a card recorded before nodes
	// reported the plan or its timeline learns them now.
	next.KeyframePlanned = response.KeyframePlanned
	if next.KeyframePlanned && next.KeyframePlanTimeline == nil {
		next.KeyframePlanTimeline = response.KeyframePlanTimeline
	}
	// The card is written as soon as the move commits, so a session whose
	// URLs carry a token can rebuild on the new node if it restarts while the
	// old node's retire is still waiting on a hung host. Nodes never touch the
	// stored recipe, and the retire is a release, which leaves it alone; a
	// core stop of the old route keeps the card because it names another node
	// (noderecipe.Store.DeleteUnlessIssuedElsewhere). The write is detached:
	// the move has committed whether or not the client is still there.
	h.putNodeRecipeIfRouteV3(context.WithoutCancel(ctx), session.ID, playback.TranscodeRoute{NodeURL: node.URL, TransportID: transportID}, next)
	h.retireUnreachableTransportV3(ctx, dead.NodeURL, transportID)
	if fromStore {
		h.followSessionRecipeMoveV3(ctx, session.ID, next)
	}
	slog.WarnContext(ctx, "moved a transcode off an unreachable node", "component", "api",
		"from_node", logredact.SanitizeURL(dead.NodeURL), "executor", "transcode_node",
		"to_node", logredact.SanitizeURL(node.URL), "playback_session_id", session.ID,
		"requested_segment", requestedSegment, "start_segment_number", req.StartSegmentNumber)
	return nil
}

// validateMovedKeyframePlanV3 refuses a node a planned transport moved to
// unless it serves the same playlist on the same timeline. The player holds the
// planned playlist: a node that echoes keyframe_playlist but keeps FFmpeg's
// (an older node with an MPEG-TS copy, or one whose index gives no plan)
// would serve segments it doesn't list, and one on another timeline would
// write them a B-frame delay off the ones the player has. A node that
// predates the timeline doesn't report one. A resume recorded before the
// plan itself was counts as planned: only a plan resumes there. The refusal
// wraps playback.ErrKeyframePlanChanged, so a move no executor can serve ends
// the session as a rebuild that can't plan does.
func validateMovedKeyframePlanV3(card playback.RecipeCard, response transcodenode.TranscodeStartResponse) error {
	if !card.KeyframePlanned && !card.KeyframePlanResume {
		return nil
	}
	if !response.KeyframePlanned {
		return fmt.Errorf("%w: transcode node did not plan the session's keyframe playlist", playback.ErrKeyframePlanChanged)
	}
	if want := card.KeyframePlanTimeline; want != nil {
		if got := response.KeyframePlanTimeline; got == nil || math.Abs(*got-*want) > 1e-6 {
			return fmt.Errorf("%w: transcode node did not confirm the session's keyframe plan timeline", playback.ErrKeyframePlanChanged)
		}
	}
	return nil
}

// rehomeStartRequestV3 is the node start request for a moved transport: the
// recipe exactly as recorded, resumed where a reconstruction would resume it.
// rehomeSourceGrantV3 grants node nodeID the source of a moved recipe, as a
// fresh start grants its file: the grant names the replacement node.
func (h *PlaybackHandler) rehomeSourceGrantV3(ctx context.Context, nodeID int, card playback.RecipeCard) (string, error) {
	if h.SourceGrants == nil {
		return "", nil
	}
	file, err := h.rehomeSourceFileV3(ctx, card)
	if err != nil {
		return "", err
	}
	return nodesource.GrantFile(ctx, h.SourceGrants, nodeID, file)
}

// rehomeSourceFileV3 is the catalog file a moved recipe rebuilds from. A
// recipe outlives the catalog row it was made from, so it is the file the
// catalog still lists at the recipe's path; a file the catalog removed or
// moved is nodesource.ErrSourceGone, which fails the move to this node.
func (h *PlaybackHandler) rehomeSourceFileV3(ctx context.Context, card playback.RecipeCard) (*models.MediaFile, error) {
	if h.fileResolver == nil {
		return &models.MediaFile{ID: card.MediaFileID, FilePath: card.InputPath}, nil
	}
	current, err := h.fileResolver.GetByID(ctx, card.MediaFileID)
	if isPlaybackFileLookupMissing(err) {
		return nil, fmt.Errorf("%w: %w", nodesource.ErrSourceGone, err)
	}
	if err != nil {
		return nil, err
	}
	if current == nil || current.FilePath != card.InputPath || current.MissingSince != nil {
		return nil, fmt.Errorf("%w: the catalog no longer lists the recipe's file", nodesource.ErrSourceGone)
	}
	return current, nil
}

func rehomeStartRequestV3(card playback.RecipeCard, transportID, hwAccel string, requestedSegment int) transcodenode.TranscodeStartRequest {
	req := transcodenode.TranscodeStartRequest{
		SessionID:                  transportID,
		PlaybackSessionID:          card.SessionID,
		UserID:                     card.UserID,
		ProfileID:                  card.ProfileID,
		MediaFileID:                card.MediaFileID,
		InputPath:                  card.InputPath,
		SourceVideoCodec:           card.SourceVideoCodec,
		SourceVideoProfile:         card.SourceVideoProfile,
		SourceVideoBitDepth:        card.SourceVideoBitDepth,
		SourceVideoProgressive:     card.SourceVideoProgressive,
		SourceVideoWidth:           card.SourceVideoWidth,
		SourceVideoHeight:          card.SourceVideoHeight,
		SourceFrameRate:            card.SourceFrameRate,
		SourceAudioChannels:        card.SourceAudioChannels,
		CopyFMP4RecipeVersion:      card.CopyFMP4RecipeVersion,
		SoftwareVideoDecode:        card.SoftwareVideoDecode,
		ToneMapPolicy:              card.ToneMapPolicy,
		ToneMapMode:                card.ToneMapMode,
		ToneMapSourceKind:          card.ToneMapSourceKind,
		ToneMapRecipeVersion:       card.ToneMapRecipeVersion,
		ToneMapPreflightRequired:   card.ToneMapPreflightRequired,
		ToneMapSourceRevision:      card.ToneMapSourceRevision,
		ToneMapDVConfigPresent:     card.ToneMapDVConfigPresent,
		ToneMapDVBLCompatIDPresent: card.ToneMapDVBLCompatIDPresent,
		ToneMapDVBLPresent:         card.ToneMapDVBLPresent,
		ToneMapDVRPUPresent:        card.ToneMapDVRPUPresent,
		VideoBitstreamFilter:       card.VideoBitstreamFilter,
		VideoSampleEntry:           card.VideoSampleEntry,
		VideoRange:                 card.VideoRange,
		CopyVideoMPEGTS:            card.CopyVideoMPEGTS,
		KeyframePlaylist:           card.KeyframePlaylist && (!(card.CopySeekAnchorResolved && card.StreamOriginSeconds > 0) || card.KeyframePlanResume),
		KeyframePlanResume:         card.KeyframePlanResume,
		KeyframePlanTimeline:       card.KeyframePlanTimeline,
		SeekSeconds:                card.SeekSeconds,
		StreamOriginSeconds:        card.StreamOriginSeconds,
		CopySeekAnchorResolved:     card.CopySeekAnchorResolved,
		StartSegmentNumber:         card.StartSegmentNumber,
		TargetResolution:           card.TargetResolution,
		TargetCodecVideo:           card.TargetCodecVideo,
		TargetCodecAudio:           card.TargetCodecAudio,
		CopyAudioCodec:             card.CopyAudioCodec,
		TargetAudioChannels:        card.TargetAudioChannels,
		TargetAudioBitrateKbps:     card.TargetAudioBitrateKbps,
		TargetBitrateKbps:          card.TargetBitrateKbps,
		SegmentDuration:            card.SegmentDuration,
		HWAccel:                    hwAccel,
		TranscodePreset:            card.TranscodePreset,
		AudioTrackIndex:            card.AudioTrackIndex,
		RequireAudioTrack:          card.RequireAudioTrack,
		SubtitleTrackIndex:         card.SubtitleTrackIndex,
		SubtitleBurnIn:             card.SubtitleBurnIn,
		SubtitleCodec:              card.SubtitleCodec,
		SubtitleRendition:          card.SubtitleRendition,
		TotalDuration:              card.TotalDuration,
		ThrottleSeconds:            card.ThrottleSeconds,
		RequireReady:               true,
	}
	req.SubtitleRenditionTracks, req.SubtitleRenditionSource = card.SubtitleRenditionTracks, card.SubtitleRenditionSource
	if segment, seekSeconds, ok := playback.ReconstructResumePoint(card, requestedSegment); ok {
		req.StartSegmentNumber = segment
		req.SeekSeconds = seekSeconds
	}
	if playback.IsAudioToAACStereoDownmixV3(req.SourceAudioChannels, req.TargetCodecAudio, req.TargetAudioChannels) {
		req.TargetAudioChannels = 2
		req.AudioRecipeVersion = playback.TransformationAudioToAACRecipeVersionV3
	} else {
		// SourceAudioChannels is a v2 recipe field at the node boundary; an
		// ordinary encode must not carry it, exactly as at a fresh start.
		req.SourceAudioChannels = 0
	}
	return req
}

// rollBackMovedStartV3 releases a start a candidate node refused or failed to
// confirm, in the background so the next candidate is tried at once. The
// release leaves the stored recipe alone, so a tokenless session keeps the card
// its move read. transportID is the resolved transport id (remoteTransportID),
// which a legacy session's empty route field does not name.
func (h *PlaybackHandler) rollBackMovedStartV3(ctx context.Context, transportID, nodeURL, startID string) {
	go h.releaseMovedTransportV3(context.WithoutCancel(ctx), transportID, nodeURL, startID)
}

// releaseMovedTransportV3 stops a move's job on nodeURL without fencing the
// transport id there: the session keeps the id on whichever node runs it, and
// a replica whose copy still names nodeURL must be able to rebuild it. The
// release names the move's start, so when another API server's move has
// started the transport on nodeURL by the time it lands, that job runs on.
func (h *PlaybackHandler) releaseMovedTransportV3(ctx context.Context, transportID, nodeURL, startID string) {
	if err := h.tm.ReleaseRemoteTranscode(ctx, transportID, nodeURL, startID); err != nil {
		slog.WarnContext(ctx, "could not release a moved transcode on its node",
			"component", "api", "node", logredact.SanitizeURL(nodeURL), "transport", transportID, "error", logredact.SanitizeText(err.Error()))
	}
}

// putNodeRecipeIfRouteV3 writes a transport's stored recipe only while the
// session still runs route and has not been stopped on any replica. It holds
// the session lifecycle lock, under which a stop or a replan on this replica
// deletes the recipe of the transport it ends. A user or admin stop on another
// replica writes the shared deny marker before it deletes the recipe, so the
// marker is read before the write and again after it: either that stop's
// delete lands after the write, or the second read sees the marker and the
// write is undone.
// route.TransportID is the resolved transport id, the store key, never the
// empty route field of a legacy session.
func (h *PlaybackHandler) putNodeRecipeIfRouteV3(ctx context.Context, sessionID string, route playback.TranscodeRoute, card playback.RecipeCard) {
	if h == nil || h.NodeRecipeStore == nil || route.TransportID == "" {
		return
	}
	unlock := h.tm.LockSessionLifecycle(sessionID)
	defer unlock()
	current, err := h.sessionMgr.GetSession(sessionID)
	if err != nil || current.TranscodeNodeURL != route.NodeURL || remoteTransportID(current) != route.TransportID {
		return
	}
	// A marker that cannot be read skips the write, but never undoes one:
	// deleting a written card on a read error would cost the session its
	// restart recovery without any stop having happened.
	if stopped, err := h.sessionStopMarkedV3(ctx, sessionID); stopped || err != nil {
		return
	}
	h.putNodeRecipeV3(ctx, route.TransportID, card)
	if stopped, _ := h.sessionStopMarkedV3(ctx, sessionID); stopped {
		h.deleteNodeRecipeV3(ctx, route.TransportID)
	}
}

// stopMarkerReaderV3 reads a session's shared deny marker past the local cache.
type stopMarkerReaderV3 func(ctx context.Context, deny *playback.StreamDeny, sessionID string) (bool, error)

// readStopMarkerV3 holds the reader. Tests replace it; it is atomic because a
// move's detached recipe write from an earlier test can still be reading it.
var readStopMarkerV3 = newStopMarkerReaderV3(func(ctx context.Context, deny *playback.StreamDeny, sessionID string) (bool, error) {
	return deny.Lookup(ctx, sessionID)
})

func newStopMarkerReaderV3(reader stopMarkerReaderV3) *atomic.Pointer[stopMarkerReaderV3] {
	var holder atomic.Pointer[stopMarkerReaderV3]
	holder.Store(&reader)
	return &holder
}

// sessionStopMarkedV3 reports whether a user or admin stop on any replica has
// ended the session, and the error when the marker could not be read.
func (h *PlaybackHandler) sessionStopMarkedV3(ctx context.Context, sessionID string) (bool, error) {
	stopped, err := (*readStopMarkerV3.Load())(context.WithoutCancel(ctx), h.StreamDeny, sessionID)
	if err != nil {
		slog.WarnContext(ctx, "could not read the playback stop marker for a node transcode recipe write",
			"component", "api", "playback_session_id", sessionID, "error", logredact.SanitizeText(err.Error()))
	}
	return stopped, err
}

// releaseMoveReservationV3 gives back the reservation Resolve made for a move,
// leaving alone one a concurrent replan has since made for the same session,
// on any node.
func (h *PlaybackHandler) releaseMoveReservationV3(sessionID string, held nodepool.Reservation) {
	if releaser, ok := h.NodePlanner.(sessionReservationHandleReleaserV3); ok {
		releaser.ReleaseReservation(sessionID, held)
		return
	}
	if releaser, ok := h.NodePlanner.(sessionReservationReleaserV3); ok {
		releaser.ReleaseSession(sessionID)
	}
}

// retireUnreachableTransportV3 asks the node the transport left to drop it, in
// case the node is only unreachable from here and still running FFmpeg. A dead
// node refuses the connection at once; the answer is not waited on. This
// server does not know which start made the job there, so the release names
// none and the node ends only the job it holds when the release arrives.
func (h *PlaybackHandler) retireUnreachableTransportV3(ctx context.Context, nodeURL, transportID string) {
	detached := context.WithoutCancel(ctx)
	go func() {
		if err := h.tm.ReleaseRemoteTranscode(detached, transportID, nodeURL, ""); err != nil {
			// Expected when the node is down. When it is only unreachable from
			// here, its FFmpeg keeps running until the node's idle reaper ends it.
			slog.WarnContext(detached, "could not stop the transcode on the node it moved off; the node's idle reaper will end it if it still runs",
				"component", "api", "node", logredact.SanitizeURL(nodeURL), "transport", transportID, "error", logredact.SanitizeText(err.Error()))
		}
	}()
}
