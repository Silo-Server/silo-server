package handlers

import (
	"cmp"
	"context"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/buildinfo"
	"github.com/Silo-Server/silo-server/internal/logredact"
	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/playback"
)

const remoteNodeInventoryProbeTimeout = 5 * time.Second

// playbackSettings reports the playback configuration a local probe should run
// under. It is a function rather than three strings because these settings hot
// reload: frozen at construction, /admin/system/hw-accel would keep probing the
// backend and devices the process started with, and the Playback settings page
// would show an operator a verification result for the configuration they just
// replaced.
type playbackSettings func() (ffmpegPath, hwAccel, hwDevice string)

// SystemHandler serves read-only system inspection endpoints.
type SystemHandler struct {
	transcodePool *nodepool.TranscodePool
	nodeKeys      nodeauth.Keyring
	playback      playbackSettings
	buildInfo     buildinfo.Info
	// SavedSettings reads the settings in effect as the settings page shows
	// them. Nil leaves CheckedSettings out of every answer.
	SavedSettings func(context.Context) (map[string]string, error)
}

// NewSystemHandler creates a SystemHandler. playback supplies the current
// playback settings on each call, so a local probe verifies the backend and
// devices this host would transcode on right now.
func NewSystemHandler(transcodePool *nodepool.TranscodePool, nodeKeys nodeauth.Keyring, playback playbackSettings) *SystemHandler {
	if playback == nil {
		playback = func() (string, string, string) { return "", "", "" }
	}
	return &SystemHandler{
		transcodePool: transcodePool,
		nodeKeys:      nodeKeys,
		playback:      playback,
		buildInfo:     buildinfo.Current(),
	}
}

// NodeHWAccel reports one transcode node's GPU inventory.
type NodeHWAccel struct {
	NodeURL             string                      `json:"node_url"`
	NodeName            string                      `json:"node_name,omitempty"`
	Resolved            string                      `json:"resolved,omitempty"`
	RenderDevices       []string                    `json:"render_devices,omitempty"`
	RenderDeviceDetails []playback.RenderDeviceInfo `json:"render_device_details,omitempty"`
	Error               string                      `json:"error,omitempty"`
}

// HWAccelInventory is the admin hw-accel response: the primary probe (flat,
// backward compatible with the previous single-probe response) plus every
// healthy node's inventory. playback.hw_device is one cluster-wide value, so
// the UI needs all node inventories to warn when they diverge (devices must
// exist at identical paths on every node for the setting to be safe).
type HWAccelInventory struct {
	playback.HWAccelInfo
	Nodes []NodeHWAccel `json:"nodes,omitempty"`
	// CheckedSettings holds the saved hardware and FFmpeg settings when this
	// host answered and ran its probe with exactly those. It is absent when the
	// running configuration differs from the saved one, such as before a
	// reload, and for a node, whose configuration this server cannot see.
	CheckedSettings map[string]string `json:"checked_settings,omitempty"`
}

// ReadHardwareAcceleration preserves the bridge inventory and deadline behavior
// for typed transports without serializing through the legacy handler.
func (h *SystemHandler) ReadHardwareAcceleration(w http.ResponseWriter, r *http.Request) HWAccelInventory {
	var healthy []*nodepool.Node
	if h.transcodePool != nil {
		for _, node := range h.transcodePool.Nodes() {
			if node != nil && node.Enabled && node.Healthy {
				healthy = append(healthy, node)
			}
		}
	}
	if len(healthy) == 0 {
		return h.localHWAccel(w, r)
	}

	// The fan-out waits for its slowest node, whose budget can pass the API
	// listener's write timeout — the same reason the local walk extends the
	// deadline. Sized to the largest per-node budget, since the fetches run
	// concurrently.
	maxBudget := time.Duration(0)
	for _, node := range healthy {
		if budget := h.remoteInventoryTimeout(node); budget > maxBudget {
			maxBudget = budget
		}
	}
	extendWriteDeadlineBy(w, r, maxBudget+hwAccelWriteSlack)

	inventory := HWAccelInventory{Nodes: make([]NodeHWAccel, len(healthy))}
	infos := make([]playback.HWAccelInfo, len(healthy))
	errs := make([]error, len(healthy))
	var wg sync.WaitGroup
	for i, node := range healthy {
		wg.Go(func() {
			infos[i], errs[i] = h.fetchRemoteHWAccel(r.Context(), node)
		})
	}
	wg.Wait()

	for i, node := range healthy {
		entry := NodeHWAccel{NodeURL: node.URL, NodeName: node.Name}
		if errs[i] != nil {
			slog.WarnContext(r.Context(), "hw-accel: node probe failed", "component", "api",
				"node", logredact.SanitizeURL(node.URL), "error", errs[i])
			entry.Error = errs[i].Error()
		} else {
			entry.Resolved = infos[i].Resolved
			entry.RenderDevices = infos[i].RenderDevices
			entry.RenderDeviceDetails = infos[i].RenderDeviceDetails
		}
		inventory.Nodes[i] = entry
	}

	// Primary flat fields: the first node that answered; if none did, fall
	// back to a local probe (matching the historical fallback behavior).
	primaried := false
	for i := range healthy {
		if errs[i] == nil {
			inventory.HWAccelInfo = infos[i]
			primaried = true
			break
		}
	}
	if !primaried {
		local := h.localHWAccel(w, r)
		local.Nodes = inventory.Nodes
		return local
	}
	return inventory
}

