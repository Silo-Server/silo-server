package jellycompat

import (
	"context"
	"errors"
	"maps"
	"strings"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/noderouting"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/tonemap"
)

// applyCompatHEVCFallback reports a pending probe only when no current route
// can play the source. The HEVC target followed HEVC's limits, so restore
// H.264's own limits before checking the client's fallback profile.
func (h *PlaybackHandler) applyCompatHEVCFallback(ctx context.Context, source *PlaybackMediaSource, profile DeviceProfile, probes map[string]tonemap.ProbeResult) bool {
	if !source.SupportsTranscoding || compatSourceTargetVideoCodec(*source) != compatVideoCodecHEVC {
		return false
	}
	ready, pending := h.compatHEVCExecutable(ctx, *source, probes)
	if ready {
		return false
	}
	source.TargetVideoCodec = compatTargetVideoCodec
	source.TargetBitrateKbps, source.TargetResolution = source.h264TargetBitrateKbps, source.h264TargetResolution
	source.encodeCeilingKbps = source.h264EncodeCeilingKbps
	source.SupportsTranscoding = profile.supportsTranscodingOutput(source.Version, source.TargetAudioChannels, source.TargetBitrateKbps, source.TargetResolution)
	return pending && !source.SupportsTranscoding && !source.SupportsDirectPlay && !source.SupportsDirectStream && !source.progressiveRemuxFallback
}

// compatHEVCExecutable checks complete recipes on executors allowed by policy.
// A different worker may have passed tone mapping without an HEVC encoder.
func (h *PlaybackHandler) compatHEVCExecutable(ctx context.Context, source PlaybackMediaSource, probes map[string]tonemap.ProbeResult) (ready, pending bool) {
	compiled, err := noderouting.Candidates(noderouting.Request{
		Workload: noderouting.WorkloadVideoTranscode, Delivery: noderouting.DeliveryHLSVideo,
		Policy: h.playbackRoutingPolicy(), ProxyAllowed: h.JWTSecret != "",
	})
	if err != nil {
		return false, false
	}
	toneMapPolicy := h.compatHEVCToneMapPolicy(ctx, source)
	for _, shape := range compiled.Candidates {
		switch shape.Execution {
		case noderouting.ExecutionAPI:
			supported, retry := h.compatLocalHEVCSupportsSource(ctx, source, toneMapPolicy)
			if supported {
				return true, false
			}
			pending = pending || retry
		case noderouting.ExecutionTranscode:
			enumerator, canList := h.NodePlanner.(compatTranscodeNodeEnumerator)
			lookup, canLookup := h.NodePlanner.(compatTranscodeNodeLookup)
			if !canList || !canLookup {
				continue
			}
			for _, nodeURL := range enumerator.TranscodeNodeURLs() {
				node, ok := lookup.TranscodeNodeByURL(nodeURL)
				if !ok || !node.TakesNewWork() {
					continue
				}
				supported, retry := compatHEVCNodeSupportsSource(node, source, toneMapPolicy, probes)
				if supported {
					return true, false
				}
				pending = pending || retry
			}
		}
	}
	return false, pending
}

func (h *PlaybackHandler) compatLocalHEVCSupportsSource(ctx context.Context, source PlaybackMediaSource, policy tonemap.Policy) (ready, pending bool) {
	registry, err := h.localAudioTransformationRegistry(ctx)
	if err != nil || !registry.Available(playback.TransformationVideoToHEVCV3) ||
		(compatHLSRecipeSourceAudioChannels(source) > 0 && !compatSupportsAudioBoost(registry.Advertised())) {
		return false, false
	}
	if !compatVersionRequiresToneMap(source.Version) {
		return true, false
	}
	capabilities, err := h.localToneMapCapabilities(ctx)
	if err != nil {
		return false, false
	}
	return compatHEVCToneMapSupported(source, capabilities, policy)
}

func compatHEVCNodeSupportsSource(node *nodepool.Node, source PlaybackMediaSource, policy tonemap.Policy, probes map[string]tonemap.ProbeResult) (ready, pending bool) {
	info, ok := compatNodeReport(node)
	if !ok || !compatSupportsHEVCEncoding(info.Transformations) ||
		(compatHLSRecipeSourceAudioChannels(source) > 0 && !compatSupportsAudioBoost(info.Transformations)) {
		return false, false
	}
	// Only the live probe carries the retry header. After recovery,
	// startup still needs the health check to update the stored report.
	probe, live := probes[strings.TrimRight(node.URL, "/")]
	if live {
		if supported, retry := compatHEVCToneMapSupported(source, probe, policy); !supported {
			return false, retry
		}
	}
	ready, pending = compatHEVCToneMapSupported(source, info.ToneMapProbe(), policy)
	return ready, pending || (live && !ready)
}

func compatHEVCToneMapSupported(source PlaybackMediaSource, capabilities tonemap.ProbeResult, policy tonemap.Policy) (ready, pending bool) {
	if !compatVersionRequiresToneMap(source.Version) {
		return true, false
	}
	_, err := resolveCompatToneMapRecipeWithPolicy(&models.MediaFile{
		ID: source.FileID, HDR: source.Version.HDR, VideoTracks: source.Version.VideoTracks,
	}, capabilities, policy, "")
	return err == nil, errors.Is(err, errToneMapCapabilityUnavailable)
}

// compatHEVCRouting preserves the frozen codec while excluding executors that
// cannot run it, including the API fallback when only workers support HEVC.
func (h *PlaybackHandler) compatHEVCRouting(
	ctx context.Context,
	source PlaybackMediaSource,
	eligible func(*nodepool.Node) bool,
	excludedShapes map[string]struct{},
) (func(*nodepool.Node) bool, map[string]struct{}) {
	toneMapPolicy := h.compatHEVCToneMapPolicy(ctx, source)
	baseEligible := eligible
	eligible = func(node *nodepool.Node) bool {
		supported, _ := compatHEVCNodeSupportsSource(node, source, toneMapPolicy, nil)
		return supported && (baseEligible == nil || baseEligible(node))
	}
	if supported, _ := h.compatLocalHEVCSupportsSource(ctx, source, toneMapPolicy); !supported {
		excludedShapes = maps.Clone(excludedShapes)
		if excludedShapes == nil {
			excludedShapes = make(map[string]struct{})
		}
		excludedShapes["hls_video_api"] = struct{}{}
	}
	return eligible, excludedShapes
}

// Read policy once before the pool invokes eligibility under its lock.
func (h *PlaybackHandler) compatHEVCToneMapPolicy(ctx context.Context, source PlaybackMediaSource) tonemap.Policy {
	if !compatVersionRequiresToneMap(source.Version) {
		return tonemap.PolicyNone
	}
	return h.toneMapPolicy(ctx)
}
