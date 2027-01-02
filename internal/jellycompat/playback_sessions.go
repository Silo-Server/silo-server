package jellycompat

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/watchsync"
)

// ErrTerminalClaimUnavailable means a staged terminal event still exists but
// another process owns its delivery lease (or already sent its fallback).
var ErrTerminalClaimUnavailable = errors.New("compat terminal event claim unavailable")

// PlaybackSession stores compat-owned playback negotiation state before the
// native Silo playback session starts.
type PlaybackSession struct {
	ID          string
	CompatToken string
	// ClientDeviceID identifies the Jellyfin client installation that created
	// this negotiation. Stock Jellyfin Web can issue a second PlaybackInfo
	// request for the same play before it starts either response; the newer
	// negotiation replaces an older, still-unstarted one from the same device.
	ClientDeviceID string
	// ClientName and ClientVersion come from the MediaBrowser header of the
	// PlaybackInfo request. Players that open the stream URL directly (a
	// <video> element authenticated by api_key, or a client that sends no
	// credentials) don't send that header, so the native session falls back
	// to these; see withNegotiatedClientInfo.
	ClientName    string
	ClientVersion string
	// ClientIP is the resolved address that negotiated this play. Static
	// and subtitle streams from clients that send no credentials (Findroid,
	// Rivulet before 1.4.0) are granted only to the same address; see FindStreamGrants.
	ClientIP string
	// ClientPeer is the transport peer host of that request, before forwarding
	// headers were applied.
	ClientPeer  string
	ItemID      string
	RouteItemID string
	// StaticSourceID is the single media source selected when an on-the-fly
	// Static=true play skipped PlaybackInfo. Unselected versions retained in
	// MediaSources must not act as route aliases for that static session.
	StaticSourceID string
	// NegotiationVariant identifies the playback-affecting source and track
	// selections. Duplicate PlaybackInfo calls replace only an equivalent
	// unstarted variant, so a subtitle switch cannot invalidate the URL the
	// client is about to open.
	NegotiationVariant string
	// ClientPlaySessionID records the client's own generated PlaySessionId
	// when it differs from ours (Static=true direct play skips PlaybackInfo,
	// so the client never learns the server id). Playback reports carrying
	// that id resolve to this session directly instead of by ambiguous route.
	// An ID-less stream can stay on an earlier play than the one its client
	// reports under; that newer negotiation's id is recorded here too.
	ClientPlaySessionID string
	// ClientNegotiatedAt is when the negotiation ClientPlaySessionID names was
	// created. Zero means the id is the client's own, which no negotiation may
	// replace.
	ClientNegotiatedAt time.Time
	// PreferenceKey is the series (or movie) id the play's remembered audio
	// and subtitle tracks are saved under; empty saves none. Only PlaybackInfo
	// sets it: a static play never offered the client its defaults, so its
	// reports cannot tell a pick from the client's own choice.
	PreferenceKey      string
	UserID             string
	InitialSeekSeconds float64
	MediaSources       []PlaybackMediaSource
	// UpstreamMediaFileID survives API restarts so previews can follow the
	// selected source without consulting a process-local native session.
	UpstreamMediaFileID        int
	UpstreamSessionID          string
	UpstreamPlayMethod         string
	TranscodeStarted           bool
	ProgressPersistenceKnown   bool
	DisableProgressPersistence bool
	// ResumeScrobble* record the start scrobble sent when UpstreamSessionID
	// began, while a client report may still correct its position (#1712):
	// the upstream session it was sent for, the position it carried, and when.
	// Queueing a correction, pause, or resume clears ResumeScrobbleUpstreamID.
	ResumeScrobbleUpstreamID string
	ResumeScrobblePosition   float64
	ResumeScrobbleSentAt     time.Time
	// Terminal hides a play session from stream and progress routing after
	// ActiveEncodings cleanup while retaining the authenticated mapping long
	// enough for a later Stopped report to publish its authoritative position.
	Terminal              bool
	TerminalAuthoritative bool
	TerminalFallbackSent  bool
	TerminalClaimUntil    time.Time
	TerminalEventVersion  int64
	TerminalClaimVersion  int64
	TerminalScrobbleEvent *watchsync.ScrobbleEvent
	// Recipe is the transcode reconstruction descriptor for this session. Jellyfin
	// clients cannot round-trip a native stream token, so jellycompat carries the
	// recipe in its own durable compat store (this struct, persisted as JSONB)
	// rather than in the token. Nil until a transcode actually starts.
	Recipe *playback.RecipeCard
	// RoutingAssignment is committed only after the master manifest prepares a
	// complete route. Child HLS resources use it as their durable proof that the
	// recipe may egress through this API process; it survives API restarts with
	// the recipe and is independent of later executor changes such as an audio
	// switch between local and pooled transcoding.
	RoutingAssignment *playback.NodeRoutingAssignment

	CreatedAt time.Time
	UpdatedAt time.Time
	ExpiresAt time.Time

	// preservedJSON carries fields written by a newer binary through this
	// binary's durable read-modify-write cycle. See playback_sessions_json.go.
	preservedJSON map[string]json.RawMessage
}