// localHWAccel probes this host against its current playback settings.
//
// A zero-value handler answers with the ffmpeg on PATH and auto-detection
// rather than panicking: tests build one directly, and the accessor is wiring
// this method should not depend on having received.
func (h *SystemHandler) localHWAccel(w http.ResponseWriter, r *http.Request) HWAccelInventory {
	var ffmpegPath, hwAccel, hwDevice string
	if h.playback != nil {
		ffmpegPath, hwAccel, hwDevice = h.playback()
	}
	extendHWAccelWriteDeadline(w, r, hwDevice)
	return HWAccelInventory{
		HWAccelInfo:     playback.DetectHWAccelWithFFmpeg(hwAccel, ffmpegPath, hwDevice),
		CheckedSettings: h.checkedSettings(r.Context(), ffmpegPath, hwAccel, hwDevice),
	}
}

const (
	hwAccelKey  = "playback.hw_accel"
	hwDeviceKey = "playback.hw_device"
)

// checkedSettings returns the saved settings when they are the ones a probe
// just ran with, and nil when they differ or cannot be read. The running
// FFmpeg path is already resolved (normalizeLoadedConfig), so the saved one is
// compared as this host resolves it.
func (h *SystemHandler) checkedSettings(ctx context.Context, ffmpegPath, hwAccel, hwDevice string) map[string]string {
	if h.SavedSettings == nil {
		return nil
	}
	saved, err := h.SavedSettings(ctx)
	if err != nil {
		slog.WarnContext(ctx, "hw-accel: saved settings could not be read", "component", "api", "error", err)
		return nil
	}
	backend := func(value string) string { return cmp.Or(strings.TrimSpace(value), "auto") }
	if backend(saved[hwAccelKey]) != backend(hwAccel) ||
		strings.TrimSpace(saved[hwDeviceKey]) != strings.TrimSpace(hwDevice) ||
		playback.ResolveFFmpegPath(saved[ffmpegPathKey]) != playback.ResolveFFmpegPath(ffmpegPath) {
		return nil
	}
	return map[string]string{
		hwAccelKey:    saved[hwAccelKey],
		hwDeviceKey:   saved[hwDeviceKey],
		ffmpegPathKey: saved[ffmpegPathKey],
	}
}

// hwAccelWriteSlack covers reading the node list and writing the JSON around the
// walk this route runs.
const hwAccelWriteSlack = 15 * time.Second

// extendHWAccelWriteDeadline lifts this connection's write deadline to cover a
// synchronous hardware walk.
//
// The walk is bounded by its own budget, which scales with the configured device
// set: eight Intel render devices draw five ffmpeg commands each at three
// seconds apiece, which is already past the API listener's 120-second write
// timeout. Without this the settings page loses its response while every probe
// is still inside its bound, and the operator sees a failed request for a probe
// that is about to succeed. The re-probe route extends its deadline for exactly
// the same reason.
func extendHWAccelWriteDeadline(w http.ResponseWriter, r *http.Request, hwDevice string) {
	extendWriteDeadlineBy(w, r, playback.HWAccelWalkTimeout(hwDevice)+hwAccelWriteSlack)
}

func extendWriteDeadlineBy(w http.ResponseWriter, r *http.Request, budget time.Duration) {
	if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(budget)); err != nil {
		// A ResponseWriter that cannot carry a deadline (a test recorder, a
		// wrapper that does not unwrap) is not a reason to refuse the probe.
		slog.WarnContext(r.Context(), "hw-accel write deadline not extended", "component", "api",
			"budget", budget, "error", err)
	}
}

func (h *SystemHandler) fetchRemoteHWAccel(ctx context.Context, node *nodepool.Node) (playback.HWAccelInfo, error) {
	requestCtx, cancel := context.WithTimeout(ctx, h.remoteInventoryTimeout(node))
	defer cancel()
	return fetchRemoteNodeCapabilities(requestCtx, node.SignTarget(), node.URL, h.nodeKeys)
}

// remoteInventoryTimeout bounds one node's inventory fetch by that node's own
// cold probe budget — its stored report and its effective override, exactly
// how the playback and download paths price a cold read. A warm node answers
// from cache in milliseconds either way; what this sizes is the node whose
// caches were just invalidated (a widened device override is the common case),
// whose full walk legitimately takes past the old flat five seconds — cutting
// it off reported the node as failed on the Playback settings page while it
// was still inside its own advertised budget. The flat constant survives as
// the floor, so a node the cluster prices at nothing still gets a real chance
// to answer, and it is the whole bound only when nothing is known at all.
func (h *SystemHandler) remoteInventoryTimeout(node *nodepool.Node) time.Duration {
	var hwAccel, hwDevice string
	if h.playback != nil {
		_, hwAccel, hwDevice = h.playback()
	}
	return playback.ColdCapabilityRequestTimeout(
		node.StoredCapabilities(),
		node.EffectiveHWAccel(hwAccel),
		node.EffectiveHWDevice(hwDevice),
		remoteNodeInventoryProbeTimeout,
	)
}
