package handlers

import (
	"context"
	"errors"
	"log/slog"
	"time"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// The API keeps every native session's committed recipe card in
// SessionRecipeStore, so a server that lost its copy of the session (a restart,
// or another API replica) can rebuild it for the owner. Two requests need it:
//
//   - A media request of a header-authenticated attempt, which publishes no
//     stream token, so nothing the client sends describes the session. Every
//     other attempt's media request carries the card in its token.
//   - A control ticket or handshake, which carries no token for any attempt. It
//     can be the only request that reaches the API: a proxy serves the media, or
//     the player already holds the whole file (restoreControlledSessionV3).
//
// The durable v3 attempt row stays the authority on whether the card may still
// be used: it must name the same plan, belong to the caller and selected
// profile, and not be stopped.

// sessionRecipeReadTimeoutV3 bounds a recipe read: a Redis that stops answering
// must not hold a control ticket, or a replan and the locks it has taken.
const sessionRecipeReadTimeoutV3 = 2 * time.Second

// sessionRecipeStoreV3 is the session-recipe key space (*noderecipe.Store): a
// recipe store whose reads also report when Redis could not be read, so an
// outage is not answered as a missing session.
type sessionRecipeStoreV3 interface {
	recipeCardStoreV3
	Lookup(ctx context.Context, key string) (*playback.RecipeCard, bool, error)
}

// recordSessionRecipeV3 stores the recovery card of a transport that has just
// committed under planID. The builders attach the base
// card; the routing comes from the live session the commit produced, read under
// its lifecycle lock, so a stop or an executor move that lands between the
// commit and this write is not overwritten with the transport's earlier view.
//
// Best effort, like the node recipe: a failed write only costs this session its
// restart recovery, and the plan binding keeps the card it failed to replace
// from rebuilding the superseded transport.
func (h *PlaybackHandler) recordSessionRecipeV3(ctx context.Context, planID string, transport *preparedTransportV3) {
	if h == nil || transport == nil || transport.sessionRecipe == nil || planID == "" ||
		h.SessionRecipeStore == nil || !h.SessionRecipeStore.Enabled() {
		return
	}
	card := *transport.sessionRecipe
	unlock := h.tm.LockSessionLifecycle(card.SessionID)
	defer unlock()
	current, err := h.sessionMgr.GetSession(card.SessionID)
	if err != nil || current.TranscodeTransportID != transport.transportID {
		return
	}
	card.PlanID = planID
	card.RequireMediaAuthorization = current.RequireMediaAuthorization
	card.RequestedMediaFileID = current.RequestedMediaFileID
	card.DisableProgressPersistence = current.DisableProgressPersistence
	stampLiveRouteV3(&card, current)
	h.putSessionRecipeV3(ctx, card)
}

// stampLiveRouteV3 copies the executor and routing a live session runs on onto
// its recovery card, which a rebuilt session relays and enforces from.
func stampLiveRouteV3(card *playback.RecipeCard, current *playback.Session) {
	card.TranscodeNodeURL = current.TranscodeNodeURL
	card.TranscodeTransportID = current.TranscodeTransportID
	card.RoutingWorkload = current.RoutingWorkload
	card.RoutingExecution = current.RoutingExecution
	card.RoutingExecutionNodeID = current.RoutingExecutionNodeID
	card.RoutingEgress = current.RoutingEgress
	card.RoutingEgressNodeID = current.RoutingEgressNodeID
	card.MediaTransport = current.MediaTransport
	card.PathGeneration = current.PathGeneration
}

// sessionRecipeCardV3 is a builder's base card for the recovery copy, with the
// client metadata stored cards carry so a rebuilt session keeps its label in
// the admin views. The adaptation reasons and subtitle come from the plan being
// committed: the session still holds the previous plan's while its transport
// is built.
func sessionRecipeCardV3(card playback.RecipeCard, session *playback.Session, result playback.PlannerResultV3) *playback.RecipeCard {
	card.ClientName = session.ClientName
	card.ClientVersion = session.ClientVersion
	card.ClientBuild = session.ClientBuild
	card.ClientChannel = session.ClientChannel
	card.ClientUserAgent = session.ClientUserAgent
	card.DeviceID = session.DeviceID
	card.DevicePlatform = session.DevicePlatform
	card.AdaptationReasons = result.AdaptationReasons
	card.Subtitle = playback.SessionSubtitleFromPlanV3(result.Plan)
	return &card
}

// clientRecipeCard is the card a serve loader returned when the client carried
// it in a stream token (claims are only decoded from one), or nil for the API's
// own recovery card. A transcode move treats a client card as authoritative and
// leaves the node store alone; a tokenless session must keep that store current.
func clientRecipeCard(card *playback.RecipeCard, claims *streamtoken.Claims) *playback.RecipeCard {
	if claims == nil {
		return nil
	}
	return card
}

func (h *PlaybackHandler) putSessionRecipeV3(ctx context.Context, card playback.RecipeCard) {
	putCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), nodeRecipeWriteTimeoutV3)
	defer cancel()
	if err := h.SessionRecipeStore.Put(putCtx, card.SessionID, card); err != nil {
		slog.WarnContext(ctx, "persist session recipe failed; this session cannot survive an API restart",
			"component", "api", "playback_session_id", card.SessionID, "error", err)
	}
}

