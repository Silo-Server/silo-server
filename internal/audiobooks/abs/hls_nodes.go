package abs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/httpstream"
	"github.com/Silo-Server/silo-server/internal/logredact"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/nodesource"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/transcodenode"
	"github.com/Silo-Server/silo-server/internal/transcodeproxy"
)

// Transcoded playback on transcode nodes.
//
// With transcode nodes configured, a transcoded session's stream is placed as
// native playback places an HLS remux that converts its audio: the same
// routing policy (playback.routing.remux_execution), planner, capacity,
// drain and health rules, on nodes that advertise
// playback.TransportFeatureAudiobookHLSV1. Audiobookshelf clients reach only
// the API's listener, so the API is always the egress. The /play that
// creates the session starts the stream on the node it picks
// (POST /transcode/start with audiobook_files, one source grant per file, so
// a node without the library mount reads each file through the core), writes
// the node recipe card the node rebuilds the stream from after its own
// restart, and records the node on the session's row. A node that refuses or
// fails the start is left out and the next candidate tried; when none takes
// it, the session runs on the API servers if the policy allows, else it plays
// directly.
//
// Every API server then relays the session's segments to the node the row
// names, once the row says the session is open and unexpired: the stream's
// authority is the Audiobookshelf session, not native playback's copy of it,
// whose end or expiry leaves a stream the API servers run playing too
// (hlsTransportID). A node that cannot be
// reached, or that cannot serve the session while it drains, is unhealthy or
// has left the pool, loses the session: the first server to notice moves it
// to another node, or to the API servers, in one compare-and-set on the row,
// rewrites the recipe card to name the new node, releases the old one, and
// serves the request from the new executor, which rebuilds the stream at the
// requested segment. A draining node's sessions move at their next segment,
// so the drain does not wait for the listener to stop. The playlist is the
// API's own and never touches a node.

const (
	// hlsMaxNodeStarts bounds the nodes one placement tries.
	hlsMaxNodeStarts = 3
	// hlsMaxMoveHops bounds how many dead executors one request moves past.
	hlsMaxMoveHops = 3
	// hlsMoveTimeout bounds one move, which every request for the session
	// waits on.
	hlsMoveTimeout = 30 * time.Second
	// hlsMaxNodeFiles is the most files a book placed on a node may have: a
	// node's rebuild carries a grant per file in an answer it reads at most
	// 1 MiB of. A larger book runs on the API servers.
	hlsMaxNodeFiles = 1000
	// hlsNodeStartTimeout bounds a start on a node, as native playback's
	// start of a stream without tone mapping.
	hlsNodeStartTimeout = playback.ManifestStartupTimeout + 5*time.Second
)

// logComponentKey and logComponent name this package in its log lines.
const (
	logComponentKey = "component"
	logComponent    = "audiobooks"
)

var (
	// errHLSNodeLost is a relay that found the session's node unable to
	// serve it; nothing was written and the session moves.
	errHLSNodeLost = errors.New("transcode node cannot serve the session")
	// errHLSStaleCard is a 404 from a live node that may reflect an
	// unsynchronized Redis recipe card right after a cross-replica move.
	errHLSStaleCard = errors.New("transcode node lacks current recipe card")
	// errHLSNoRoute is a placement or a move with no executor to go to.
	errHLSNoRoute = errors.New("no executor can run the stream")
)

// moveGenRecipeStore is the monotonic generation-fenced subset of
// *noderecipe.Store so stale cross-replica moves cannot overwrite newer cards.
type moveGenRecipeStore interface {
	PutIfMoveGenAtLeast(ctx context.Context, sessionID string, card playback.RecipeCard) (bool, error)
	DeleteIfMoveGenAtLeast(ctx context.Context, sessionID string, moveGen int) (bool, error)
}

