package abs

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// PlaybackSessionManager is the native Silo playback-session surface ABS needs
// to make compatibility playback visible to live admin/session monitoring.
type PlaybackSessionManager interface {
	StartSessionWithFilesContext(ctx context.Context, userID int, profileID string, effectiveFileID int, requestedFileID int, method playback.PlayMethod, transcodeAudio bool) (*playback.Session, error)
	UpdateProgress(sessionID string, position float64, isPaused bool) error
	UpdateProgressReported(sessionID string, position, total float64) error
	UpdateStreamState(sessionID string, state playback.SessionStreamState) error
	BeginTransport(sessionID string) error
	EndTransport(sessionID string) error
	// TouchPlayback records that media reached the client. That, or a report
	// showing playback moving, keeps the session from counting as stalled.
	TouchPlayback(sessionID string, segment int)
	SetProgressPersistenceDisabled(sessionID string, disabled bool) error
	// SetTimelineDuration records the whole book's length, since ABS reports
	// positions in the book rather than in the session's first file.
	SetTimelineDuration(sessionID string, seconds float64) error
	// FinishSession ends the play and runs the manager's finish hooks, which
	// write the admin playback history row.
	FinishSession(ctx context.Context, sessionID string) error
}

// PlaybackSessionSyncer flushes the local native-session snapshot into the
// shared admin live-session table.
type PlaybackSessionSyncer interface {
	SyncNow(ctx context.Context) error
}

func (h *Handler) startNativePlaybackSession(
	r *http.Request,
	a ctxAuth,
	files []*models.MediaFile,
	startPosition float64,
	device absDeviceInfo,
	transcode bool,
) (*playback.Session, error) {
	if h == nil || h.deps.NativeSessions == nil || len(files) == 0 {
		return nil, nil
	}
	userID, err := strconv.Atoi(a.UserID)
	if err != nil {
		return nil, fmt.Errorf("invalid ABS user id %q: %w", a.UserID, err)
	}
	// A transcoded book is admitted as native playback admits an audio-only
	// file it converts: a direct stream that transcodes its audio.
	method := playback.PlayDirect
	if transcode {
		method = playback.PlayRemux
	}

	file := files[0]
	sessionCtx := playback.WithClientInfo(r.Context(), absPlaybackClientInfo(r, device))
	session, err := h.deps.NativeSessions.StartSessionWithFilesContext(
		sessionCtx,
		userID,
		a.ProfileID,
		file.ID,
		file.ID,
		method,
		transcode,
	)
	if err != nil {
		return nil, err
	}

	if err := h.deps.NativeSessions.SetProgressPersistenceDisabled(session.ID, true); err != nil {
		slog.WarnContext(r.Context(), "abs play: disable native progress persistence failed", "component", "audiobooks",
			"session_id", session.ID, "error", err)
	} else {
		session.DisableProgressPersistence = true
	}

	bookDuration := bookDurationSeconds(files)
	if err := h.deps.NativeSessions.SetTimelineDuration(session.ID, bookDuration); err != nil {
		slog.WarnContext(r.Context(), "abs play: set native session book duration failed", "component", "audiobooks",
			"session_id", session.ID, "error", err)
	} else {
		session.TimelineDuration = bookDuration
	}

	if startPosition > 0 {
		if err := h.deps.NativeSessions.UpdateProgress(session.ID, startPosition, false); err != nil {
			slog.WarnContext(r.Context(), "abs play: seed native session progress failed", "component", "audiobooks",
				"session_id", session.ID, "position", startPosition, "error", err)
		} else {
			session.Position = startPosition
			session.IsPaused = false
		}
	}

	streamBitrateKbps := 0
	if file.Bitrate > 0 {
		streamBitrateKbps = file.Bitrate
	}
	state := playback.SessionStreamState{
		PlayMethod:        method,
		BasePlayMethod:    method,
		ClientIP:          requestClientIP(r),
		ClientName:        session.ClientName,
		ClientVersion:     session.ClientVersion,
		ClientUserAgent:   session.ClientUserAgent,
		StreamBitrateKbps: streamBitrateKbps,
	}
	if transcode {
		state.TranscodeRouteSet = true
		state.TranscodeAudio = true
		state.OutputContainer, state.OutputProtocol = playback.OutputContainerMPEGTS, playback.OutputProtocolHLS
		state.TargetAudioCodec, state.TargetAudioBitrateKbps = hlsAudioCodec, hlsAudioBitrateKbps
		state.StreamBitrateKbps = hlsAudioBitrateKbps
	}
	if err := h.deps.NativeSessions.UpdateStreamState(session.ID, state); err != nil {
		slog.WarnContext(r.Context(), "abs play: update native session stream state failed", "component", "audiobooks",
			"session_id", session.ID, "error", err)
	} else {
		session.PlayMethod = method
		session.BasePlayMethod = method
		session.ClientIP = requestClientIP(r)
		session.StreamBitrateKbps = state.StreamBitrateKbps
	}

	h.syncNativeSessionsNow(r.Context(), "abs_start")
	if announcer, ok := h.deps.NativeSessions.(interface {
		AnnounceStart(ctx context.Context, sessionID, frontend string)
	}); ok {
		announcer.AnnounceStart(r.Context(), session.ID, "abs")
	}
	return session, nil
}