// PlaybackMediaSource stores one negotiated stream source within a compat play session.
type PlaybackMediaSource struct {
	ServerBitrateCapKbps int
	StreamLocation       string // bitrate-policy classification fixed by PlaybackInfo
	// SiloSeekReanchor opts into source-time copy-HLS startup for clients that
	// renegotiate seeks outside the produced playlist window.
	SiloSeekReanchor         bool
	SubtitleBurnIn           bool
	SubtitleExternalDelivery bool
	SubtitleDeliveryFormat   string
	SubtitleTrackIndex       int
	SubtitleCodec            string
	CanBurnSubtitle          bool
	TargetBitrateKbps        int
	TargetResolution         string
	TargetAudioChannels      int
	// TargetVideoCodec fixes encoded HLS codec during PlaybackInfo negotiation.
	// Empty values are legacy H.264 sessions.
	TargetVideoCodec string
	ID               string
	FileID           int
	Version          catalog.FileVersion
	// EndCreditsStart is where Version's end credits start, or 0 without any:
	// reaching it finishes the item (markers.CreditsLimits.EndCreditsStart). PlaybackInfo
	// resolves it with the item's kind and every marker occurrence, which a
	// session reloaded from the durable store no longer has.
	EndCreditsStart      float64
	SupportsDirectPlay   bool
	SupportsDirectStream bool
	SupportsTranscoding  bool
	// HLSRemux selects HLS with video copy. TranscodeAudio remains the
	// independent audio-encode decision, so a compatible audio codec can stay
	// bit-for-bit copied. HLSRemuxMPEGTS overrides the normal fMP4 packaging for
	// clients whose Dolby Vision decoder requires MPEG-TS.
	HLSRemux       bool
	HLSRemuxMPEGTS bool
	// KeyframePlaylist records, for the life of the play session, that an
	// HLS copy stream is served from a keyframe-planned playlist
	// (playback.copy_keyframe_playlist when the session started).
	KeyframePlaylist bool
	// DOVIVariant marks a copy remux of Dolby Vision HEVC profile 5 or AV1
	// profile 10.0, 10.1 or 10.4 (compatDOVIVariantEligible) for a client
	// whose device profile explicitly lists DOVI. As in Jellyfin 12, the fMP4
	// master playlist then offers a dvh1/dav1 variant ahead of the hvc1
	// fallback.
	DOVIVariant bool
	// DVStripToHDR10 marks an HLS remux that strips Dolby Vision RPUs so the
	// client receives the HDR10 base layer it accepts in place of the Dolby
	// Vision range type its device profile rejects.
	DVStripToHDR10              bool
	HLSRemuxAudioStreamIndexes  []int
	TranscodeAudio              bool
	DefaultAudioStreamIndex     *int
	SelectedAudioStreamIndex    *int
	DefaultSubtitleStreamIndex  *int
	SelectedSubtitleStreamIndex *int
	// RememberedAudioStreamIndex and RememberedSubtitleStreamIndex are the
	// last tracks a playback report settled as the series' remembered tracks
	// (-1 is subtitles off). Nil until then: the Default*StreamIndex, which
	// already comes from the remembered tracks, stands in.
	RememberedAudioStreamIndex    *int
	RememberedSubtitleStreamIndex *int
	// DownloadedSubtitleIDs are the stored subtitles PlaybackInfo offered, in
	// stream index order from nextDownloadedSubtitleIndex. Deleting an earlier
	// one moves the later ones' indexes, so a report's index is resolved through
	// these IDs. Nil when the play was negotiated without them.
	DownloadedSubtitleIDs []int
	ETag                  string
	// SubtitleDeliveries preserves client delivery capabilities for tracks that
	// may be enabled later. The scalar fields above retain the selected track's
	// delivery for sessions read by older binaries during a rolling update.
	SubtitleDeliveries map[int]PlaybackSubtitleDelivery

	// h264TargetBitrateKbps and h264TargetResolution are the H.264 encode
	// target, which PlaybackInfo restores when it falls back from an HEVC
	// encode no executor can run. They are only read while PlaybackInfo
	// builds the source, so they are not stored.
	h264TargetBitrateKbps int
	h264TargetResolution  string
	// encodeCeilingKbps and h264EncodeCeilingKbps are the limits those targets
	// were fit to, which the targets themselves fall below for a low-bitrate
	// source. They are not stored either.
	encodeCeilingKbps     int
	h264EncodeCeilingKbps int

	// hlsRemuxInTS marks a copy the client accepts only as MPEG-TS. PlaybackInfo
	// reads it once the route is final, so it is not stored.
	hlsRemuxInTS bool
	// progressiveRemuxFallback marks a progressive remux the client could
	// direct stream, offered only if PlaybackInfo leaves no TranscodingUrl.
	// It is read once the route is final, so it is not stored.
	progressiveRemuxFallback bool

	// preservedJSON carries fields written by a newer binary through this
	// binary's durable read-modify-write cycle. See playback_sessions_json.go.
	preservedJSON map[string]json.RawMessage
}

