package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/downloads"
	"github.com/Silo-Server/silo-server/internal/httpstream"
	"github.com/Silo-Server/silo-server/internal/logredact"
	"github.com/Silo-Server/silo-server/internal/netaccess"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// DownloadService is the interface that the download handler depends on. A
// non-empty deviceID (from the X-Silo-Device-Id header) selects the managed
// device-library lifecycle; empty is the ephemeral/account-level path.
type DownloadService interface {
	Capability(ctx context.Context, userID int) (downloads.Capability, error)
	Create(ctx context.Context, userID int, req downloads.CreateRequest, filter catalog.AccessFilter) (*downloads.Download, error)
	CreateSeries(ctx context.Context, userID int, req downloads.CreateRequest, filter catalog.AccessFilter) ([]*downloads.Download, string, []downloads.SkippedDownload, error)
	CreateSeason(ctx context.Context, userID int, req downloads.CreateRequest, seasonNumber int, filter catalog.AccessFilter) ([]*downloads.Download, string, []downloads.SkippedDownload, error)
	CreateSubscription(ctx context.Context, userID int, req downloads.SubscriptionRequest, filter catalog.AccessFilter) (*downloads.SubscriptionResult, error)
	ListSubscriptions(ctx context.Context, userID int, profileID, deviceID string) ([]*downloads.Subscription, error)
	GetSubscription(ctx context.Context, userID int, profileID, deviceID, id string) (*downloads.Subscription, error)
	UpdateSubscription(ctx context.Context, userID int, profileID, deviceID, id string, patch downloads.SubscriptionPatch, filter catalog.AccessFilter) (*downloads.SubscriptionResult, error)
	DeleteSubscription(ctx context.Context, userID int, profileID, deviceID, id string) error
	SyncSubscriptions(ctx context.Context, userID int, profileID, deviceID string, filter catalog.AccessFilter) (int, error)
	ServeDirect(ctx context.Context, w http.ResponseWriter, r *http.Request, userID, fileID int, format string, filter catalog.AccessFilter) error
	ServeFile(ctx context.Context, w http.ResponseWriter, r *http.Request, userID int, profileID, deviceID, downloadID string, filter catalog.AccessFilter) error
	List(ctx context.Context, userID int, profileID, deviceID string, filter catalog.AccessFilter) ([]*downloads.Download, error)
	Delete(ctx context.Context, userID int, profileID, deviceID, downloadID string, filter catalog.AccessFilter) error
	PatchStatus(ctx context.Context, userID int, profileID, deviceID, downloadID, status string) error
	BuildManifest(ctx context.Context, userID int, profileID, deviceID, downloadID string, filter catalog.AccessFilter) (*downloads.OfflineManifest, error)
	BuildBatchManifests(ctx context.Context, userID int, profileID, deviceID, batchID string, filter catalog.AccessFilter) ([]*downloads.OfflineManifest, []downloads.SkippedManifest, error)
	ServeArtwork(ctx context.Context, w http.ResponseWriter, r *http.Request, userID int, profileID, deviceID, downloadID, kind string, filter catalog.AccessFilter) error
	ServeSubtitle(ctx context.Context, w http.ResponseWriter, r *http.Request, userID int, profileID, deviceID, downloadID, ref string, filter catalog.AccessFilter) error
}

// DownloadHandler handles download endpoints.
type DownloadHandler struct {
	// FileNamesVisible reports whether the caller may see file names
	// (ItemsHandler.CanViewFilePaths). Optional: without it no caller does, and
	// every download is named by its title.
	FileNamesVisible func(context.Context) bool
	svc              DownloadService
	nodePlanner      nodepool.DownloadPlanner
	jwtSecret        func() string
	streamTokens     *auth.StreamTokens
	proxyHTTPClient  *http.Client
	linkIssuer       DirectDownloadLinkIssuer
	preflightMu      sync.Mutex
	preflightCache   map[string]proxyPreflightResult
}

type proxyPreflightResult struct {
	reachable bool
	expiresAt time.Time
}