// downgradeNativePlaybackToDirect updates a native session that was admitted as
// a remux/transcode back to direct play when HLS placement fell back to direct.
func (h *Handler) downgradeNativePlaybackToDirect(ctx context.Context, r *http.Request, sessionID string, files []*models.MediaFile) {
	if h == nil || h.deps.NativeSessions == nil || sessionID == "" || len(files) == 0 {
		return
	}
	streamBitrateKbps := 0
	if files[0].Bitrate > 0 {
		streamBitrateKbps = files[0].Bitrate
	}
	state := playback.SessionStreamState{
		PlayMethod:        playback.PlayDirect,
		BasePlayMethod:    playback.PlayDirect,
		TranscodeRouteSet: true,
		ClientIP:          requestClientIP(r),
		StreamBitrateKbps: streamBitrateKbps,
	}
	if err := h.deps.NativeSessions.UpdateStreamState(sessionID, state); err != nil && !errors.Is(err, playback.ErrSessionNotFound) {
		slog.WarnContext(ctx, "abs play: downgrade native session stream state failed", "component", "audiobooks",
			"session_id", sessionID, "error", err)
		return
	}
	h.syncNativeSessionsNow(ctx, "abs_direct_fallback")
}

// updateNativePlaybackProgress mirrors a session sync. total is the ABS
// session's running listening total after the sync: the time actually
// listened, which the native session credits instead of the position, since
// the position may have jumped by a seek.
func (h *Handler) updateNativePlaybackProgress(ctx context.Context, sessionID string, position, total float64) {
	if h == nil || h.deps.NativeSessions == nil || sessionID == "" {
		return
	}
	if err := h.deps.NativeSessions.UpdateProgressReported(sessionID, position, total); err != nil {
		if !errors.Is(err, playback.ErrSessionNotFound) {
			slog.WarnContext(ctx, "abs session sync: update native session progress failed", "component", "audiobooks",
				"session_id", sessionID, "position", position, "error", err)
		}
		return
	}
	h.syncNativeSessionsNow(ctx, "abs_progress")
}

const (
	// liveReportWindow separates a live play from catch-up: a local session
	// the client updated longer ago than this is offline listening synced
	// late, or a report sent again. With liveReportFutureSkew, the device
	// clock's allowance ahead of the server's, it stays within the lifecycle
	// sweep's 90-second idle window for reported plays, so a late copy of a
	// play's last report cannot start the play again after it ended.
	liveReportWindow     = time.Minute
	liveReportFutureSkew = 30 * time.Second
	// maxReportedPlaysPerAccount bounds the reported plays one account can
	// have open at once across the cluster. They are outside stream limits,
	// so without it an account could post any number of fresh session IDs.
	// It is well above a household's devices.
	maxReportedPlaysPerAccount = 10
)