// PlaybackSubtitleDelivery stores a text track's negotiated external format and
// whether delivery must be external even when playing the original media file.
type PlaybackSubtitleDelivery struct {
	Format   string
	External bool
}

// CompatPlaybackStore persists compat playback negotiation sessions (the
// PlaySessionId → upstream-session mapping plus media sources, route, and seek).
// It is an interface so the backing store is swappable: the in-memory
// PlaybackSessionStore is the default, and a durable (Postgres/Redis)
// implementation lets the mapping survive a server restart so a Jellyfin client
// can resume — a Redis switch then touches only the constructor, nothing else.
type CompatPlaybackStore interface {
	// Put stores or replaces a compat playback session.
	Put(session PlaybackSession)
	// PutNegotiated stores a PlaybackInfo negotiation and atomically replaces
	// older, still-unstarted negotiations for the same client device and item.
	// An error means the negotiation was not stored, so its PlaySessionId
	// must not be handed to the client.
	PutNegotiated(session PlaybackSession) error
	// Get returns a session when it exists and is not expired. A failed
	// durable read with no cached copy reads as not found; code that grants
	// access uses Lookup instead.
	Get(id string) (*PlaybackSession, bool)
	// Lookup is Get for callers that grant access by PlaySessionId: it
	// returns an error, instead of not-found, when the store could not be
	// read and holds no usable copy of the session.
	Lookup(id string) (*PlaybackSession, bool, error)
	// Delete removes a session.
	Delete(id string)
	// HideFromRouting immediately makes a caller-owned session unavailable to
	// stream/progress routing before slower durable terminal staging begins.
	HideFromRouting(id, compatToken string) error
	// ExpireUpstreamSession discards the expired session's local routing
	// state after the shared expiry claim. A moved play must remain routable.
	ExpireUpstreamSession(upstreamSessionID string)
	// RetireUpstreamSession hides the play attached to an upstream session
	// from routing, as HideFromRouting does, for every server process that
	// shares the store. It retires only a play whose stream the server
	// produces (adminEndRetiresPlay) and reports whether it retired one. An
	// error means the retirement may not have reached the other processes,
	// so the caller retries it.
	RetireUpstreamSession(upstreamSessionID string) (bool, error)
	// StageTerminal hides a session from playback routing and durably records
	// the provider event. An authoritative Stopped event replaces a fallback;
	// a later fallback can never replace an authoritative event.
	StageTerminal(id, compatToken string, event watchsync.ScrobbleEvent, authoritative bool) (*PlaybackSession, error)
	// ClaimTerminal leases one staged event for delivery across server processes.
	ClaimTerminal(id, compatToken string, claimUntil time.Time) (*PlaybackSession, error)
	// ReleaseTerminalClaim releases an exact lease after delivery failure, or
	// records a delivered fallback while retaining the row for a later Stopped.
	ReleaseTerminalClaim(id, compatToken string, claimUntil time.Time, claimVersion int64, fallbackSent bool)
	// CompleteTerminal deletes an authoritatively delivered terminal row only
	// when the caller still owns the exact lease.
	CompleteTerminal(id, compatToken string, claimUntil time.Time, claimVersion int64)
	// ListPendingTerminals returns retryable authoritative events and unsent
	// fallbacks for startup/periodic delivery recovery.
	ListPendingTerminals(ctx context.Context, limit int) ([]PlaybackSession, error)
	// GetFinalizable reads an active or terminal caller-owned session for report
	// validation before an atomic Take.
	GetFinalizable(id, compatToken string) (*PlaybackSession, bool)
	// Update modifies a session in place under the store's lock.
	Update(id string, fn func(*PlaybackSession) error) error
	// FindByRoute resolves a route item / media-source id to a session.
	FindByRoute(compatToken, routeID string) (*PlaybackSession, *PlaybackMediaSource, bool)
	// LookupByRoute is FindByRoute for callers that grant access by route: it
	// returns an error, instead of not-found, when the store could not be
	// read and holds no cached session for the route.
	LookupByRoute(compatToken, routeID string) (*PlaybackSession, *PlaybackMediaSource, bool, error)
	// FindUnidentifiedPlayback resolves an item/source pair to exactly one started,
	// active session owned by the caller. Pending negotiations are not playback.
	FindUnidentifiedPlayback(compatToken, routeItemID, mediaSourceID string) (*PlaybackSession, error)
	// FindByClientPlaySessionID resolves the client-generated PlaySessionId
	// alias recorded for plays that skipped PlaybackInfo. The alias must
	// identify exactly one live session; ambiguity returns not-found.
	FindByClientPlaySessionID(compatToken, clientPlaySessionID string) (*PlaybackSession, bool)
	// FindFinalizableByClientPlaySessionID is the stop-report variant of alias
	// lookup and includes terminal sessions retained by Deactivate. The report
	// identifiers disambiguate clients that reuse an alias across plays.
	FindFinalizableByClientPlaySessionID(
		compatToken, clientPlaySessionID, routeItemID, mediaSourceID string,
	) (*PlaybackSession, bool)
	// FindFinalizableByRoute resolves exactly one active or terminal session for
	// a caller-owned route. Ambiguous matches return not-found.
	FindFinalizableByRoute(compatToken, routeID string) (*PlaybackSession, *PlaybackMediaSource, bool)
	// FindByUpstreamSessionID resolves the local upstream session that owns a
	// compat play. It is used for process-local failure lifecycle handling.
	FindByUpstreamSessionID(upstreamSessionID string) (*PlaybackSession, bool)
	// FindStreamGrants returns the live negotiations, from any caller, for the
	// route item and media source that clientIP negotiated through the
	// transport peer clientPeer, and that were active within maxIdle, most
	// recently active first. They authorize credential-less static streams
	// and subtitle streams; see PlaybackSessionAuth.
	FindStreamGrants(routeItemID, mediaSourceID, clientIP, clientPeer string, maxIdle time.Duration) []*PlaybackSession
}

