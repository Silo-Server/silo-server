package handlers

import (
	"context"
	"log/slog"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/livetv"
)

// TVLiveSessions is what the live session routes call (apiv2.TVLiveService):
// the live core's sessions, with the viewer filled in from the request. The
// scope is the acting profile's; the login session is the access token's,
// so a sign-out of that login session ends the live session too. A request
// made with an API key has no login session.
type TVLiveSessions struct {
	Sessions livetv.Sessions
	// Buffers reads the viewer's tv.live_buffer_seconds. Nil adds none.
	Buffers TVLiveBufferSource
}

// TVLiveBufferSource reads the extra buffer a profile wants on a device:
// what was chosen there, else for the profile, else by the administrator for
// the server.
type TVLiveBufferSource interface {
	TVLiveBuffer(ctx context.Context, userID int, profileID, deviceID string) (time.Duration, error)
}

// bufferReadLimit bounds the read of the setting: a channel opens without the
// extra rather than wait for it.
const bufferReadLimit = time.Second

// NewTVLiveSessions serves the session routes from sessions.
func NewTVLiveSessions(sessions livetv.Sessions) *TVLiveSessions {
	return &TVLiveSessions{Sessions: sessions}
}

func tvLiveViewer(ctx context.Context, scope access.Scope, player string) livetv.Viewer {
	viewer := livetv.Viewer{Scope: scope, LoginSessionID: apimw.LoginSessionID(ctx), PlayerInstanceID: player}
	// A request made with an API key has no login session; the key is what
	// ends its live session.
	if claims := apimw.GetClaims(ctx); claims != nil && viewer.LoginSessionID == "" {
		viewer.APIKeyID = claims.APIKeyID
	}
	return viewer
}

func (h *TVLiveSessions) StartTVLiveSession(ctx context.Context, scope access.Scope, req livetv.StartRequest) (livetv.Session, error) {
	client := req.Viewer.Client
	req.Viewer = tvLiveViewer(ctx, scope, req.Viewer.PlayerInstanceID)
	req.Viewer.Client = client
	if h.Buffers != nil {
		read, cancel := context.WithTimeout(ctx, bufferReadLimit)
		buffer, err := h.Buffers.TVLiveBuffer(read, scope.UserID, scope.ProfileID, client.DeviceID)
		cancel()
		if err != nil {
			slog.WarnContext(ctx, "a live channel starts without its viewer's extra buffer: the setting could not be read", "component", "tv", "error", err)
		}
		req.Buffer = buffer
	}
	return h.Sessions.Start(ctx, req)
}

func (h *TVLiveSessions) TVLiveSession(ctx context.Context, scope access.Scope, id string, wait time.Duration) (livetv.Session, error) {
	if wait > 0 {
		return h.Sessions.Settled(ctx, tvLiveViewer(ctx, scope, ""), id, wait)
	}
	return h.Sessions.Get(ctx, tvLiveViewer(ctx, scope, ""), id)
}

func (h *TVLiveSessions) HeartbeatTVLiveSession(ctx context.Context, scope access.Scope, id string, beat livetv.Beat) (livetv.Session, error) {
	return h.Sessions.Heartbeat(ctx, tvLiveViewer(ctx, scope, ""), id, beat)
}

func (h *TVLiveSessions) StopTVLiveSession(ctx context.Context, scope access.Scope, id string, release bool) error {
	if release {
		return h.Sessions.Release(ctx, tvLiveViewer(ctx, scope, ""), id)
	}
	return h.Sessions.Stop(ctx, tvLiveViewer(ctx, scope, ""), id)
}