// HLSNodes runs transcoded streams on transcode nodes. See the comment at
// the top of this file.
type HLSNodes struct {
	// Planner is native playback's node planner.
	Planner nodepool.SessionPlanner
	// Keys sign the requests to nodes, each with its own key.
	Keys nodeauth.Keyring
	// Grants grant a node each file of a book. Nil grants none, which only
	// tests do.
	Grants nodesource.FileGranter
	// Recipes hold the node recipe cards (noderecipe.Store).
	Recipes HLSRecipeStore
	// RoutingPolicy returns the current playback routing policy.
	RoutingPolicy func() config.PlaybackRoutingPolicy
}

// HLSRecipeStore holds the recipe cards nodes rebuild streams from.
// *noderecipe.Store implements it.
type HLSRecipeStore interface {
	Put(ctx context.Context, transportID string, card playback.RecipeCard) error
	Delete(ctx context.Context, transportID string) error
	playback.NodeRecipeDeleter
}

// hlsNodeLookup finds a pooled transcode node by URL, enabled or not.
// *nodepool.Planner implements it.
type hlsNodeLookup interface {
	TranscodeNodeByURL(nodeURL string) (*nodepool.Node, bool)
}

// hlsTransportID is the id a node runs a session's stream under, in its
// URLs, its recipe card and its stops. It is not the session's own id, which
// native playback's session shares: native playback's end or expiry of that
// session sets a deny marker on its id, and the stream lives as long as the
// Audiobookshelf session, as one the API servers run does.
func hlsTransportID(sid string) string { return sid + "-abs" }

// placeStream decides where a new transcoded session's stream runs and
// starts it there when that is a node. ok is false when no executor may run
// it: the session then plays directly.
func (s *hlsStreams) placeStream(ctx context.Context, sess ABSPlaybackSession, files []*models.MediaFile, startSegment int) (HLSExecutor, bool) {
	if s.nodes == nil {
		return HLSExecutor{}, true
	}
	excluded := map[string]struct{}{}
	for attempt := 0; ; attempt++ {
		decision, err := s.resolveRoute(sess.ID, files, excluded)
		if err != nil || !decision.Selected() {
			slog.WarnContext(ctx, "abs play: no executor for the transcode; playing directly", logComponentKey, logComponent,
				"session_id", sess.ID, "outcome", decision.Outcome, "err", err)
			return HLSExecutor{}, false
		}
		if decision.Shape.Execution != noderouting.ExecutionTranscode {
			return HLSExecutor{}, true
		}
		node := decision.Plan.TranscodeNode
		executor := HLSExecutor{NodeID: node.ID, NodeURL: node.URL, MoveGen: 1}
		err = s.startOnNode(ctx, sess, files, executor, startSegment)
		if err == nil {
			return executor, true
		}
		s.releaseReservation(sess.ID)
		slog.WarnContext(ctx, "abs play: transcode node refused the stream", logComponentKey, logComponent,
			"session_id", sess.ID, "node", logredact.SanitizeURL(node.URL), "err", err)
		excluded[nodepool.NormalizeNodeURL(node.URL)] = struct{}{}
		if attempt+1 >= hlsMaxNodeStarts {
			// Only the API servers are left to try.
			s.excludeAllNodes(excluded)
		}
	}
}

// excludeAllNodes leaves every pooled transcode node out of the next route.
func (s *hlsStreams) excludeAllNodes(excluded map[string]struct{}) {
	if enumerator, ok := s.nodes.Planner.(interface{ TranscodeNodeURLs() []string }); ok {
		for _, nodeURL := range enumerator.TranscodeNodeURLs() {
			excluded[nodepool.NormalizeNodeURL(nodeURL)] = struct{}{}
		}
	}
}