// PlaybackSessionStore keeps compat playback sessions in memory. It is the
// default CompatPlaybackStore implementation.
type PlaybackSessionStore struct {
	mu       sync.RWMutex
	sessions map[string]PlaybackSession
	ttl      time.Duration
	now      func() time.Time
	// pendingCursor rotates bounded recovery scans through the full queue so a
	// permanently failing first batch cannot starve later terminal events.
	pendingCursor string
}

// NewPlaybackSessionStore creates a new playback session store.
func NewPlaybackSessionStore(ttl time.Duration, now func() time.Time) *PlaybackSessionStore {
	if now == nil {
		now = time.Now
	}
	if ttl <= 0 {
		// Default the absolute session lifetime to the absolute stream-token TTL
		// (playback.MaxTokenTTL, 24h) so a session never expires while its token
		// is still valid. Absolute from creation, not sliding; mirrors the
		// router default and is config-overridable.
		ttl = playback.MaxTokenTTL
	}
	return &PlaybackSessionStore{
		sessions: make(map[string]PlaybackSession),
		ttl:      ttl,
		now:      now,
	}
}

// Put stores or replaces a compat playback session.
func (s *PlaybackSessionStore) Put(session PlaybackSession) {
	s.putNormalized(session)
}

// PutNegotiated stores a freshly-created PlaybackInfo session. Jellyfin Web
// may negotiate the same play twice and then request both manifests; retaining
// both creates two native sessions, while only the newer one receives progress
// and Stopped reports. Replacing only unstarted sessions keeps real concurrent
// playback intact while preventing the abandoned negotiation from later
// publishing a stale pause.
func (s *PlaybackSessionStore) PutNegotiated(session PlaybackSession) error {
	s.putNegotiatedNormalized(session)
	return nil
}

// putNormalized stores or replaces a compat playback session and returns the
// stored copy with normalized timestamps (CreatedAt/UpdatedAt/ExpiresAt). The
// durable wrapper uses the return value to persist the same timestamps the cache
// just assigned without a second Get (extra lock + copy). Put keeps the
// no-return signature the CompatPlaybackStore interface requires.
func (s *PlaybackSessionStore) putNormalized(session PlaybackSession) PlaybackSession {
	s.mu.Lock()
	defer s.mu.Unlock()

	session = s.normalizeSession(session)
	s.sessions[session.ID] = session
	return session
}

func (s *PlaybackSessionStore) putNegotiatedNormalized(session PlaybackSession) (PlaybackSession, []PlaybackSession) {
	s.mu.Lock()
	defer s.mu.Unlock()

	session = s.normalizeSession(session)
	removed := make([]PlaybackSession, 0, 1)
	if session.CompatToken != "" && session.ClientDeviceID != "" && session.RouteItemID != "" {
		for id, existing := range s.sessions {
			if id == session.ID || existing.Terminal || existing.UpstreamSessionID != "" {
				continue
			}
			if existing.CompatToken == session.CompatToken &&
				existing.ClientDeviceID == session.ClientDeviceID &&
				mediaSourceIDsEqual(existing.RouteItemID, session.RouteItemID) &&
				existing.NegotiationVariant == session.NegotiationVariant {
				delete(s.sessions, id)
				removed = append(removed, existing)
			}
		}
	}
	s.sessions[session.ID] = session
	return session, removed
}

// undoNegotiated reverses putNegotiatedNormalized: it drops the negotiation id
// and restores the sessions it displaced, unless one was stored again since.
func (s *PlaybackSessionStore) undoNegotiated(id string, displaced []PlaybackSession) {
	s.mu.Lock()
	defer s.mu.Unlock()

	delete(s.sessions, id)
	for _, session := range displaced {
		if _, ok := s.sessions[session.ID]; !ok {
			s.sessions[session.ID] = session
		}
	}
}

func (s *PlaybackSessionStore) normalizeSession(session PlaybackSession) PlaybackSession {
	now := s.now()
	if session.CreatedAt.IsZero() {
		session.CreatedAt = now
	}
	session.UpdatedAt = now
	if session.ExpiresAt.IsZero() {
		session.ExpiresAt = session.CreatedAt.Add(s.ttl)
	}
	return session
}