// NewDownloadHandler creates a new DownloadHandler.
func NewDownloadHandler(svc DownloadService) *DownloadHandler {
	return &DownloadHandler{
		svc:            svc,
		preflightCache: make(map[string]proxyPreflightResult),
		proxyHTTPClient: &http.Client{
			Timeout: 3 * time.Second,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

// SetProxyDelivery enables stateless proxy-node egress after the API service
// has authorized and resolved a download target. It is optional; integrated
// deployments continue to serve bytes locally.
func (h *DownloadHandler) SetProxyDelivery(planner nodepool.DownloadPlanner, jwtSecret func() string) {
	h.nodePlanner = planner
	h.jwtSecret = jwtSecret
}

// SetStreamTokens makes proxy download tokens follow the proxy's token format:
// Ed25519 for a proxy that verifies it, HS256 otherwise. Without it every
// download token is HS256.
func (h *DownloadHandler) SetStreamTokens(tokens *auth.StreamTokens) {
	h.streamTokens = tokens
}

// DirectDownloadLinkIssuer signs direct-download link tokens;
// auth.JWTService implements it.
type DirectDownloadLinkIssuer interface {
	GenerateDirectDownloadLinkToken(userID int, role, sessionID, profileID string, impersonatorUserID *int, fileID int) (string, time.Time, error)
}

// ErrDirectDownloadLinksUnavailable reports that link minting is not wired:
// no issuer, or a download service that cannot authorize without serving.
var ErrDirectDownloadLinksUnavailable = errors.New("direct download links are not configured")

// ErrDirectDownloadLinkSession reports a caller without a login session (an
// API key). A link is bound to a session so revoking it revokes the link.
var ErrDirectDownloadLinkSession = errors.New("direct download links require a login session")

// SetDirectDownloadLinks enables CreateDirectDownloadLink.
func (h *DownloadHandler) SetDirectDownloadLinks(issuer DirectDownloadLinkIssuer) {
	h.linkIssuer = issuer
}

// CreateDirectDownloadLink authorizes fileID for the request's verified
// profile exactly as a direct download would (download policy, catalog and
// file access under the profile's scope), then mints a short-lived link token
// carrying the session, profile and file. Nothing is served or recorded. The
// direct-download routes authorize the request again when the link is used.
func (h *DownloadHandler) CreateDirectDownloadLink(ctx context.Context, fileID int) (string, time.Time, error) {
	resolver, ok := h.svc.(downloadFileResolver)
	if !ok || h.linkIssuer == nil {
		return "", time.Time{}, ErrDirectDownloadLinksUnavailable
	}
	claims := apimw.GetClaims(ctx)
	profileID := apimw.GetProfileID(ctx)
	if claims == nil || profileID == "" {
		return "", time.Time{}, downloads.ErrProfileRequired
	}
	if claims.SessionID == "" {
		return "", time.Time{}, ErrDirectDownloadLinkSession
	}
	if _, err := resolver.ResolveDirectFile(ctx, claims.UserID, fileID, "", AccessFilterFromContext(ctx, "")); err != nil {
		return "", time.Time{}, err
	}
	// A browser that opens a refused link shows an error page, so say it now.
	// The link is opened without a device header, except that a connected app's
	// requests get its enrolled key as their device.
	if checker, ok := h.svc.(directTransferChecker); ok {
		client := claims.SessionID
		if claims.GrantedAppKeyID != "" {
			client = GrantedDownloadDevicePrefix + claims.GrantedAppKeyID
		}
		if err := checker.CheckDirectTransfer(downloads.WithTransferClient(ctx, profileID, client), claims.UserID, fileID); err != nil {
			return "", time.Time{}, err
		}
	}
	return h.linkIssuer.GenerateDirectDownloadLinkToken(claims.UserID, claims.Role, claims.SessionID, profileID, claims.ImpersonatorUserID, fileID)
}

// downloadAttachmentNamer names a download's saved file for the request's
// caller (downloads.Service.AttachmentName).
type downloadAttachmentNamer interface {
	AttachmentName(ctx context.Context, target *downloads.FileTarget) string
}

// withDownloadNaming marks the request when its caller may see file names, so
// its downloads keep the file's own name instead of one built from the title.
func (h *DownloadHandler) withDownloadNaming(r *http.Request) *http.Request {
	if h.FileNamesVisible != nil && h.FileNamesVisible(r.Context()) {
		return r.WithContext(downloads.WithFileNamesVisible(r.Context()))
	}
	return r
}

type downloadFileResolver interface {
	ResolveDirectFile(ctx context.Context, userID, fileID int, format string, filter catalog.AccessFilter) (*downloads.FileTarget, error)
	ResolveManagedFile(ctx context.Context, userID int, profileID, deviceID, downloadID string, filter catalog.AccessFilter) (*downloads.FileTarget, error)
}

// GrantedDownloadDevicePrefix starts the device ID that a connected app's
// downloads get from its enrolled key.
const GrantedDownloadDevicePrefix = "silo-app-"

// directTransferChecker tells whether a direct download would be admitted.
type directTransferChecker interface {
	CheckDirectTransfer(ctx context.Context, userID, fileID int) error
}

// transferLimiter tells whether a proxy must hold a slot for what it sends.
type transferLimiter interface {
	LimitsTransfers(ctx context.Context) bool
}

var (
	_ directTransferChecker = (*downloads.Service)(nil)
	_ transferLimiter       = (*downloads.Service)(nil)
)

// withTransferClient names the client a direct or account-level download is
// for: its device, or else its login session, which a download link carries.
func withTransferClient(r *http.Request) context.Context {
	return downloads.WithTransferClient(r.Context(), apimw.GetProfileID(r.Context()), transferClientKey(r))
}

func transferClientKey(r *http.Request) string {
	if device := deviceMetadataFromRequest(r).DeviceID; device != "" {
		return device
	}
	claims := apimw.GetClaims(r.Context())
	if claims == nil {
		return ""
	}
	if claims.SessionID == "" && claims.APIKeyID > 0 {
		return "api-key-" + strconv.FormatInt(claims.APIKeyID, 10)
	}
	return claims.SessionID
}

const (
	proxyDownloadTokenTTL  = 15 * time.Minute
	proxyPreflightCacheTTL = 5 * time.Second
)

// managedIdentity returns the (profileID, deviceID) the request is acting as.
// deviceID comes ONLY from the X-Silo-Device-Id header (never the body/query);
// profileID is resolved by the viewer-access middleware from X-Profile-Id.
func managedIdentity(r *http.Request) (profileID, deviceID, deviceName, devicePlatform string) {
	device := deviceMetadataFromRequest(r)
	return apimw.GetProfileID(r.Context()), device.DeviceID, device.DeviceName, device.DevicePlatform
}

// HandleDirectDownload handles GET /direct-download?file_id=N. A legacy
// format=original query is accepted, but direct downloads remain original-only.
func (h *DownloadHandler) HandleDirectDownload(w http.ResponseWriter, r *http.Request) {
	h.handleDirectDownload(w, r, false)
}

// HandleDirectDownloadViaProxy serves the additive proxy-aware direct-download
// route while the established endpoint retains its 200/206 response contract.
func (h *DownloadHandler) HandleDirectDownloadViaProxy(w http.ResponseWriter, r *http.Request) {
	h.handleDirectDownload(w, r, true)
}

func (h *DownloadHandler) handleDirectDownload(w http.ResponseWriter, r *http.Request, delegate bool) {
	r = h.withDownloadNaming(r)
	userID := apimw.GetUserID(r.Context())
	if userID == 0 {
		writeError(w, http.StatusUnauthorized, "unauthorized", "Authentication required")
		return
	}
	if h.svc == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Downloads not configured")
		return
	}

	fileIDStr := r.URL.Query().Get("file_id")
	fileID, err := strconv.Atoi(fileIDStr)
	if err != nil || fileID <= 0 {
		writeError(w, http.StatusBadRequest, "bad_request", "file_id query parameter is required")
		return
	}

	filter := requestAccessFilter(r)
	// A proxy token is independent of the session after issue. Keep app downloads on the live session path.
	if delegate && !apimw.GetClaims(r.Context()).IsGrantedApp() {
		if handled, redirectErr := h.redirectDirectDownload(r.Context(), w, r, userID, fileID, r.URL.Query().Get("format"), filter); redirectErr != nil {
			h.writeDownloadError(w, redirectErr)
			return
		} else if handled {
			return
		}
	}
	serveCtx := downloads.WithServeAuthorized(withTransferClient(r), func(target downloads.FileTarget) {
		attachTransfer(r.Context(), userID, apimw.GetProfileID(r.Context()), target.MediaFileID)
	})
	// A multi-gigabyte original outlives the API server's absolute WriteTimeout,
	// exactly as on /downloads/{id}/file above; roll the deadline with progress
	// instead of truncating the body at 120 s.
	sw := httpstream.NewRollingDeadlineWriter(w)
	if err := h.svc.ServeDirect(serveCtx, sw, r, userID, fileID, r.URL.Query().Get("format"), filter); err != nil {
		if errors.Is(err, downloads.ErrResponseCommitted) {
			// Headers and part of the file already went out, so an error body
			// would corrupt the media response. Abort it instead, as the v2
			// stream writer requires. A client that left has canceled the
			// request; any other failure, such as a short read from storage,
			// is the server's.
			if r.Context().Err() == nil {
				slog.WarnContext(r.Context(), "direct download failed after the response started",
					"component", "downloads", "file_id", fileID, "error", err)
			}
			panic(http.ErrAbortHandler)
		}
		h.writeDownloadError(w, err)
	}
}

func (h *DownloadHandler) redirectDirectDownload(ctx context.Context, w http.ResponseWriter, r *http.Request, userID, fileID int, format string, filter catalog.AccessFilter) (bool, error) {
	resolver, secret, ok := h.proxyTarget()
	if !ok {
		return false, nil
	}
	target, err := resolver.ResolveDirectFile(ctx, userID, fileID, format, filter)
	if err != nil {
		return false, err
	}
	// The profile travels in the proxy's token, so bytes the proxy serves are
	// attributed to it as they are when this server sends the file.
	profileID := apimw.GetProfileID(ctx)
	// The redirect is not attached as a transfer: the proxy measures the file
	// itself, and this response's few bytes would record a second download.
	return h.redirectToProxy(w, r, secret, target, userID, profileID)
}

func (h *DownloadHandler) redirectManagedDownload(ctx context.Context, w http.ResponseWriter, r *http.Request, userID int, profileID, deviceID, downloadID string, filter catalog.AccessFilter) (bool, error) {
	resolver, secret, ok := h.proxyTarget()
	if !ok {
		return false, nil
	}
	target, err := resolver.ResolveManagedFile(ctx, userID, profileID, deviceID, downloadID, filter)
	if err != nil {
		return false, err
	}
	// The redirect is not attached as a transfer: the proxy measures the file
	// itself, and this response's few bytes would record a second download.
	return h.redirectToProxy(w, r, secret, target, userID, profileID)
}

func (h *DownloadHandler) proxyTarget() (downloadFileResolver, string, bool) {
	resolver, ok := h.svc.(downloadFileResolver)
	if !ok || h.nodePlanner == nil || h.jwtSecret == nil {
		return nil, "", false
	}
	secret := strings.TrimSpace(h.jwtSecret())
	if secret == "" {
		return nil, "", false
	}
	return resolver, secret, true
}

func (h *DownloadHandler) redirectToProxy(w http.ResponseWriter, r *http.Request, secret string, target *downloads.FileTarget, userID int, profileID string) (bool, error) {
	if target == nil || (strings.TrimSpace(target.Path) == "" && target.OriginArtifactID == "") {
		return false, fmt.Errorf("download target is empty")
	}
	if target.OriginArtifactID != "" && strings.TrimSpace(target.OriginNodeURL) == "" {
		return false, nil
	}
	if !target.ProxyEligible {
		return false, nil
	}
	reservationKey := target.DownloadID
	if reservationKey == "" {
		reservationKey = fmt.Sprintf("direct-%d-%d", userID, target.MediaFileID)
	}
	sessionID := fmt.Sprintf("download-%s-%d", reservationKey, time.Now().UnixNano())
	accessPath := netaccess.PathFromContext(r.Context())
	// The token is bound to the proxy's stream_nodes row, so a proxy with no
	// row id is never picked: a token it could not be bound to would let any
	// proxy serve it.
	plan := h.nodePlanner.PlanDownloadWith(sessionID, func(node *nodepool.Node) bool {
		return node.ID > 0 && node.ClientURLFor(accessPath) != ""
	}, target.OriginNodeGroup)
	if plan.ProxyNode == nil {
		return false, nil
	}
	releaseReservation := func() { h.nodePlanner.ReleaseSession(sessionID) }
	clientBase := plan.ProxyNode.ClientURLFor(accessPath)
	if clientBase == "" {
		releaseReservation()
		return false, nil
	}
	mediaPath := target.Path
	downloadFilename := ""
	if namer, ok := h.svc.(downloadAttachmentNamer); ok {
		downloadFilename = namer.AttachmentName(r.Context(), target)
	} else if target.OriginArtifactID != "" && strings.TrimSpace(target.Path) != "" {
		downloadFilename = filepath.Base(target.Path)
	}
	if target.OriginArtifactID != "" {
		mediaPath = ""
	}
	playMethod := streamtoken.PlayMethodDownload
	if target.ExpectedExecutionFingerprint != "" {
		if target.ExpectedArtifactSize <= 0 {
			releaseReservation()
			return false, nil
		}
		playMethod = streamtoken.PlayMethodToneMapDownload
	}
	if limiter, ok := h.svc.(transferLimiter); ok && limiter.LimitsTransfers(r.Context()) {
		playMethod = streamtoken.PlayMethodHeldDownload
	}
	// pxnid binds the HS256 token to the proxy; an Ed25519 token is bound by
	// renid as well, which the signer sets for the same proxy.
	token, err := auth.SignStreamTokenFor(h.streamTokens, secret, plan.ProxyNode, streamtoken.Claims{
		SessionID:                    sessionID,
		MediaPath:                    mediaPath,
		PlayMethod:                   playMethod,
		TranscodeNode:                target.OriginNodeURL,
		DownloadArtifactID:           target.OriginArtifactID,
		DownloadArtifactRowID:        target.ArtifactID,
		DownloadArtifactSize:         target.ExpectedArtifactSize,
		DownloadExecutionFingerprint: target.ExpectedExecutionFingerprint,
		DownloadFilename:             downloadFilename,
		DownloadID:                   target.DownloadID,
		DownloadClient:               transferClientKey(r),
		UserID:                       userID,
		ProfileID:                    profileID,
		MediaFileID:                  target.MediaFileID,
		ProxyNodeID:                  plan.ProxyNode.ID,
	}, proxyDownloadTokenTTL)
	if err != nil {
		// No current signing keys, or no usable key for this proxy's row:
		// this server serves the download, as when the preflight fails.
		slog.WarnContext(r.Context(), "could not sign a proxy download token; serving the download from this server",
			"proxy_node_id", plan.ProxyNode.ID, "error", err)
		releaseReservation()
		return false, nil
	}
	// The location is what the client downloads from, so it uses the proxy's
	// client-facing URL for this access path. The preflight below dials the
	// proxy's backend URL instead: that is the address this server reaches the
	// node on (health sweeps, force-reload), while a client-facing origin may
	// be unreachable from here — a tailnet origin resolves only on tailnet
	// members, and this process need not be one. The verdict is about the
	// proxy's ability to read the file, not about any one access path, so the
	// cache key is the backend URL, the proxy's row id and the target, and is
	// shared by every path. The row id is in it because the token is bound to
	// that row: two rows that share a backend URL answer differently.
	tokenPath := "/downloads/file/" + url.PathEscape(token)
	location := clientBase + tokenPath
	targetKey := target.Path
	if target.OriginArtifactID != "" {
		targetKey = target.OriginNodeURL + "\x00" + target.OriginArtifactID
	}
	backendBase := strings.TrimRight(plan.ProxyNode.URL, "/")
	// An older proxy refuses a held download's token and serves the other.
	cacheKey := backendBase + "\x00" + strconv.Itoa(plan.ProxyNode.ID) + "\x00" + playMethod + "\x00" + targetKey
	if !h.proxyCanServe(r.Context(), cacheKey, backendBase+tokenPath) {
		releaseReservation()
		return false, nil
	}
	// A HEAD request only proves that the proxy can read the selected path; the
	// proxy deliberately does not count it as an active transfer. Release the
	// provisional slot before redirecting so a probe cannot hold max_jobs
	// capacity until the planner's reservation bridge expires.
	if r.Method == http.MethodHead {
		releaseReservation()
	}
	http.Redirect(w, r, location, http.StatusTemporaryRedirect)
	return true, nil
}

// proxyCanServe reports whether the proxy answers a HEAD for the signed token
// at probeURL, its backend address. Verdicts are cached briefly per cacheKey.
func (h *DownloadHandler) proxyCanServe(ctx context.Context, cacheKey, probeURL string) bool {
	now := time.Now()
	h.preflightMu.Lock()
	for key, cached := range h.preflightCache {
		if !now.Before(cached.expiresAt) {
			delete(h.preflightCache, key)
		}
	}
	if cached, ok := h.preflightCache[cacheKey]; ok && now.Before(cached.expiresAt) {
		h.preflightMu.Unlock()
		return cached.reachable
	}
	h.preflightMu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodHead, probeURL, nil)
	if err != nil {
		return false
	}
	client := h.proxyHTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	reachable := false
	if err != nil {
		// The probe URL carries the signed download token in its path.
		slog.DebugContext(ctx, "download proxy preflight failed; serving locally", "component", "api", "error", logredact.SanitizeURLError(err))
	} else {
		_ = resp.Body.Close()
		reachable = resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices
	}
	if err == nil && !reachable {
		// A proxy that refuses the token it was issued (403, or 503 while it
		// cannot name itself) is misconfigured, and every download it would
		// have served leaves through the API. The cache above spaces this to
		// one line per proxy and target every few seconds.
		level := slog.LevelDebug
		if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusServiceUnavailable {
			level = slog.LevelWarn
		}
		slog.Log(ctx, level, "download proxy preflight unavailable; serving locally", "component", "api", "status", resp.StatusCode)
	}
	h.preflightMu.Lock()
	if h.preflightCache == nil {
		h.preflightCache = make(map[string]proxyPreflightResult)
	}
	h.preflightCache[cacheKey] = proxyPreflightResult{reachable: reachable, expiresAt: now.Add(proxyPreflightCacheTTL)}
	h.preflightMu.Unlock()
	return reachable
}

func (h *DownloadHandler) writeDownloadError(w http.ResponseWriter, err error) {
	if seconds := downloads.LimitRetryAfter(err); seconds > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(seconds))
	}
	switch {
	case errors.Is(err, downloads.ErrFeatureDisabled):
		writeError(w, http.StatusForbidden, "feature_disabled", "Downloads are disabled")
	case errors.Is(err, downloads.ErrDownloadNotAllowed):
		writeError(w, http.StatusForbidden, "forbidden", "You are not allowed to download")
	case errors.Is(err, downloads.ErrTranscodeDisabled):
		writeError(w, http.StatusForbidden, "transcode_disabled", "Download transcoding is disabled")
	case errors.Is(err, downloads.ErrInvalidQuality):
		writeError(w, http.StatusBadRequest, "invalid_quality", "Unknown download quality")
	case errors.Is(err, downloads.ErrProfileRequired):
		writeError(w, http.StatusBadRequest, "profile_required", "A profile is required for managed downloads")
	case errors.Is(err, downloads.ErrBulkQualityUnavailable):
		writeError(w, http.StatusNotImplemented, "bulk_quality_unavailable", "Bitrate quality is not available for bulk downloads yet")
	case errors.Is(err, downloads.ErrCapacityUnavailable):
		writeError(w, http.StatusServiceUnavailable, "capacity_unavailable", "Download preparation capacity is currently unavailable")
	case errors.Is(err, downloads.ErrCapabilityUnavailable):
		writeError(w, http.StatusServiceUnavailable, "capability_unavailable", "Download preparation capabilities are temporarily unavailable")
	case errors.Is(err, downloads.ErrQualityUnavailable):
		writeError(w, http.StatusNotImplemented, "quality_unavailable", "This download quality is not available")
	case errors.Is(err, downloads.ErrFormatUnavailable):
		writeError(w, http.StatusNotImplemented, "format_unavailable", "This download format is not available yet")
	case errors.Is(err, downloads.ErrConcurrentLimitReached):
		writeError(w, http.StatusTooManyRequests, "download_limit_exceeded", "Maximum concurrent downloads reached")
	case errors.Is(err, downloads.ErrPeriodLimitReached):
		writeError(w, http.StatusTooManyRequests, "download_quota_exceeded", "Download quota exceeded for this period")
	case errors.Is(err, downloads.ErrNoDownloadableEpisodes):
		writeError(w, http.StatusNotFound, "no_downloadable_episodes", "No downloadable episodes found")
	case errors.Is(err, catalog.ErrItemNotFound):
		writeError(w, http.StatusNotFound, "not_found", "Media item not found")
	default:
		slog.Error("download operation failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "Failed to process download")
	}
}