// reportBudget bounds the live sessions one request tracks as reported
// plays. A client has one live session at a time, so a request carrying more
// gains nothing from the rest. A session the request already tracked is not
// tracked twice, and once the account's cap refuses a new play the request
// starts no other, while its plays already open still take their reports.
type reportBudget struct {
	left    int
	refused bool
	tracked map[string]bool
}

// take reports whether the request may track the client session, spending
// budget for it.
func (b *reportBudget) take(clientSessionID string) bool {
	if b.left <= 0 || b.tracked[clientSessionID] {
		return false
	}
	if b.tracked == nil {
		b.tracked = map[string]bool{}
	}
	b.tracked[clientSessionID] = true
	b.left--
	return true
}

// trackReportedPlay records a live play that a client reports only through
// /session/local or /session/local-all, and reports whether the report
// landed on one. The play lives in its abs_playback_sessions row and its
// lifecycle row; no server holds it in memory, so every server applies the
// client's reports to the same play, it never counts toward stream limits,
// and no media route can load it. The row is also the session's
// Audiobookshelf record. The lifecycle sweep ends it once reports stop, and a
// report after that starts a new play with its own id and history row. A
// report never fails because of this: the client is playing whether or not
// Silo shows it.
func (h *Handler) trackReportedPlay(r *http.Request, a ctxAuth, access catalog.AccessFilter, sess localPlaybackSession, budget *reportBudget) bool {
	if h == nil || h.deps.PlaybackSessionStore == nil || sess.ID == "" || !sess.isLive(time.Now()) || !budget.take(sess.ID) {
		return false
	}
	ctx := r.Context()
	report := ReportedPlay{
		UserID:           a.UserID,
		ProfileID:        a.ProfileID,
		ClientSessionID:  sess.ID,
		ContentID:        sess.LibraryItemID,
		PositionSeconds:  max(sess.CurrentTime, 0),
		ListeningSeconds: sess.TimeListening,
	}
	// Most reports continue a play whose start is recorded: one statement.
	state, found, err := h.deps.PlaybackSessionStore.UpdateReportedPlay(ctx, report)
	if err != nil {
		slog.WarnContext(ctx, "abs local session sync: record reported play failed", "component", "audiobooks",
			"library_item_id", sess.LibraryItemID, "error", err)
		return false
	}
	if found && state.Announced {
		return true
	}
	if !found && budget.refused {
		return false
	}
	files, err := h.deps.MediaStore.GetMediaFiles(ctx, sess.LibraryItemID, access)
	if err != nil || len(files) == 0 {
		if err != nil {
			slog.WarnContext(ctx, "abs local session sync: load files for reported play failed", "component", "audiobooks",
				"library_item_id", sess.LibraryItemID, "error", err)
		}
		return found
	}
	fileID := files[0].ID
	if !found {
		report.MediaFileID = &fileID
		report.Details = h.localSessionDetails(r, a, access, sess, files, nil)
		if state, err = h.deps.PlaybackSessionStore.StartReportedPlay(ctx, report, uuid.NewString(), maxReportedPlaysPerAccount); err != nil {
			slog.WarnContext(ctx, "abs local session sync: start reported play failed", "component", "audiobooks",
				"library_item_id", sess.LibraryItemID, "error", err)
			return false
		}
		if state.ID == "" {
			budget.refused = true
			// Every report from such a device lands here, every few seconds.
			slog.DebugContext(ctx, "abs local session sync: too many reported plays for the account; not tracking this one", "component", "audiobooks",
				"user_id", a.UserID, "limit", maxReportedPlaysPerAccount)
			return false
		}
		if state.Announced {
			return true
		}
	}
	userID, err := strconv.Atoi(a.UserID)
	if err != nil {
		return true
	}
	// A new play, or one whose start was never recorded (a server that died
	// between the row and its lifecycle start): record the start now.
	announcer, ok := h.deps.NativeSessions.(interface {
		AnnounceDetachedStart(ctx context.Context, s playback.Session, frontend string)
	})
	if !ok {
		return true
	}
	client := absPlaybackClientInfo(r, sess.DeviceInfo).Normalized()
	announcer.AnnounceDetachedStart(ctx, playback.Session{
		ID:                         state.ID,
		UserID:                     userID,
		ProfileID:                  a.ProfileID,
		MediaFileID:                fileID,
		RequestedMediaFileID:       fileID,
		PlayMethod:                 playback.PlayDirect,
		BasePlayMethod:             playback.PlayDirect,
		ClientIP:                   requestClientIP(r),
		ClientName:                 client.Name,
		ClientVersion:              client.Version,
		ClientUserAgent:            client.UserAgent,
		DisableProgressPersistence: true,
		TimelineDuration:           bookDurationSeconds(files),
		Position:                   report.PositionSeconds,
		StartedAt:                  state.StartedAt,
	}, "abs")
	return true
}