// Get returns a playback session when it exists and is not expired.
func (s *PlaybackSessionStore) Get(id string) (*PlaybackSession, bool) {
	s.mu.RLock()
	session, ok := s.sessions[id]
	s.mu.RUnlock()
	if !ok {
		return nil, false
	}
	if !session.ExpiresAt.After(s.now()) {
		s.Delete(id)
		return nil, false
	}
	if session.Terminal {
		return nil, false
	}
	cp := session
	return &cp, true
}

// Lookup implements CompatPlaybackStore. The in-memory store cannot fail.
func (s *PlaybackSessionStore) Lookup(id string) (*PlaybackSession, bool, error) {
	session, ok := s.Get(id)
	return session, ok, nil
}

// Delete removes a playback session.
func (s *PlaybackSessionStore) Delete(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessions, id)
}

func (s *PlaybackSessionStore) compatTokenForID(id string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sessions[id].CompatToken
}

// HideFromRouting marks a session terminal without requiring its provider event
// to have been staged yet. Final-report lookups remain available for retries.
func (s *PlaybackSessionStore) HideFromRouting(id, compatToken string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	session, ok := s.sessions[id]
	if !ok || session.CompatToken != compatToken || !session.ExpiresAt.After(s.now()) {
		return ErrSessionNotFound
	}
	session.Terminal = true
	session.UpdatedAt = s.now()
	s.sessions[id] = session
	return nil
}

// adminEndRetiredMethods are the upstream play methods whose play an
// administrator's end retires: the streams the server produces. A direct play
// stays routable. Its next request rebuilds the session under the same id,
// which a proxy's deny marker refuses; with its row retired, a Static=true
// client would start a new play under an id no marker covers. The method is
// the row's current one, so a play that switched method is judged by the
// stream it serves now.
var adminEndRetiredMethods = []string{string(playback.PlayTranscode), string(playback.PlayRemux)}

func adminEndRetiresPlay(upstreamPlayMethod string) bool {
	return slices.Contains(adminEndRetiredMethods, upstreamPlayMethod)
}

// RetireUpstreamSession implements CompatPlaybackStore.
func (s *PlaybackSessionStore) RetireUpstreamSession(upstreamSessionID string) (bool, error) {
	play, ok := s.FindByUpstreamSessionID(upstreamSessionID)
	return ok && s.retireIfOnUpstream(play.ID, upstreamSessionID), nil
}

// retireIfOnUpstream hides a play from routing only while it still names
// upstreamSessionID with a play method an administrator's end retires. The
// check and the mark share one lock, so a method or upstream switch that
// lands after the caller looked the play up leaves the play it attached
// alone.
func (s *PlaybackSessionStore) retireIfOnUpstream(id, upstreamSessionID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	session, ok := s.sessions[id]
	now := s.now()
	if !ok || session.Terminal || !session.ExpiresAt.After(now) ||
		session.UpstreamSessionID != upstreamSessionID || !adminEndRetiresPlay(session.UpstreamPlayMethod) {
		return false
	}
	session.Terminal = true
	session.UpdatedAt = now
	s.sessions[id] = session
	return true
}

func (s *PlaybackSessionStore) terminalIDsByCompatToken(compatToken string) map[string]struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := make(map[string]struct{})
	now := s.now()
	for id, session := range s.sessions {
		if !session.ExpiresAt.After(now) {
			delete(s.sessions, id)
			continue
		}
		if session.CompatToken == compatToken && session.Terminal {
			result[id] = struct{}{}
		}
	}
	return result
}

func (s *PlaybackSessionStore) replaceByCompatToken(
	compatToken string,
	replacements []PlaybackSession,
	preserveIDs map[string]struct{},
) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	affected := make(map[string]struct{}, len(replacements))
	for id, session := range s.sessions {
		_, preserve := preserveIDs[id]
		if session.CompatToken == compatToken && !preserve {
			delete(s.sessions, id)
			affected[id] = struct{}{}
		}
	}
	for _, session := range replacements {
		if _, preserve := preserveIDs[session.ID]; preserve {
			continue
		}
		if session.CreatedAt.IsZero() {
			session.CreatedAt = s.now()
		}
		if session.ExpiresAt.IsZero() {
			session.ExpiresAt = session.CreatedAt.Add(s.ttl)
		}
		s.sessions[session.ID] = session
		affected[session.ID] = struct{}{}
	}
	result := make([]string, 0, len(affected))
	for id := range affected {
		result = append(result, id)
	}
	return result
}

