package tonemap

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
)

const ffmpegLogKey = "ffmpeg"

// maxSmokeFailureLineBytes bounds the FFmpeg error a probe log line carries.
// The last line alone is often FFmpeg's generic "Error parsing global
// options", so smokeFailureLine keeps the line before it too.
const maxSmokeFailureLineBytes = 300

// smokeFailureLine returns the last two non-empty lines FFmpeg printed, which name
// the failing device or filter, or the process error when it printed nothing.
func smokeFailureLine(output []byte, err error) string {
	var lines []string
	for _, candidate := range strings.Split(string(output), "\n") {
		if trimmed := strings.TrimSpace(ffmpegContextAddress.ReplaceAllString(candidate, "")); trimmed != "" {
			lines = append(lines, trimmed)
		}
	}
	if len(lines) > 2 {
		lines = lines[len(lines)-2:]
	}
	line := strings.Join(lines, " | ")
	if line == "" && err != nil {
		line = err.Error()
	}
	if len(line) > maxSmokeFailureLineBytes {
		line = strings.ToValidUTF8(line[:maxSmokeFailureLineBytes], "")
	}
	return line
}

// ffmpegContextAddress matches the pointer FFmpeg prints in a log prefix such
// as "[AVHWDeviceContext @ 0x55e4c6a3a2c0]". It differs on every run, so it is
// dropped to keep an unchanged failure from looking like a new one.
var ffmpegContextAddress = regexp.MustCompile(`\s*@\s*0x[0-9a-fA-F]+`)

// probeResultLogged holds the last result line logged under each probe cache
// key, which covers the FFmpeg binary, the hardware configuration, the driver
// and the cache generation. A result that misses a configured hardware
// executor is re-probed every probeNegativeTTL, so it is logged when it first
// appears or changes, not on every retry. A re-probe after
// InvalidateProbeCache has a new generation and so always logs.
var probeResultLogged sync.Map

// logProbeResult records which tone-map executors validated. Without it an
// operator whose GPU fails the hardware smoke sees only software transcodes,
// or a refused HDR playback, and nothing saying why.
func logProbeResult(ctx context.Context, cacheKey, ffmpegPath, hardwareBackend, hardwareDevice string, result ProbeResult, verdict hardwareProbeVerdict) {
	capabilities := result.Capabilities
	backend := strings.ToLower(strings.TrimSpace(hardwareBackend))
	device := strings.TrimSpace(hardwareDevice)
	attrs := []any{"component", "tonemap", ffmpegLogKey, ffmpegPath}
	software := capabilityFor(capabilities, ModeSoftware, BackendSoftware)
	attrs = append(attrs, "software_filter", software.Filter, "software_kinds", joinSourceKinds(software.SourceKinds))
	hardwareConfigured := false
	switch backend {
	case BackendQSV, BackendVAAPI, BackendNVENC, BackendVideoToolbox:
		hardwareConfigured = true
		hardware := capabilityFor(capabilities, ModeHardware, backend)
		attrs = append(attrs,
			"hardware_backend", backend, "hardware_device", device,
			"hardware_filter", verdict.filter, "hardware_kinds", joinSourceKinds(hardware.SourceKinds))
		if result.VulkanTimedOut() {
			attrs = append(attrs, "timed_out", "Vulkan test conversion")
		}
		if len(hardware.SourceKinds) == 0 {
			switch {
			case verdict.listed:
				attrs = append(attrs, "reason", "the hardware tone-map test conversion failed", "ffmpeg_error", verdict.failure)
			case verdict.failure != "":
				attrs = append(attrs, "reason", verdict.failure)
			default:
				attrs = append(attrs, "reason", "this FFmpeg build does not list the filters or encoder the hardware graph needs")
			}
		} else if verdict.failure != "" {
			// Some kinds, or some devices, failed; say why.
			attrs = append(attrs, "ffmpeg_error", verdict.failure)
		}
	}
	summary := fmt.Sprint(attrs...)
	if previous, loaded := probeResultLogged.Swap(cacheKey, summary); loaded && previous == summary {
		return
	}
	if hardwareConfigured && len(capabilityFor(capabilities, ModeHardware, backend).SourceKinds) == 0 {
		slog.WarnContext(ctx, "hardware HDR tone mapping is unavailable, so HDR transcodes tone map in software or are refused when software tone mapping is off", attrs...)
		return
	}
	slog.InfoContext(ctx, "tone-map probe finished", attrs...)
}

// logProbeUnfinished records each distinct setup failure or deadline once.
// An incomplete probe cannot replace a verified inventory.
func logProbeUnfinished(ctx context.Context, cacheKey, ffmpegPath, hardwareBackend, hardwareDevice string, verdict hardwareProbeVerdict, err error) {
	backend := strings.ToLower(strings.TrimSpace(hardwareBackend))
	device := strings.TrimSpace(hardwareDevice)
	errText := distinctErrorLines(err)
	summary := verdict.timedOut + "\x00" + errText
	// A slot of its own, so a probe that alternates between finishing and
	// timing out does not log on every flip.
	if previous, loaded := probeResultLogged.Swap(cacheKey+"\x00unfinished", summary); loaded && previous == summary {
		return
	}
	slog.WarnContext(ctx, "tone-map probe did not finish",
		"component", "tonemap", ffmpegLogKey, ffmpegPath, "hardware_backend", backend, "hardware_device", device,
		"hardware_filter", verdict.filter, "timed_out", verdict.timedOut, "error", errText)
}

// distinctErrorLines collapses a joined error whose commands all timed out the
// same way into one line per distinct cause.
func distinctErrorLines(err error) string {
	var lines []string
	for _, line := range strings.Split(err.Error(), "\n") {
		if line = strings.TrimSpace(line); line != "" && !slices.Contains(lines, line) {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "; ")
}

// capabilityFor returns the capability for an executor, or the zero value.
func capabilityFor(capabilities Capabilities, mode Mode, backend string) Capability {
	for _, capability := range capabilities {
		if capability.Mode == mode && capability.Backend == backend {
			return capability
		}
	}
	return Capability{}
}

// joinSourceKinds formats source kinds for a log attribute.
func joinSourceKinds(kinds []SourceKind) string {
	names := make([]string, len(kinds))
	for i, kind := range kinds {
		names[i] = string(kind)
	}
	return strings.Join(names, ",")
}