// reusedSessionRecipeV3 is the card a sidecar-only replan carries forward. The
// transport and its bytes are unchanged, but the plan id is new, so the stored
// card has to be recorded again under it or recovery would refuse it.
func (h *PlaybackHandler) reusedSessionRecipeV3(ctx context.Context, sessionID, currentPlanID string) *playback.RecipeCard {
	if h == nil || h.SessionRecipeStore == nil || !h.SessionRecipeStore.Enabled() {
		return nil
	}
	readCtx, cancel := context.WithTimeout(ctx, sessionRecipeReadTimeoutV3)
	defer cancel()
	card, ok := h.SessionRecipeStore.Get(readCtx, sessionID)
	if !ok || card == nil || card.SessionID != sessionID || card.PlanID != currentPlanID {
		return nil
	}
	return card
}

// followSessionRecipeMoveV3 points the stored recovery card at the executor a
// transcode moved to. A rebuilt session relays to the node named here, so a
// card left on the dead node would send the next restart back to it. moved is
// the card the move started the transport from; the plan binding, client label
// and progress policy stay those of the stored card, and the route is the live
// session's.
func (h *PlaybackHandler) followSessionRecipeMoveV3(ctx context.Context, sessionID string, moved playback.RecipeCard) {
	if h == nil || h.SessionRecipeStore == nil || !h.SessionRecipeStore.Enabled() {
		return
	}
	unlock := h.tm.LockSessionLifecycle(sessionID)
	defer unlock()
	current, err := h.sessionMgr.GetSession(sessionID)
	if err != nil || remoteTransportID(current) != moved.TranscodeTransportID {
		return
	}
	readCtx, cancel := context.WithTimeout(ctx, sessionRecipeReadTimeoutV3)
	defer cancel()
	stored, ok := h.SessionRecipeStore.Get(readCtx, sessionID)
	if !ok || stored == nil || stored.TranscodeTransportID != moved.TranscodeTransportID {
		return
	}
	next := moved
	next.SessionID = sessionID
	next.PlanID = stored.PlanID
	next.RequireMediaAuthorization = stored.RequireMediaAuthorization
	next.RequestedMediaFileID = stored.RequestedMediaFileID
	next.DisableProgressPersistence = stored.DisableProgressPersistence
	next.ClientName = stored.ClientName
	next.ClientVersion = stored.ClientVersion
	next.ClientBuild = stored.ClientBuild
	next.ClientChannel = stored.ClientChannel
	next.ClientUserAgent = stored.ClientUserAgent
	next.DeviceID = stored.DeviceID
	next.DevicePlatform = stored.DevicePlatform
	stampLiveRouteV3(&next, current)
	h.putSessionRecipeV3(ctx, next)
}