// StageTerminal hides a playback session and records the event that must reach
// watch providers. Authoritative final reports replace provisional cleanup
// events; provisional events never overwrite an authoritative report.
func (s *PlaybackSessionStore) StageTerminal(
	id string,
	compatToken string,
	event watchsync.ScrobbleEvent,
	authoritative bool,
) (*PlaybackSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	session, ok := s.sessions[id]
	if !ok || session.CompatToken != compatToken {
		return nil, ErrSessionNotFound
	}
	if !session.ExpiresAt.After(s.now()) {
		delete(s.sessions, id)
		return nil, ErrSessionNotFound
	}
	if !session.TerminalAuthoritative || authoritative {
		eventCopy := event
		session.TerminalScrobbleEvent = &eventCopy
		session.TerminalAuthoritative = authoritative
		session.TerminalEventVersion++
	}
	session.Terminal = true
	session.UpdatedAt = s.now()
	s.sessions[id] = session
	return &session, nil
}

// ClaimTerminal leases one staged event. Expired leases may be reclaimed after
// a process dies; a delivered fallback is skipped unless Stopped subsequently
// staged an authoritative replacement.
func (s *PlaybackSessionStore) ClaimTerminal(id, compatToken string, claimUntil time.Time) (*PlaybackSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	session, ok := s.sessions[id]
	if !ok || session.CompatToken != compatToken || !session.Terminal || session.TerminalScrobbleEvent == nil {
		return nil, ErrSessionNotFound
	}
	if !session.ExpiresAt.After(s.now()) {
		delete(s.sessions, id)
		return nil, ErrSessionNotFound
	}
	if session.TerminalClaimUntil.After(s.now()) || (session.TerminalFallbackSent && !session.TerminalAuthoritative) {
		return nil, ErrTerminalClaimUnavailable
	}
	session.TerminalClaimUntil = claimUntil
	session.TerminalClaimVersion = session.TerminalEventVersion
	session.UpdatedAt = s.now()
	s.sessions[id] = session
	return &session, nil
}

// ReleaseTerminalClaim releases an exact delivery lease. A stale caller cannot
// clear a successor's lease after its own lease expires.
func (s *PlaybackSessionStore) ReleaseTerminalClaim(
	id string,
	compatToken string,
	claimUntil time.Time,
	claimVersion int64,
	fallbackSent bool,
) {
	s.mu.Lock()
	defer s.mu.Unlock()

	session, ok := s.sessions[id]
	if !ok || session.CompatToken != compatToken || !session.TerminalClaimUntil.Equal(claimUntil) ||
		session.TerminalClaimVersion != claimVersion {
		return
	}
	session.TerminalClaimUntil = time.Time{}
	session.TerminalClaimVersion = 0
	if fallbackSent {
		session.TerminalFallbackSent = true
	}
	session.UpdatedAt = s.now()
	s.sessions[id] = session
}

// CompleteTerminal removes an authoritatively delivered event while protecting
// a newer lease from a stale completion.
func (s *PlaybackSessionStore) CompleteTerminal(id, compatToken string, claimUntil time.Time, claimVersion int64) {
	s.mu.Lock()
	defer s.mu.Unlock()

	session, ok := s.sessions[id]
	if !ok || session.CompatToken != compatToken || !session.TerminalAuthoritative ||
		!session.TerminalClaimUntil.Equal(claimUntil) || session.TerminalClaimVersion != claimVersion ||
		session.TerminalEventVersion != claimVersion {
		return
	}
	delete(s.sessions, id)
}

// ListPendingTerminals returns staged events that still need delivery. A
// successfully sent fallback remains retained for a possible authoritative
// replacement but is not itself pending.
func (s *PlaybackSessionStore) ListPendingTerminals(_ context.Context, limit int) ([]PlaybackSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit <= 0 {
		limit = 100
	}
	now := s.now()
	eligible := make([]PlaybackSession, 0, len(s.sessions))
	for id, session := range s.sessions {
		if !session.ExpiresAt.After(now) {
			delete(s.sessions, id)
			continue
		}
		if !session.Terminal || session.TerminalScrobbleEvent == nil ||
			(session.TerminalFallbackSent && !session.TerminalAuthoritative) {
			continue
		}
		eligible = append(eligible, session)
	}
	sort.Slice(eligible, func(i, j int) bool { return eligible[i].ID < eligible[j].ID })
	start := sort.Search(len(eligible), func(i int) bool { return eligible[i].ID > s.pendingCursor })
	if start == len(eligible) && s.pendingCursor != "" {
		start = 0
		s.pendingCursor = ""
	}
	end := min(start+limit, len(eligible))
	result := append([]PlaybackSession(nil), eligible[start:end]...)
	if len(result) > 0 {
		s.pendingCursor = result[len(result)-1].ID
	} else {
		s.pendingCursor = ""
	}
	return result, nil
}

func (s *PlaybackSessionStore) deleteExpired() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	removed := make(map[string]string)
	for id, session := range s.sessions {
		if !session.ExpiresAt.After(now) {
			removed[id] = session.CompatToken
			delete(s.sessions, id)
		}
	}
	return removed
}

// GetFinalizable returns an active or terminal caller-owned session so a stop
// report can validate its media fields before atomically consuming it.
func (s *PlaybackSessionStore) GetFinalizable(id, compatToken string) (*PlaybackSession, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	session, ok := s.sessions[id]
	if !ok || session.CompatToken != compatToken {
		return nil, false
	}
	if !session.ExpiresAt.After(s.now()) {
		delete(s.sessions, id)
		return nil, false
	}
	copy := session
	return &copy, true
}