// resolveRoute picks the executor of a session's stream through native
// playback's route resolver: an HLS remux that converts audio, on a node
// that runs audiobook streams and is not excluded, or on the API servers.
// The egress is always the API, whose Audiobookshelf listener the client
// talks to, so the operator's remux egress preference does not apply.
func (s *hlsStreams) resolveRoute(sid string, files []*models.MediaFile, excluded map[string]struct{}) (noderouting.Decision, error) {
	policy := config.DefaultPlaybackRoutingPolicy()
	if s.nodes.RoutingPolicy != nil {
		policy = s.nodes.RoutingPolicy()
	}
	policy.RemuxEgress = config.PlaybackEgressAPIOnly
	tooLarge := len(files) > hlsMaxNodeFiles
	return noderouting.Resolve(noderouting.AdaptSessionPlanner(s.nodes.Planner), noderouting.ResolveRequest{
		Request: noderouting.Request{
			Workload: noderouting.WorkloadRemux, Delivery: noderouting.DeliveryHLSRemux, Policy: policy,
		},
		SessionID:            sid,
		EstimatedBitrateKbps: hlsAudioBitrateKbps,
		TranscodesAudio:      true,
		TranscodeEligible: func(node *nodepool.Node) bool {
			if node == nil || tooLarge {
				return false
			}
			if _, skip := excluded[nodepool.NormalizeNodeURL(node.URL)]; skip {
				return false
			}
			return playback.NodeAdvertisesTransportFeature(node, playback.TransportFeatureAudiobookHLSV1)
		},
	})
}

func (s *hlsStreams) releaseReservation(sid string) {
	if releaser, ok := s.nodes.Planner.(interface{ ReleaseSession(string) }); ok {
		releaser.ReleaseSession(sid)
	}
}

// startOnNode starts a session's stream on a node at startSegment and writes
// the recipe card the node rebuilds it from. A start that fails, or whose
// card cannot be written, leaves nothing running there.
func (s *hlsStreams) startOnNode(ctx context.Context, sess ABSPlaybackSession, files []*models.MediaFile, executor HLSExecutor, startSegment int) error {
	userID, _ := strconv.Atoi(sess.UserID)
	// Work for a node is granted to the id of the key that signs for it.
	grantee, err := nodepool.SignedTranscodeNodeID(s.nodes.Keys, executor.NodeURL)
	if err != nil {
		return fmt.Errorf("sign for the node: %w", err)
	}
	transport := hlsTransportID(sess.ID)
	opts := hlsTranscodeOpts(transport, files, startSegment, s.tm.Config())
	book := make([]transcodenode.AudiobookStartFile, len(files))
	for i, f := range files {
		grant, err := nodesource.GrantFile(ctx, s.nodes.Grants, grantee, f)
		if err != nil {
			return fmt.Errorf("grant the node its source: %w", err)
		}
		book[i] = transcodenode.AudiobookStartFile{MediaFileID: f.ID, SourceGrant: grant, DurationSeconds: fileDuration(f)}
	}
	throttleSeconds := playback.ConfiguredTranscodeThrottleSeconds(ctx, s.throttle)
	req := transcodenode.TranscodeStartRequest{
		SessionID: transport, StartID: uuid.NewString(),
		PlaybackSessionID: sess.ID, UserID: userID, ProfileID: sess.ProfileID, MediaFileID: files[0].ID,
		InputPath: files[0].FilePath, SourceGrant: book[0].SourceGrant, AudiobookFiles: book,
		TargetCodecAudio: opts.TargetCodecAudio, TargetAudioChannels: opts.TargetAudioChannels,
		TargetAudioBitrateKbps: opts.TargetAudioBitrateKbps,
		SegmentDuration:        opts.SegmentDuration, StartSegmentNumber: opts.StartSegmentNumber, SeekSeconds: opts.SeekSeconds,
		TotalDuration: opts.TotalDuration, HWAccel: playback.HWAccelNone,
		ThrottleSeconds: throttleSeconds,
	}
	// The source's channel count changes the bytes only for a surround book
	// mixed down to stereo, which travels as native playback's versioned
	// audio recipe; a node refuses the count otherwise.
	if playback.IsAudioToAACStereoDownmixV3(opts.SourceAudioChannels, opts.TargetCodecAudio, opts.TargetAudioChannels) {
		req.SourceAudioChannels, req.AudioRecipeVersion = opts.SourceAudioChannels, playback.TransformationAudioToAACRecipeVersionV3
	}
	resp, err := s.postStart(ctx, executor.NodeURL, req)
	if err == nil {
		err = errors.Join(transcodenode.ValidateAudiobookAttestation(req, resp),
			transcodenode.ValidateAudioRecipeAttestation(req, resp), transcodenode.ValidateThrottleAttestation(req, resp))
		if err != nil {
			s.tm.StopRemoteTranscode(transport, executor.NodeURL)
		}
	}
	if err != nil {
		return err
	}
	if err := s.writeCardWithThrottle(ctx, sess, files, executor, throttleSeconds); err != nil {
		// Without the card the node could not rebuild the stream after its
		// own restart, nor could a move.
		s.tm.StopRemoteTranscode(transport, executor.NodeURL)
		return fmt.Errorf("write the node recipe: %w", err)
	}
	s.setStartID(sess.ID, nodepool.NormalizeNodeURL(executor.NodeURL), req.StartID)
	return nil
}

