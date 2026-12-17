package proxy

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/downloads"
	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/nodeconfig"
	"github.com/Silo-Server/silo-server/internal/nodesessions"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// The adapters in this file are how a proxy that reads the database answers
// the interfaces of backend.go, from the objects it has always been given.
// Each setter keeps the object it is handed, and the server builds the
// adapter over it per request, so the setters may be called in any order and
// one of backend.go's setters, called at any point, takes over the seam.

// What a database proxy passes NewServer, and what a proxy fed by the core
// will.
var (
	_ RuntimeConfig  = (*nodeconfig.Watcher)(nil)
	_ RuntimeConfig  = (*nodeconfig.Remote)(nil)
	_ SessionTracker = (*nodesessions.Tracker)(nil)
)

// normalizeDatabaseBackends turns the nil pointers a database-mode caller may
// pass NewServer into nil interfaces, which the server's nil checks see.
func normalizeDatabaseBackends(runtime RuntimeConfig, tracker SessionTracker) (RuntimeConfig, SessionTracker) {
	if watcher, ok := runtime.(*nodeconfig.Watcher); ok && watcher == nil {
		runtime = nil
	}
	if remote, ok := runtime.(*nodeconfig.Remote); ok && remote == nil {
		runtime = nil
	}
	if redisTracker, ok := tracker.(*nodesessions.Tracker); ok && redisTracker == nil {
		tracker = nil
	}
	return runtime, tracker
}

// SetStreamDeny installs the session-deny marker store this proxy consults
// before serving media for a session. It must be called during construction,
// before the server begins handling requests. A nil store disables the check.
func (s *Server) SetStreamDeny(deny *playback.StreamDeny) {
	s.streamDeny = deny
}

// SetNodeKeys installs the keyring that signs relays to transcode nodes. It
// must be called during construction, before the server handles requests.
func (s *Server) SetNodeKeys(keys nodeauth.Keyring) {
	s.nodeKeys = keys
}

type remoteArtifactMissReporter interface {
	ReportRemoteArtifactMissing(ctx context.Context, artifactID, originNodeURL, originArtifactID string) error
}

// SetRemoteArtifactMissReporter wires the authoritative database transition
// used when an origin returns 404 after the API's proxy preflight. It must be
// called during construction, before the server begins handling requests.
func (s *Server) SetRemoteArtifactMissReporter(reporter remoteArtifactMissReporter) {
	if reporter == nil {
		s.artifactMiss = nil
		return
	}
	s.artifactMiss = func(ctx context.Context, _ string, claims *streamtoken.Claims) error {
		return reporter.ReportRemoteArtifactMissing(ctx, claims.DownloadArtifactRowID, claims.TranscodeNode, claims.DownloadArtifactID)
	}
}

// SetDownloadBandwidth wires the shared cluster budget before serving requests.
func (s *Server) SetDownloadBandwidth(pool *pgxpool.Pool, client *redis.Client) {
	var serverBPS, userBPS int64
	if cfg := s.watcher.Config(); cfg != nil {
		serverBPS, userBPS = cfg.Download.ServerBandwidthBPS, cfg.Download.UserBandwidthBPS
	}
	s.downloadBandwidthMu.Lock()
	defer s.downloadBandwidthMu.Unlock()
	s.downloadBandwidth = downloads.NewBandwidthManager(serverBPS, userBPS)
	s.downloadServerBPS, s.downloadUserBPS = serverBPS, userBPS
	s.downloadBandwidth.SetSharedBudget(client, downloads.BandwidthRates(pool))
}

// hmacReceiptSigner signs probe receipts with the shared secret, as stream
// tokens are signed.
type hmacReceiptSigner struct {
	tokens *streamtoken.HMAC
}

func (h hmacReceiptSigner) SignReceipt(claims streamtoken.Claims, ttl time.Duration) (string, error) {
	return h.tokens.Sign(claims, ttl)
}

// playbackAdmission is the admission check of the token routes: the one
// SetPlaybackAdmission installed, else the deny markers, else nil for none.
func (s *Server) playbackAdmission() PlaybackAdmission {
	if s.admission != nil {
		return s.admission
	}
	if s.streamDeny != nil {
		return denyMarkerAdmission{s.streamDeny}
	}
	return nil
}

// denyMarkerAdmission answers from the deny markers central writes on stop,
// expiry and terminate. Both identities are checked: the playback session is
// what central denies, and the transcode transport can carry a different id
// on a compat session. A marker that cannot be read is not a denial
// (playback.StreamDeny.Denied), so it never returns an error.
type denyMarkerAdmission struct {
	deny *playback.StreamDeny
}

func (a denyMarkerAdmission) Check(ctx context.Context, playbackSessionID, transportID string) (bool, error) {
	if playbackSessionID != "" && a.deny.Denied(ctx, playbackSessionID) {
		return true, nil
	}
	return transportID != "" && transportID != playbackSessionID && a.deny.Denied(ctx, transportID), nil
}

// relayAuthority is the authority of this proxy's relays: the one
// SetRelayAuthority installed, else the node key registry and the move
// follower.
func (s *Server) relayAuthority() RelayAuthority {
	if s.relays != nil {
		return s.relays
	}
	return registryRelayAuthority{keys: s.nodeKeys, moves: s.moves}
}

// followsMoves reports whether a relay that cannot reach its node may ask
// where the transport runs now. The registry authority can only with a move
// follower.
func (s *Server) followsMoves() bool {
	return s.relays != nil || s.moves != nil
}

// registryRelayAuthority relays where the token says, or where the shared
// recipe store says a store-backed transport runs now, and signs with the
// node's own key from the registry every proxy with database access loads.
// The token the client presented was verified by this proxy, so it asks
// nobody whether the relay is allowed.
type registryRelayAuthority struct {
	// keys is nil on a proxy that was given no registry, which signs nothing.
	keys nodeauth.Keyring
	// moves is nil on a proxy that follows no moved transport.
	moves *transcodeMoveFollower
}

func (a registryRelayAuthority) Prepare(ctx context.Context, target RelayTarget) (PreparedRelay, error) {
	nodeURL := target.TokenNode
	if target.StoreBacked && a.moves != nil {
		nodeURL = a.moves.current(ctx, target.TransportID, target.TokenNode)
	}
	return PreparedRelay{NodeURL: nodeURL, Keys: a.keys}, nil
}

func (a registryRelayAuthority) Moved(ctx context.Context, target RelayTarget, deadNode string) (PreparedRelay, bool) {
	if !target.StoreBacked || a.moves == nil {
		return PreparedRelay{}, false
	}
	next, ok := a.moves.follow(ctx, target.TransportID, target.TokenNode, deadNode, target.FailedNodes)
	if !ok {
		return PreparedRelay{}, false
	}
	return PreparedRelay{NodeURL: next, Keys: a.keys}, true
}