// Update modifies a playback session in place.
func (s *PlaybackSessionStore) Update(id string, fn func(*PlaybackSession) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	session, ok := s.sessions[id]
	if !ok || session.Terminal {
		return ErrSessionNotFound
	}
	if !session.ExpiresAt.After(s.now()) {
		delete(s.sessions, id)
		return ErrSessionNotFound
	}
	if err := fn(&session); err != nil {
		return err
	}
	session.UpdatedAt = s.now()
	s.sessions[id] = session
	return nil
}

// FindByClientPlaySessionID resolves the client-generated PlaySessionId alias
// recorded for plays that skipped PlaybackInfo (Static=true direct play). The
// alias must identify exactly one live session: a client that reuses one
// PlaySessionId across plays makes the alias ambiguous, and the caller should
// fall back to route matching instead of binding an arbitrary session.
func (s *PlaybackSessionStore) FindByClientPlaySessionID(compatToken, clientPlaySessionID string) (*PlaybackSession, bool) {
	return s.findByClientPlaySessionID(compatToken, clientPlaySessionID, "", "", false)
}

// FindFinalizableByClientPlaySessionID includes terminal sessions retained for
// an authoritative final report. Route identifiers narrow reused client aliases
// to the play described by that report before the uniqueness check runs.
func (s *PlaybackSessionStore) FindFinalizableByClientPlaySessionID(
	compatToken, clientPlaySessionID, routeItemID, mediaSourceID string,
) (*PlaybackSession, bool) {
	return s.findByClientPlaySessionID(
		compatToken, clientPlaySessionID, routeItemID, mediaSourceID, true,
	)
}