// bookDurationSeconds is the length of a book made of files.
func bookDurationSeconds(files []*models.MediaFile) float64 {
	var total float64
	for _, f := range files {
		total += fileDuration(f)
	}
	return total
}

func (h *Handler) stopNativePlaybackSession(ctx context.Context, sess *ABSPlaybackSession) {
	if h == nil || h.deps.NativeSessions == nil || sess == nil || sess.ID == "" {
		return
	}
	err := h.deps.NativeSessions.FinishSession(ctx, sess.ID)
	switch {
	case err == nil:
		h.syncNativeSessionsNow(ctx, "abs_close")
	case errors.Is(err, playback.ErrSessionNotFound):
		// The close reached a replica without the native copy: record the
		// play from the durable ABS row instead.
		finisher, ok := h.deps.NativeSessions.(interface {
			FinishDetached(context.Context, playback.Session)
		})
		if snapshot, known := absDetachedSession(sess); ok && known {
			finisher.FinishDetached(ctx, snapshot)
		}
	default:
		slog.WarnContext(ctx, "abs session close: finish native session failed", "component", "audiobooks",
			"session_id", sess.ID, "error", err)
	}
}

// absDetachedSession is the native session an ABS row describes, for a
// close that finds no native copy on this replica.
func absDetachedSession(sess *ABSPlaybackSession) (playback.Session, bool) {
	userID, err := strconv.Atoi(sess.UserID)
	if err != nil || sess.MediaFileID == nil {
		return playback.Session{}, false
	}
	method := playback.PlayDirect
	if sess.PlayMethod == PlayMethodTranscode {
		method = playback.PlayRemux
	}
	return playback.Session{
		ID:                         sess.ID,
		UserID:                     userID,
		ProfileID:                  sess.ProfileID,
		MediaFileID:                *sess.MediaFileID,
		RequestedMediaFileID:       *sess.MediaFileID,
		PlayMethod:                 method,
		Position:                   sess.CurrentPositionSeconds,
		StartedAt:                  sess.StartedAt,
		DisableProgressPersistence: true,
	}, true
}

func (h *Handler) beginNativePlaybackTransport(sessionID string) bool {
	if h == nil || h.deps.NativeSessions == nil || sessionID == "" {
		return false
	}
	if err := h.deps.NativeSessions.BeginTransport(sessionID); err != nil {
		if !errors.Is(err, playback.ErrSessionNotFound) {
			slog.Warn("abs public track: begin native transport failed",
				"session_id", sessionID, "error", err)
		}
		return false
	}
	return true
}

func (h *Handler) endNativePlaybackTransport(sessionID string) {
	if h == nil || h.deps.NativeSessions == nil || sessionID == "" {
		return
	}
	if err := h.deps.NativeSessions.EndTransport(sessionID); err != nil && !errors.Is(err, playback.ErrSessionNotFound) {
		slog.Warn("abs public track: end native transport failed",
			"session_id", sessionID, "error", err)
	}
}