// postStart sends a start to a node, reporting a node that cannot be reached
// or is at its own job cap to the planner, and stopping in the background a
// job a node that went silent may have started.
func (s *hlsStreams) postStart(ctx context.Context, nodeURL string, req transcodenode.TranscodeStartRequest) (transcodenode.TranscodeStartResponse, error) {
	var result transcodenode.TranscodeStartResponse
	body, err := json.Marshal(req)
	if err != nil {
		return result, err
	}
	startCtx, cancel := context.WithTimeout(ctx, hlsNodeStartTimeout)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(startCtx, http.MethodPost, nodepool.NodeEndpoint(nodeURL, "/transcode/start"), strings.NewReader(string(body)))
	if err != nil {
		return result, logredact.SanitizeURLError(err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if err := nodeauth.SignTranscode(httpReq, nodeURL, s.nodes.Keys); err != nil {
		return result, err
	}
	resp, err := transcodeproxy.DoNode(transcodeproxy.NodeClient(), httpReq, nodeURL, "transcode_start")
	if err != nil {
		nodepool.ReportConnectFailure(s.nodes.Planner, nodeURL, err)
		s.tm.StopRemoteTranscodeAfterFailure(req.SessionID, nodeURL, err)
		return result, logredact.SanitizeURLError(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusAccepted {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		if nodepool.RefusedAtCapacity(resp) {
			nodepool.ReportAtCapacity(s.nodes.Planner, nodeURL)
		}
		return result, fmt.Errorf("transcode start answered %d", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&result); err != nil {
		s.tm.StopRemoteTranscode(req.SessionID, nodeURL)
		return result, fmt.Errorf("decode the transcode start answer: %w", err)
	}
	return result, nil
}

// hlsNodeCard is the recipe card a node rebuilds a session's stream from:
// the stream from the start of the book, which a rebuild seeks to the
// segment requested, bound to the node by its id.
func hlsNodeCard(sess ABSPlaybackSession, files []*models.MediaFile, executor HLSExecutor, cfg playback.TranscodeRuntimeConfig, throttleSeconds int) playback.RecipeCard {
	userID, _ := strconv.Atoi(sess.UserID)
	card := playback.NewRecipeCard(userID, sess.ProfileID, files[0].ID, executor.NodeURL, hlsTranscodeOpts(hlsTransportID(sess.ID), files, 0, cfg))
	card.OriginalStartedAt = sess.StartedAt
	card.RoutingWorkload = string(noderouting.WorkloadRemux)
	card.RoutingExecution = string(noderouting.ExecutionTranscode)
	card.RoutingExecutionNodeID = executor.NodeID
	card.RoutingEgress = string(noderouting.EgressAPI)
	card.ThrottleSeconds = throttleSeconds
	card.MoveGeneration = executor.MoveGen
	return card
}

// serveSegmentFrom answers one segment of a session from where its stream
// runs: a node, through a relay that moves the stream when the node cannot
// serve it, or this server.
func (h *Handler) serveSegmentFrom(w http.ResponseWriter, r *http.Request, sess HLSSession, files []*models.MediaFile, segment int) {
	s, ctx := h.hls, r.Context()
	executor := sess.Executor
	if executor.Remote() && s.nodes == nil {
		// This server was started without transcode nodes; it serves the
		// stream itself, on the same timeline.
		executor = HLSExecutor{}
	}
	if executor.Remote() && s.nodeDraining(executor.NodeURL) {
		// Moved at a segment boundary, so the drain need not wait for the
		// listener to stop. With nowhere to go the node keeps serving.
		if next, err := s.moveStream(ctx, sess, files, executor, nil); err == nil {
			executor = next
		}
	}
	var failed []string
	syncedCard := false
	for hop := 0; ; {
		if !executor.Remote() {
			s.serveSegment(w, r, sess.ID, files, segment)
			return
		}
		allowCardSync := !syncedCard && s.store != nil
		err := s.relaySegment(w, r, executor.NodeURL, hlsTransportID(sess.ID), segment, allowCardSync)
		if errors.Is(err, errHLSStaleCard) {
			syncedCard = true
			latest, reloadErr := s.store.GetTranscodePlaybackSession(ctx, sess.ID)
			if reloadErr != nil || latest.ClosedAt != nil || publicTrackSessionExpired(latest.ABSPlaybackSession, time.Now()) {
				writeABSStatus(w, http.StatusNotFound)
				return
			}
			_ = s.writeCard(ctx, latest.ABSPlaybackSession, files, latest.Executor)
			sess = latest
			executor = latest.Executor
			continue
		}
		if !errors.Is(err, errHLSNodeLost) {
			return
		}
		if ctx.Err() != nil {
			writeABSStatus(w, http.StatusNotFound)
			return
		}
		if hop >= hlsMaxMoveHops {
			writeABSStatus(w, http.StatusServiceUnavailable)
			return
		}
		hop++
		slog.WarnContext(ctx, "abs hls: transcode node cannot serve the session", logComponentKey, logComponent,
			"session_id", sess.ID, "node", logredact.SanitizeURL(executor.NodeURL), "err", err)
		next, moveErr := s.moveStream(ctx, sess, files, executor, failed)
		if moveErr != nil {
			if ctx.Err() != nil {
				writeABSStatus(w, http.StatusNotFound)
				return
			}
			slog.WarnContext(ctx, "abs hls: could not move the stream off the node", logComponentKey, logComponent,
				"session_id", sess.ID, "node", logredact.SanitizeURL(executor.NodeURL), "err", moveErr)
			status := http.StatusServiceUnavailable
			if errors.Is(moveErr, ErrNotFound) {
				status = http.StatusNotFound // closed meanwhile
			}
			writeABSStatus(w, status)
			return
		}
		failed = append(failed, executor.NodeURL)
		executor = next
	}
}

// nodeDraining reports whether the pool has the node at nodeURL draining.
func (s *hlsStreams) nodeDraining(nodeURL string) bool {
	lookup, ok := s.nodes.Planner.(hlsNodeLookup)
	if !ok {
		return false
	}
	node, found := lookup.TranscodeNodeByURL(nodeURL)
	return found && node.Draining()
}

// nodeLost reports whether a node that answered a segment with status has
// lost the session for good: a 404 or 503 from a node the pool no longer
// gives work to (draining, unhealthy, disabled or gone), which rebuilds
// nothing more.
func (s *hlsStreams) nodeLost(nodeURL string, status int) bool {
	if status != http.StatusNotFound && status != http.StatusServiceUnavailable {
		return false
	}
	lookup, ok := s.nodes.Planner.(hlsNodeLookup)
	if !ok {
		return false
	}
	node, found := lookup.TranscodeNodeByURL(nodeURL)
	return !found || !node.TakesNewWork()
}

// relaySegment relays one segment from the node at nodeURL, which rebuilds
// the stream from its recipe card when it lost it. It returns errHLSNodeLost,
// having written nothing, when the node cannot be reached or cannot serve the
// session (nodeLost); errHLSStaleCard on a first 404 from a live node when
// allowCardSync is true; and writes every other outcome returning nil.
func (s *hlsStreams) relaySegment(w http.ResponseWriter, r *http.Request, nodeURL, transport string, segment int, allowCardSync bool) error {
	ctx := r.Context()
	path := "/transcode/" + url.PathEscape(transport) + "/segment/" + fmt.Sprintf("seg_%05d.ts", segment)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, nodepool.NodeEndpoint(nodeURL, path), nil)
	if err != nil {
		writeABSStatus(w, http.StatusInternalServerError)
		return nil
	}
	if err := nodeauth.SignTranscode(req, nodeURL, s.nodes.Keys); err != nil {
		// Unavailable to this server, not moved: a registry that is empty or
		// stale here could sign for no node at all.
		if transcodeproxy.NodeUnsignable(err) {
			transcodeproxy.WarnNodeUnsignable(ctx, logComponent, nodeURL, err)
		}
		writeABSStatus(w, http.StatusServiceUnavailable)
		return nil
	}
	transcodeproxy.PrepareRequest(req, r)
	resp, err := transcodeproxy.DoNode(transcodeproxy.NodeClient(), req, nodeURL, "stream")
	if err != nil {
		nodepool.ReportConnectFailure(s.nodes.Planner, nodeURL, err)
		if ctx.Err() != nil {
			writeABSStatus(w, http.StatusNotFound)
			return nil
		}
		if nodepool.IsConnectFailure(err) {
			return fmt.Errorf("%w: %w", errHLSNodeLost, logredact.SanitizeURLError(err))
		}
		writeABSStatus(w, http.StatusServiceUnavailable)
		return nil
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case s.nodeLost(nodeURL, resp.StatusCode):
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("%w: answered %d", errHLSNodeLost, resp.StatusCode)
	case resp.StatusCode == http.StatusNotFound && allowCardSync:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return errHLSStaleCard
	case transcodeproxy.NodeRefusedRelay(resp.StatusCode):
		transcodeproxy.WarnNodeRefusedRelay(ctx, logComponent, nodeURL, resp.StatusCode, s.nodes.Keys)
		writeABSStatus(w, http.StatusServiceUnavailable)
		return nil
	case resp.StatusCode == http.StatusGone:
		// The session was denied: over, as a closed session is.
		writeABSStatus(w, http.StatusNotFound)
		return nil
	}
	generation := resp.Header.Get(transcodeproxy.GenerationHeader)
	transcodeproxy.CopyResponseHeaders(w.Header(), resp.Header)
	w.Header().Del("Pragma")
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent {
		w.Header().Set("Content-Type", hlsSegmentMimeType)
	}
	setABSMediaNoStore(w.Header(), hlsCacheControl)
	sw := httpstream.NewRollingDeadlineWriter(w)
	sw.WriteHeader(resp.StatusCode)
	if r.Method == http.MethodHead {
		return nil
	}
	if _, err := io.Copy(sw, resp.Body); err != nil {
		if ctx.Err() == nil {
			// A clean end would let the client take a short segment as whole.
			panic(http.ErrAbortHandler)
		}
		return nil
	}
	if generation != "" && r.Method == http.MethodGet && sw.CompletedFullResponse(transcodeproxy.FullRepresentationSize(resp)) {
		_ = http.NewResponseController(w).Flush()
		transcodeproxy.AcknowledgeAsync(ctx, transcodeproxy.NodeClient(), nodepool.NodeEndpoint(nodeURL, ""), path, s.nodes.Keys, generation, func(err error) {
			slog.WarnContext(context.WithoutCancel(ctx), "abs hls: acknowledge segment", logComponentKey, logComponent, "transport", transport, "err", err)
		})
	}
	return nil
}

// moveStream moves a session's stream off dead, which cannot serve it, and
// returns where it runs now. failed are nodes the caller already found
// unable to serve it, which the move leaves out too. Concurrent callers on
// this server share one move; across servers the row's compare-and-set
// settles it, and a server whose move loses follows the winner's.
func (s *hlsStreams) moveStream(ctx context.Context, sess HLSSession, files []*models.MediaFile, dead HLSExecutor, failed []string) (HLSExecutor, error) {
	key := sess.ID + "\x00" + nodepool.NormalizeNodeURL(dead.NodeURL)
	detached := context.WithoutCancel(ctx)
	results := s.moves.DoChan(key, func() (any, error) {
		moveCtx, cancel := context.WithTimeout(detached, hlsMoveTimeout)
		defer cancel()
		return s.doMove(moveCtx, sess, files, dead, failed)
	})
	select {
	case result := <-results:
		if result.Err != nil {
			return HLSExecutor{}, result.Err
		}
		executor, _ := result.Val.(HLSExecutor)
		return executor, nil
	case <-ctx.Done():
		return HLSExecutor{}, ctx.Err()
	}
}

func (s *hlsStreams) doMove(ctx context.Context, sess HLSSession, files []*models.MediaFile, dead HLSExecutor, failed []string) (HLSExecutor, error) {
	excluded := map[string]struct{}{nodepool.NormalizeNodeURL(dead.NodeURL): {}}
	for _, nodeURL := range failed {
		excluded[nodepool.NormalizeNodeURL(nodeURL)] = struct{}{}
	}
	decision, err := s.resolveRoute(sess.ID, files, excluded)
	if err != nil {
		return HLSExecutor{}, err
	}
	if !decision.Selected() {
		return HLSExecutor{}, fmt.Errorf("%w: %s", errHLSNoRoute, decision.Outcome)
	}
	next := HLSExecutor{}
	if decision.Shape.Execution == noderouting.ExecutionTranscode {
		next = HLSExecutor{NodeID: decision.Plan.TranscodeNode.ID, NodeURL: decision.Plan.TranscodeNode.URL}
	}
	current, moved, err := s.store.MoveTranscodePlaybackSession(ctx, sess.ID, dead, next)
	if err != nil {
		s.releaseReservation(sess.ID)
		return current, err
	}
	if !moved {
		// Another server moved the stream first. Sync Redis monotonically by
		// MoveGen before relaying so the Postgres-before-Redis window cannot
		// leave the winning node without its card.
		s.releaseReservation(sess.ID)
		_ = s.writeCard(ctx, sess.ABSPlaybackSession, files, current)
		return current, nil
	}
	next = current
	// The card names the new node before anything else is told, so the node
	// rebuilds the stream from it, after its own restart too, and the node
	// the stream left can no longer.
	if err := s.writeCard(ctx, sess.ABSPlaybackSession, files, next); err != nil {
		if _, _, undoErr := s.store.MoveTranscodePlaybackSession(ctx, sess.ID, next, dead); undoErr != nil {
			err = errors.Join(err, undoErr)
		}
		s.releaseReservation(sess.ID)
		return HLSExecutor{}, err
	}
	if !next.Remote() {
		s.releaseReservation(sess.ID)
	}
	s.noteExecutor(sess.ID, next)
	s.retire(ctx, sess.ID, dead)
	to := []any{"executor", string(decision.Shape.Execution)}
	if next.Remote() {
		to = append(to, "to_node", logredact.SanitizeURL(next.NodeURL))
	}
	slog.WarnContext(ctx, "abs hls: moved a transcoded stream off a node", append([]any{
		logComponentKey, logComponent, "session_id", sess.ID, "from_node", logredact.SanitizeURL(dead.NodeURL)}, to...)...)
	return next, nil
}

// writeCard points the session's node recipe card at executor, or deletes it
// when the API servers run the stream: a card naming a node the stream left
// must not let that node rebuild it.
func (s *hlsStreams) writeCard(ctx context.Context, sess ABSPlaybackSession, files []*models.MediaFile, executor HLSExecutor) error {
	return s.writeCardWithThrottle(ctx, sess, files, executor, playback.ConfiguredTranscodeThrottleSeconds(ctx, s.throttle))
}

func (s *hlsStreams) writeCardWithThrottle(ctx context.Context, sess ABSPlaybackSession, files []*models.MediaFile, executor HLSExecutor, throttleSeconds int) error {
	transport := hlsTransportID(sess.ID)
	if !executor.Remote() {
		if fenced, ok := s.nodes.Recipes.(moveGenRecipeStore); ok && executor.MoveGen > 0 {
			_, err := fenced.DeleteIfMoveGenAtLeast(ctx, transport, executor.MoveGen)
			return err
		}
		return s.nodes.Recipes.Delete(ctx, transport)
	}
	card := hlsNodeCard(sess, files, executor, s.tm.Config(), throttleSeconds)
	if fenced, ok := s.nodes.Recipes.(moveGenRecipeStore); ok && executor.MoveGen > 0 {
		_, err := fenced.PutIfMoveGenAtLeast(ctx, transport, card)
		return err
	}
	return s.nodes.Recipes.Put(ctx, transport, card)
}

// retire asks the node a stream left to drop it, in the background, in case
// the node is only unreachable from here. It is a release: the node does not
// fence the session id, so a later move back to it works, and it leaves the
// card, which already names the new executor.
func (s *hlsStreams) retire(ctx context.Context, sid string, node HLSExecutor) {
	startID := s.takeStartID(sid, nodepool.NormalizeNodeURL(node.NodeURL))
	detached := context.WithoutCancel(ctx)
	go func() {
		releaseCtx, cancel := context.WithTimeout(detached, hlsMoveTimeout)
		defer cancel()
		if err := s.tm.ReleaseRemoteTranscode(releaseCtx, hlsTransportID(sid), node.NodeURL, startID); err != nil {
			slog.InfoContext(detached, "abs hls: could not release the stream on the node it moved off", logComponentKey, logComponent,
				"session_id", sid, "node", logredact.SanitizeURL(node.NodeURL), "err", err)
		}
	}()
}

// noteExecutor records where a session's stream runs on this server's native
// session, when it holds it, for the live-session views. It records the
// route only, not the native session's transcode node: the stream's life is
// the Audiobookshelf session's, as for a stream the API servers run, so
// native playback's own expiry or end of the session must not stop and fence
// it on the node while the client can still ask for segments.
func (s *hlsStreams) noteExecutor(sid string, executor HLSExecutor) {
	setter, ok := s.native.(interface {
		SetNodeRoutingAssignment(sessionID string, assignment playback.NodeRoutingAssignment) error
	})
	if !ok {
		return
	}
	assignment := playback.NodeRoutingAssignment{
		Workload: string(noderouting.WorkloadRemux), Execution: string(noderouting.ExecutionAPI),
		Egress: string(noderouting.EgressAPI),
	}
	if executor.Remote() {
		assignment.Execution = string(noderouting.ExecutionTranscode)
		assignment.ExecutionNodeID, assignment.ExecutionNodeURL = executor.NodeID, executor.NodeURL
	}
	_ = setter.SetNodeRoutingAssignment(sid, assignment)
}

// stopRemote stops a closed session's stream on the node its row names, if
// any: the card is deleted, so the node cannot rebuild it, and the node is
// told to stop.
func (s *hlsStreams) stopRemote(ctx context.Context, sid string) {
	s.stopRemoteSession(ctx, ABSPlaybackSession{ID: sid})
}

// stopRemoteSession stops a closed or deleted session's remote HLS transcode,
// using sess.TranscodeNodeURL directly when available (for deleted rows) and
// otherwise looking up the row. Always deletes any recipe card and releases
// the planner reservation.
func (s *hlsStreams) stopRemoteSession(ctx context.Context, sess ABSPlaybackSession) {
	if s.nodes == nil {
		return
	}
	nodeURL := sess.TranscodeNodeURL
	if nodeURL == "" && s.store != nil {
		if row, err := s.store.GetTranscodePlaybackSession(ctx, sess.ID); err == nil && row.Executor.Remote() {
			nodeURL = row.Executor.NodeURL
		}
	}
	if nodeURL != "" {
		s.tm.StopRemoteTranscode(hlsTransportID(sess.ID), nodeURL)
	}
	if s.nodes.Recipes != nil {
		_ = s.nodes.Recipes.Delete(ctx, hlsTransportID(sess.ID))
	}
	s.clearStartID(sess.ID)
	s.releaseReservation(sess.ID)
}