// deleteSessionRecipeV3 drops a session's recovery card where the session
// ends: on a user's stop and on an abort. A replica that ends an attempt it does
// not hold, or a teardown that ends the attempt without either, leaves the card
// to its TTL; the stopped attempt refuses it everywhere regardless.
func (h *PlaybackHandler) deleteSessionRecipeV3(ctx context.Context, sessionID string) {
	if h != nil {
		deleteSessionRecipeV3(ctx, h.SessionRecipeStore, sessionID)
	}
}

func deleteSessionRecipeV3(ctx context.Context, recipes recipeCardStoreV3, sessionID string) {
	if recipes == nil || sessionID == "" {
		return
	}
	if err := deleteRecipeCardV3(ctx, recipes, sessionID); err != nil {
		slog.WarnContext(ctx, "failed to drop the session recipe",
			"component", "api", "playback_session_id", sessionID, "error", err)
	}
}

// Session recipes, proxy grants and node recipes need the same bounded
// deletion after the initiating client has gone away.
func deleteRecipeCardV3(ctx context.Context, store recipeCardStoreV3, key string) error {
	deleteCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), nodeRecipeWriteTimeoutV3)
	defer cancel()
	return store.Delete(deleteCtx, key)
}

// storedSessionRecipeV3 returns the recovery card a media request may rebuild a
// header-authenticated session from, or nil. An attempt that negotiated stream
// tokens must present one, so its card is not offered here. Neither is a
// proxy-served one: the API does not serve that media.
func storedSessionRecipeV3(ctx context.Context, recipes sessionRecipeStoreV3, attempts playback.PlanStoreV3, sessionID string, userID int) (*playback.RecipeCard, error) {
	card, record, err := ownedSessionRecipeV3(ctx, recipes, attempts, sessionID, userID)
	if err != nil || card == nil || !card.RequireMediaAuthorization ||
		card.RoutingEgress == string(noderouting.EgressProxy) ||
		!playback.HasFeatureV3(record.NormalizedRequest.ClientFeatures, playback.FeatureHeaderAuthenticatedMediaV3) {
		return nil, err
	}
	return card, nil
}

// ownedSessionRecipeV3 returns the recovery card of a session this process has
// no live copy of, with the attempt it was checked against, or nil. It answers
// only an authenticated caller, and only while the durable attempt still names
// the card's plan, belongs to that caller and selected profile, has not
// expired, and has not been stopped. Everything it checks happens before a
// session is registered or an executor started. An error means Redis or the
// attempt row could not be read: the caller answers a retryable failure rather
// than telling the client its session is gone.
func ownedSessionRecipeV3(ctx context.Context, recipes sessionRecipeStoreV3, attempts playback.PlanStoreV3, sessionID string, userID int) (*playback.RecipeCard, *playback.AttemptRecordV3, error) {
	if userID == 0 || sessionID == "" || recipes == nil || !recipes.Enabled() || attempts == nil {
		return nil, nil, nil
	}
	readCtx, cancel := context.WithTimeout(ctx, sessionRecipeReadTimeoutV3)
	defer cancel()
	card, ok, err := recipes.Lookup(readCtx, sessionID)
	if err != nil {
		return nil, nil, err
	}
	if !ok || card == nil || card.SessionID != sessionID || card.UserID != userID || card.PlanID == "" {
		return nil, nil, nil
	}
	record, err := attempts.GetAttempt(ctx, sessionID)
	if err != nil {
		if errors.Is(err, playback.ErrSessionNotFound) {
			return nil, nil, nil
		}
		slog.WarnContext(ctx, "could not read the playback attempt to recover its session",
			"component", "api", "playback_session_id", sessionID, "error", err)
		return nil, nil, err
	}
	if record == nil || record.StoppedAt != nil || record.CurrentPlanID != card.PlanID ||
		record.UserID != userID || record.ProfileID != card.ProfileID ||
		(!record.ExpiresAt.IsZero() && time.Now().After(record.ExpiresAt)) {
		return nil, nil, nil
	}
	if profileID := apimw.GetProfileID(ctx); profileID != "" && profileID != record.ProfileID {
		return nil, nil, nil
	}
	// The card was frozen before the transport attached its sidecar, and an
	// executor move rewrites it from the moved transport; the plan it is bound
	// to says what the session shows.
	card.PreparingParty = record.PartyPreparationRevision != 0
	card.Subtitle = playback.SessionSubtitleFromPlanV3(&record.CurrentPlan)
	// A direct play's card names no audio track, and the play's history does.
	if audio := record.CurrentPlan.SelectedTracks.Audio; card.PlayMethod == playback.PlayDirect && audio != nil && audio.Index != nil {
		card.AudioTrackIndex = *audio.Index
	}
	return card, record, nil
}