func (h *Handler) syncNativeSessionsNow(ctx context.Context, reason string) {
	if h == nil || h.deps.NativeSessionSyncer == nil {
		return
	}
	if err := h.deps.NativeSessionSyncer.SyncNow(ctx); err != nil {
		slog.ErrorContext(ctx, "abs: failed to sync native playback sessions", "component", "audiobooks", "reason", reason, "error", err)
	}
}

func writeNativePlaybackStartError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, playback.ErrTooManyStreams):
		http.Error(w, "too many concurrent streams", http.StatusTooManyRequests)
	case errors.Is(err, playback.ErrTooManyTranscodes):
		http.Error(w, "too many concurrent transcodes", http.StatusTooManyRequests)
	case errors.Is(err, playback.ErrTranscodingDisabled):
		http.Error(w, "transcoding is disabled for your user", http.StatusForbidden)
	case errors.Is(err, playback.ErrAudioTranscodingDisabled):
		http.Error(w, "audio transcoding is disabled for your user", http.StatusForbidden)
	default:
		slog.Error("abs play: start native playback session failed", "error", err)
		writeABSStatus(w, http.StatusInternalServerError)
	}
}

// absDeviceInfo is the deviceInfo an Audiobookshelf client sends with /play
// and with its local sessions.
type absDeviceInfo struct {
	DeviceID      string
	ClientName    string
	ClientVersion string
	Manufacturer  string
	Model         string
	// SDKVersion is the Android SDK level; clients send a number or a string.
	SDKVersion string
}

// UnmarshalJSON keeps the string fields and ignores anything else: every
// field is optional, and a malformed one must not reject the request that
// carries it.
func (d *absDeviceInfo) UnmarshalJSON(data []byte) error {
	var raw struct {
		DeviceID      json.RawMessage `json:"deviceId"`
		ClientName    json.RawMessage `json:"clientName"`
		ClientVersion json.RawMessage `json:"clientVersion"`
		Manufacturer  json.RawMessage `json:"manufacturer"`
		Model         json.RawMessage `json:"model"`
		SDKVersion    json.RawMessage `json:"sdkVersion"`
	}
	// Field names match case-insensitively, as for any struct. Anything but
	// an object, or a name that isn't a string, leaves the field empty.
	_ = json.Unmarshal(data, &raw)
	_ = json.Unmarshal(raw.DeviceID, &d.DeviceID)
	_ = json.Unmarshal(raw.ClientName, &d.ClientName)
	_ = json.Unmarshal(raw.ClientVersion, &d.ClientVersion)
	_ = json.Unmarshal(raw.Manufacturer, &d.Manufacturer)
	_ = json.Unmarshal(raw.Model, &d.Model)
	var sdk json.Number
	if json.Unmarshal(raw.SDKVersion, &sdk) == nil {
		d.SDKVersion = sdk.String()
	} else {
		_ = json.Unmarshal(raw.SDKVersion, &d.SDKVersion)
	}
	return nil
}

// deviceIDSpace namespaces the device ids sessionDeviceInfo derives.
var deviceIDSpace = uuid.MustParse("0b6f2a8e-2f4d-4b8a-9b0e-5d3c7a1f6e24")

// sessionDevice is the deviceInfo object Audiobookshelf stores with a play
// and returns in its sessions (DeviceInfo.toJSON, which leaves out unset
// fields). Silo parses no user agent, so the browser and OS fields are never
// set.
type sessionDevice struct {
	ID            string `json:"id"`
	UserID        string `json:"userId,omitempty"`
	DeviceID      string `json:"deviceId"`
	IPAddress     string `json:"ipAddress,omitempty"`
	ClientVersion string `json:"clientVersion"`
	Manufacturer  string `json:"manufacturer,omitempty"`
	Model         string `json:"model,omitempty"`
	SDKVersion    string `json:"sdkVersion,omitempty"`
	ClientName    string `json:"clientName"`
	DeviceName    string `json:"deviceName,omitempty"`
}