func (s *PlaybackSessionStore) findByClientPlaySessionID(
	compatToken string,
	clientPlaySessionID string,
	routeItemID string,
	mediaSourceID string,
	includeTerminal bool,
) (*PlaybackSession, bool) {
	if clientPlaySessionID == "" {
		return nil, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	now := s.now()
	var match *PlaybackSession
	for _, session := range s.sessions {
		if !session.ExpiresAt.After(now) || (!includeTerminal && session.Terminal) {
			continue
		}
		if session.CompatToken != compatToken {
			continue
		}
		if routeItemID != "" && !playbackRouteMatches(&session, routeItemID, mediaSourceID) {
			continue
		}
		if mediaSourceID != "" && !playbackSessionAcceptsSource(&session, mediaSourceID) {
			continue
		}
		if session.ClientPlaySessionID == clientPlaySessionID {
			if match != nil {
				return nil, false
			}
			cp := session
			match = &cp
		}
	}
	return match, match != nil
}

// FindByUpstreamSessionID resolves the unique compat play attached to a local
// upstream session.
func (s *PlaybackSessionStore) FindByUpstreamSessionID(upstreamSessionID string) (*PlaybackSession, bool) {
	return s.findOnUpstream(upstreamSessionID, false)
}

// findOnUpstream resolves the play attached to an upstream session: the
// routable one, or with hidden the one already hidden from routing.
func (s *PlaybackSessionStore) findOnUpstream(upstreamSessionID string, hidden bool) (*PlaybackSession, bool) {
	if upstreamSessionID == "" {
		return nil, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	now := s.now()
	for _, session := range s.sessions {
		if session.ExpiresAt.After(now) && session.Terminal == hidden && session.UpstreamSessionID == upstreamSessionID {
			copy := session
			return &copy, true
		}
	}
	return nil, false
}

// FindStreamGrants implements CompatPlaybackStore.
func (s *PlaybackSessionStore) FindStreamGrants(routeItemID, mediaSourceID, clientIP, clientPeer string, maxIdle time.Duration) []*PlaybackSession {
	if routeItemID == "" || mediaSourceID == "" || clientIP == "" || clientPeer == "" {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	now := s.now()
	activeSince := now.Add(-maxIdle)
	var matches []*PlaybackSession
	for _, session := range s.sessions {
		if streamGrantMatches(&session, routeItemID, mediaSourceID, clientIP, clientPeer, activeSince, now) {
			copy := session
			matches = append(matches, &copy)
		}
	}
	return newestStreamGrantsFirst(matches)
}

// newestStreamGrantsFirst orders stream grants by their last activity, most
// recent first.
func newestStreamGrantsFirst(grants []*PlaybackSession) []*PlaybackSession {
	sort.SliceStable(grants, func(i, j int) bool { return grants[i].UpdatedAt.After(grants[j].UpdatedAt) })
	return grants
}

// sameStreamPath reports whether a stream reached the server the way its
// negotiation did: from the same transport peer, or through a forwarding proxy
// both times. Load-balanced deployments spread one client's requests across
// several proxies, so the proxy itself cannot be pinned; a client that
// connected directly must stream from that same address. Operators who trust
// all private ranges (the default) let a LAN host forward a spoofed address,
// so narrowing trusted proxies to the real proxy hosts is what binds a grant.
func sameStreamPath(session *PlaybackSession, clientIP, clientPeer string) bool {
	if session.ClientPeer == clientPeer {
		return true
	}
	return viaProxy(session.ClientPeer, session.ClientIP) && viaProxy(clientPeer, clientIP)
}

// viaProxy reports whether peer forwarded for clientIP. A link-local peer
// keeps its interface name ("fe80::1%eth0"), which clientIP never has.
func viaProxy(peer, clientIP string) bool {
	host, _, _ := strings.Cut(peer, "%")
	return host != "" && host != clientIP
}

// streamGrantMatches reports whether a session grants a credential-less static
// or subtitle stream: live, owned by a caller, negotiated from clientIP through
// clientPeer for this exact route item and source, and active recently. Unlike
// PlaySessionId and per-play tag grants, the address-only fallback requires
// session.RouteItemID so a caller sharing an address cannot scan sequential
// media-source file IDs alone.
func streamGrantMatches(session *PlaybackSession, routeItemID, mediaSourceID, clientIP, clientPeer string, activeSince, now time.Time) bool {
	if session == nil || session.Terminal || session.CompatToken == "" || session.ClientIP != clientIP || !sameStreamPath(session, clientIP, clientPeer) ||
		!session.ExpiresAt.After(now) || session.UpdatedAt.Before(activeSince) ||
		mediaSourceID == "" || !mediaSourceIDsEqual(session.RouteItemID, routeItemID) {
		return false
	}
	return playbackSessionAcceptsSource(session, mediaSourceID)
}

// FindByRoute resolves a route item/media-source identifier to a compat playback session.
// LookupByRoute is FindByRoute; the in-memory store is always readable.
func (s *PlaybackSessionStore) LookupByRoute(compatToken, routeID string) (*PlaybackSession, *PlaybackMediaSource, bool, error) {
	session, source, ok := s.FindByRoute(compatToken, routeID)
	return session, source, ok, nil
}

func (s *PlaybackSessionStore) FindByRoute(compatToken, routeID string) (*PlaybackSession, *PlaybackMediaSource, bool) {
	return s.findByRoute(compatToken, routeID, false, false)
}

// FindFinalizableByRoute includes terminal sessions retained for a stopped
// report, but only returns a unique token-scoped match.
func (s *PlaybackSessionStore) FindFinalizableByRoute(
	compatToken, routeID string,
) (*PlaybackSession, *PlaybackMediaSource, bool) {
	return s.findByRoute(compatToken, routeID, true, true)
}

func (s *PlaybackSessionStore) findByRoute(
	compatToken, routeID string,
	includeTerminal, requireUnique bool,
) (*PlaybackSession, *PlaybackMediaSource, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	now := s.now()
	var matchedSession *PlaybackSession
	var matchedSource *PlaybackMediaSource
	for _, session := range s.sessions {
		if !session.ExpiresAt.After(now) || (!includeTerminal && session.Terminal) {
			continue
		}
		if compatToken != "" && session.CompatToken != compatToken {
			continue
		}
		// UUID-normalized comparison: playback reports echo the item id in
		// whatever casing/dash format the client model uses, which may differ
		// from the raw route param captured at stream time.
		if mediaSourceIDsEqual(session.RouteItemID, routeID) {
			if requireUnique && matchedSession != nil {
				return nil, nil, false
			}
			cp := session
			matchedSession = &cp
			matchedSource = nil
			if !requireUnique {
				return matchedSession, nil, true
			}
			continue
		}
		if !playbackSessionAcceptsSource(&session, routeID) {
			continue
		}
		source := findMediaSource(&session, routeID)
		if source == nil {
			continue
		}
		if requireUnique && matchedSession != nil {
			return nil, nil, false
		}
		cp := session
		matchedSession = &cp
		matchedSource = source
		if !requireUnique {
			return matchedSession, matchedSource, true
		}
	}

	return matchedSession, matchedSource, matchedSession != nil
}

var errUnidentifiedPlaybackAmbiguous = errors.New("ambiguous unidentified playback")

// FindUnidentifiedPlayback supports direct players that omit PlaySessionId.
// Require a unique started session and validate both identifiers before binding
// a report; map iteration must never select another simultaneous play.
// A nil session with no error means no started match; ambiguity is an error.
func (s *PlaybackSessionStore) FindUnidentifiedPlayback(compatToken, routeItemID, mediaSourceID string) (*PlaybackSession, error) {
	if compatToken == "" || (routeItemID == "" && mediaSourceID == "") {
		return nil, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var match *PlaybackSession
	report := sessionReportRequest{ItemID: routeItemID, MediaSourceID: mediaSourceID}
	now := s.now()
	for _, candidate := range s.sessions {
		if candidate.CompatToken != compatToken || candidate.Terminal || candidate.UpstreamSessionID == "" || !candidate.ExpiresAt.After(now) || !reportMatchesPlaySession(&candidate, report) {
			continue
		}
		if match != nil {
			return nil, errUnidentifiedPlaybackAmbiguous
		}
		copy := candidate
		match = &copy
	}
	return match, nil
}