func (h *PlaybackHandler) storedSessionRecipeV3(ctx context.Context, sessionID string, userID int) (*playback.RecipeCard, error) {
	return storedSessionRecipeV3(ctx, h.SessionRecipeStore, h.PlanStoreV3, sessionID, userID)
}

func (h *StreamHandler) storedSessionRecipeV3(ctx context.Context, sessionID string, userID int) (*playback.RecipeCard, error) {
	return storedSessionRecipeV3(ctx, h.SessionRecipeStore, h.PlanStoreV3, sessionID, userID)
}

// restoreControlledSessionV3 rebuilds this server's copy of a live session for
// its owner's control ticket or handshake and reports whether there is one now.
// The caller has checked that the attempt is live and the owner's. The checks a
// media request's rebuild makes apply here too: the deny marker, the attempt
// and its current plan, and the account's stream limits.
func (h *PlaybackHandler) restoreControlledSessionV3(ctx context.Context, sessionID string, userID int) (bool, error) {
	if h.StreamDeny.Denied(ctx, sessionID) {
		return false, nil
	}
	card, record, err := ownedSessionRecipeV3(ctx, h.SessionRecipeStore, h.PlanStoreV3, sessionID, userID)
	if err != nil || card == nil {
		return false, err
	}
	session, inserted := h.tm.RestoreForControl(ctx, *card, userID, record.LastSample)
	if !inserted {
		return session != nil, nil
	}
	// A card has no mark for media a proxy serves. Without it, a gap in the
	// player's reports would drop a copy whose media is still flowing.
	h.applyRemoteTransportMarkV3(ctx, sessionID, card.RoutingEgress == string(noderouting.EgressProxy))
	if !h.confirmRestoredSessionV3(ctx, sessionID, card.PlanID, record.LastSample) {
		h.tm.RollbackRestored(session)
		return false, nil
	}
	return true, nil
}

// confirmRestoredSessionV3 reads the attempt again now that its copy is
// registered. It reports false when a stop or a replan on another server landed
// since the first read: that server found no copy here to end or update. It
// also applies progress accepted since restored. A failed read keeps the copy,
// which passed every check a moment ago.
func (h *PlaybackHandler) confirmRestoredSessionV3(ctx context.Context, sessionID, planID string, restored *playback.ProgressSampleV3) bool {
	// Progress writes its copy under this lock after committing the row, so a
	// newer sample than the one read here is applied after it.
	unlock := h.progressSideEffectLock(sessionID)
	defer unlock()
	record, err := h.PlanStoreV3.GetAttempt(ctx, sessionID)
	if err != nil && !errors.Is(err, playback.ErrSessionNotFound) {
		slog.WarnContext(ctx, "could not confirm a restored playback session",
			"component", "api", "playback_session_id", sessionID, "error", err)
		return true
	}
	if err != nil || record == nil || record.StoppedAt != nil || record.CurrentPlanID != planID {
		return false
	}
	latest := record.LastSample
	if latest == nil || record.PartyPreparationRevision != 0 || restored != nil && latest.Sequence <= restored.Sequence {
		return true
	}
	if mgr, ok := h.sessionMgr.(interface {
		UpdateProgressSample(string, playback.ProgressSampleV3) error
	}); ok {
		return mgr.UpdateProgressSample(sessionID, *latest) == nil
	}
	return true
}