// sessionDevice is the device a play from this client records
// (DeviceInfo.setData): the client's fields, the caller and address, and a
// deviceName and clientName filled in for the official apps. Its id is
// stable per account and client device, as Audiobookshelf reuses a known
// device's id.
func (d absDeviceInfo) sessionDevice(userID, ipAddress string) sessionDevice {
	out := sessionDevice{
		UserID:        userID,
		DeviceID:      stripHTML(d.DeviceID),
		IPAddress:     ipAddress,
		ClientVersion: cmp.Or(stripHTML(d.ClientVersion), ServerVersion),
		Manufacturer:  stripHTML(d.Manufacturer),
		Model:         stripHTML(d.Model),
		SDKVersion:    stripHTML(d.SDKVersion),
		ClientName:    stripHTML(d.ClientName),
	}
	if out.DeviceID != "" {
		out.ID = uuid.NewSHA1(deviceIDSpace, []byte(userID+"\x00"+out.DeviceID)).String()
	} else {
		out.ID = uuid.NewString()
		out.DeviceID = out.ID
	}
	switch {
	case out.SDKVersion != "":
		out.ClientName = cmp.Or(out.ClientName, "Abs Android")
		out.DeviceName = cmp.Or(out.Manufacturer, "Unknown") + " " + out.Model
	case out.Model != "":
		out.ClientName = cmp.Or(out.ClientName, "Abs iOS")
		out.DeviceName = cmp.Or(out.Manufacturer, "Unknown") + " " + out.Model
	default:
		out.ClientName = cmp.Or(out.ClientName, "Unknown")
	}
	return out
}

// describeDevice is Audiobookshelf's PlaybackSession.deviceDescription,
// which user_item_progress_updated carries.
func describeDevice(model, sdkVersion, clientVersion string) string {
	switch {
	case model != "" && sdkVersion != "":
		return model + " SDK " + sdkVersion + " / v" + clientVersion
	case model != "":
		return model + " / v" + clientVersion
	default:
		return "No Device Info"
	}
}

// storedDeviceDescription is describeDevice for a session's stored device.
func storedDeviceDescription(raw json.RawMessage) string {
	var d sessionDevice
	if len(raw) == 0 || json.Unmarshal(raw, &d) != nil {
		return describeDevice("", "", "")
	}
	return describeDevice(d.Model, d.SDKVersion, d.ClientVersion)
}

// absPlaybackClientInfo names the client of a play: the deviceInfo the client
// sent, else the request headers.
func absPlaybackClientInfo(r *http.Request, device absDeviceInfo) playback.ClientInfo {
	client := absPlaybackClientInfoFromRequest(r)
	// No client here is recorded under the name reserved for another app's
	// session on the native API.
	if name := strings.TrimSpace(playback.WithoutGrantedAppClientName(device.ClientName)); name != "" {
		// The headers may describe another client, so their version is not
		// carried over to the one deviceInfo names.
		client.Name, client.Version = name, strings.TrimSpace(device.ClientVersion)
	}
	return client
}

func absPlaybackClientInfoFromRequest(r *http.Request) playback.ClientInfo {
	if r == nil {
		return playback.ClientInfo{Name: "Audiobookshelf"}
	}
	name := playback.WithoutGrantedAppClientName(firstHeaderValue(r,
		"X-Silo-Client",
		"X-Client-Name",
		"X-Device-Name",
		"X-Emby-Client",
	))
	if name == "" {
		name = "Audiobookshelf"
	}
	return playback.ClientInfo{
		Name: name,
		Version: firstHeaderValue(r,
			"X-Silo-Client-Version",
			"X-Client-Version",
			"X-Emby-Client-Version",
		),
		UserAgent: r.UserAgent(),
	}
}

func firstHeaderValue(r *http.Request, names ...string) string {
	for _, name := range names {
		if value := strings.TrimSpace(r.Header.Get(name)); value != "" {
			return value
		}
	}
	return ""
}

func requestClientIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	if ip := clientip.FromContext(r.Context()); ip != "" {
		return ip
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}
