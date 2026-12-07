package tonemap

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

const (
	probeCommandTimeout = 5 * time.Second
	// An NVENC smoke test initializes the NVIDIA driver, decoder, CUDA tone-map
	// filter, and encoder in a fresh FFmpeg process. Older cards can take longer
	// than the ordinary command budget on the first CUDA use even when the same
	// pipeline is fully supported once initialized.
	nvencProbeCommandTimeout = 30 * time.Second
	probeNegativeTTL         = 15 * time.Second
	// probeUnsettledDolbyVisionTTL retries a Dolby Vision smoke that failed
	// for a reason other than a refused apply_dovi option. It is longer than
	// probeNegativeTTL because an RPU path that keeps failing that way would
	// otherwise rerun the whole device matrix every 15 seconds.
	probeUnsettledDolbyVisionTTL = 5 * time.Minute
	probeTimeoutSlack            = time.Second
	// probeEndpointSlack covers what a capability endpoint spends around the
	// tone-map matrix itself: one bounded hardware detection walk (30s in
	// playback.hwAccelWalkTimeout), the transformation registry's five 3s
	// commands, and response overhead. It cannot be derived from those
	// constants — playback imports this package, not the other way round — so
	// it is raised whenever either budget grows.
	probeEndpointSlack = 51 * time.Second
	probeRequestSlack  = 5 * time.Second
)

// One deterministic 256x256 HEVC Main 10 frame. Keeping the compressed fixture
// in the binary lets production probes exercise the real decoder without
// depending on a media mount or generating source files with an encoder whose
// availability is itself under test. The dimensions deliberately exceed the
// 144x144 minimum reported by Pascal-generation NVIDIA NVDEC; a 64x64 fixture
// produced a false negative on otherwise capable GPUs such as the GeForce GTX
// 1050 Ti.
//
// The SPS must signal general_profile_idc 2 (Main 10). The 256x256 fixture
// that replaced the 64x64 one was encoded as profile_idc 4 (Rext, format
// range extensions) even though its pixel format was yuv420p10le, and every
// Intel VAAPI/QSV hardware decoder refused it with "No support for codec hevc
// profile 4", so no Intel node advertised hardware tone mapping. Software
// decoding accepts Rext and hid the regression from the software smoke.
// TestDecodeProbeFixtureIsMain10 pins the profile.
const decodeProbeFixtureBitDepth = 10

const decodeProbeFixtureBase64 = "AAAAAUABDAH//wIgAAADALAAAAMAAAMAPAjAkAAAAAFCAQECIAAAAwCwAAADAAADADygCAgEBNiAjuRZFL/y5/E/rAWoEBAQBAAAAAFEAcBy8FMkAAAAAU4BBTJHVkrcXExDP5TvxRE80UOoAQAAAwABAwAAAwABAgADX/8LAAADAAADAAErEAwDkSsBDf////+AAAAAASgBrxAgmwzKq+iGPv/9kz4R2XADPFSQkYVLvPxAuVCAAuhvgvlhUQRRzuAARkAHHgAADpgAAAMAATcAAAMADvgAAAMAY0A="

// CommandRunner executes a bounded external command and returns its combined
// output. Tests inject it to model individual FFmpeg capabilities and failures.
type CommandRunner func(context.Context, string, ...string) ([]byte, error)

// probeCacheEntry stores either a permanent complete capability result or a
// short-lived incomplete result that is eligible for retry.
type probeCacheEntry struct {
	capabilities Capabilities
	expiresAt    time.Time
}

var probeCache = struct {
	sync.Mutex
	entries map[string]probeCacheEntry
	group   singleflight.Group
	// generation counts invalidations and is part of every cache and
	// singleflight key. It is what makes InvalidateProbeCache supersede a probe
	// already in flight instead of merely clearing the map in front of it: the
	// flight stores its inventory under the generation it started in, and the
	// next caller asks a different key and therefore runs a fresh probe.
	generation uint64
}{entries: make(map[string]probeCacheEntry)}

// Probe returns the cached, smoke-tested tone-map capabilities for an FFmpeg
// binary and hardware configuration.
func Probe(ctx context.Context, ffmpegPath, hardwareBackend, hardwareDevice string) (Capabilities, error) {
	return probeCachedWithAccess(ctx, ffmpegPath, hardwareBackend, hardwareDevice, runCommand, time.Now, true)
}

// probeCached coalesces identical probes without allowing one caller's
// cancellation to abort the shared work needed by other playback requests.
func probeCached(ctx context.Context, ffmpegPath, hardwareBackend, hardwareDevice string, run CommandRunner, now func() time.Time) (Capabilities, error) {
	return probeCachedWithAccess(ctx, ffmpegPath, hardwareBackend, hardwareDevice, run, now, false)
}

func probeCachedWithAccess(
	ctx context.Context,
	ffmpegPath, hardwareBackend, hardwareDevice string,
	run CommandRunner,
	now func() time.Time,
	checkDeviceAccess bool,
) (Capabilities, error) {
	probeCache.Lock()
	key := probeCacheKey(probeCache.generation, ffmpegPath, hardwareBackend, hardwareDevice)
	if cached, ok := probeCache.entries[key]; ok && probeCacheEntryCurrent(cached, now()) {
		result := append(Capabilities(nil), cached.capabilities...)
		probeCache.Unlock()
		return result, nil
	}
	probeCache.Unlock()

	// Claimed here, on the calling goroutine, not inside the function below.
	// DoChan schedules that function and returns without waiting for it, so a
	// caller whose context is already done returns while the probe has not
	// reached its first line — and this probe runs real smoke encodes on the
	// GPU. Anything that needs the encoder to itself has to see them; see
	// ProbesInFlight.
	probesInFlight.Add(1)
	resultCh := probeCache.group.DoChan(key, func() (any, error) {
		probeCache.Lock()
		cached, ok := probeCache.entries[key]
		probeCache.Unlock()
		if ok && probeCacheEntryCurrent(cached, now()) {
			return append(Capabilities(nil), cached.capabilities...), nil
		}
		probeCtx, cancel := context.WithTimeout(context.Background(), ProbeTotalTimeout(hardwareBackend, hardwareDevice))
		defer cancel()
		result, verdict, dolbyVisionUnsettled, err := probeWithRunner(probeCtx, ffmpegPath, hardwareBackend, hardwareDevice, run, checkDeviceAccess)
		if err != nil {
			logProbeUnfinished(probeCtx, key, ffmpegPath, hardwareBackend, hardwareDevice, verdict, err)
			return nil, err
		}
		logProbeResult(probeCtx, key, ffmpegPath, hardwareBackend, hardwareDevice, result, verdict)
		entry := probeCacheEntry{capabilities: append(Capabilities(nil), result...)}
		switch {
		case !CapabilitiesComplete(result, hardwareBackend):
			entry.expiresAt = now().Add(probeNegativeTTL)
		case dolbyVisionUnsettled:
			entry.expiresAt = now().Add(probeUnsettledDolbyVisionTTL)
		}
		probeCache.Lock()
		probeCache.entries[key] = entry
		probeCache.Unlock()
		return result, nil
	})
	select {
	case <-ctx.Done():
		// The flight outlives this caller by design — its probe context is
		// rooted at Background so a canceled request cannot kill work another
		// request is waiting on — so the claim goes with the flight, not with us.
		go func() {
			<-resultCh
			probesInFlight.Add(-1)
		}()
		return nil, ctx.Err()
	case result := <-resultCh:
		probesInFlight.Add(-1)
		if result.Err != nil {
			return nil, result.Err
		}
		capabilities, ok := result.Val.(Capabilities)
		if !ok {
			return nil, errors.New("invalid shared tone-map probe result")
		}
		return append(Capabilities(nil), capabilities...), nil
	}
}

// probeWithRunner preserves deadline and cancellation failures from any
// bounded FFmpeg command. Ordinary FFmpeg failures still mean the executor is
// genuinely unsupported and produce a completed empty inventory. The Dolby
// Vision kind is outside that inventory, so its smoke counts as a settled
// refusal only when FFmpeg rejects the apply_dovi option; any other failure,
// such as a busy device, is reported as unsettled so the result is retried
// after probeUnsettledDolbyVisionTTL.
func probeWithRunner(
	ctx context.Context,
	ffmpegPath, hardwareBackend, hardwareDevice string,
	run CommandRunner,
	checkDeviceAccess bool,
) (Capabilities, hardwareProbeVerdict, bool, error) {
	var transientErr error
	timedOut := ""
	dolbyVisionUnsettled := false
	trackingRunner := func(commandCtx context.Context, name string, args ...string) ([]byte, error) {
		output, err := run(commandCtx, name, args...)
		// The Dolby Vision smoke is optional, so while the whole probe still
		// has time, its own deadline is just another unsettled failure; it
		// must not discard the standard kinds that already passed.
		if err != nil && dolbyVisionSmokeCommand(args) && ctx.Err() == nil {
			if !hasToken(output, "option 'apply_dovi'") {
				dolbyVisionUnsettled = true
			}
			return output, err
		}
		commandErr := commandCtx.Err()
		if commandErr == nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			commandErr = err
		}
		if commandErr != nil {
			transientErr = errors.Join(transientErr, commandErr)
			if timedOut == "" {
				timedOut = probeCommandKind(args)
			}
		}
		return output, err
	}
	capabilities, verdict := probeInventory(ctx, ffmpegPath, hardwareBackend, hardwareDevice, trackingRunner, checkDeviceAccess)
	transientErr = errors.Join(transientErr, ctx.Err())
	if transientErr != nil {
		if timedOut == "" {
			timedOut = "the probe as a whole"
		}
		return nil, hardwareProbeVerdict{filter: verdict.filter, timedOut: timedOut}, false, transientErr
	}
	return capabilities, verdict, dolbyVisionUnsettled, nil
}

// dolbyVisionSmokeCommand reports whether a probe command smoke-tests RPU
// reshaping, which only the Dolby Vision kind's filter graphs request.
func dolbyVisionSmokeCommand(args []string) bool {
	return slices.ContainsFunc(args, func(arg string) bool { return strings.Contains(arg, "apply_dovi=1") })
}

// probeCacheKey binds reusable capabilities to the resolved FFmpeg binary and
// the driver facts for every configured hardware device.
func probeCacheKey(generation uint64, ffmpegPath, hardwareBackend, hardwareDevice string) string {
	binaryIdentity := strings.TrimSpace(ffmpegPath)
	if _, cacheKey, cacheable := FFmpegBinaryIdentity(binaryIdentity); cacheable {
		binaryIdentity = cacheKey
	}
	backend := strings.ToLower(strings.TrimSpace(hardwareBackend))
	device := strings.TrimSpace(hardwareDevice)
	driverIdentities := make([]string, 0)
	switch backend {
	case BackendQSV, BackendVAAPI, BackendNVENC, BackendVideoToolbox:
		devices := probeDevices(device, backend)
		driverIdentities = make([]string, 0, len(devices))
		for _, configuredDevice := range devices {
			driverIdentities = append(driverIdentities, driverFingerprint(backend, configuredDevice))
		}
	}
	return strings.Join([]string{
		strconv.FormatUint(generation, 10),
		binaryIdentity, backend, device, strings.Join(driverIdentities, ","),
	}, "\x00")
}

// InvalidateProbeCache drops every cached tone-map inventory so the next probe
// re-runs its listings and single-frame conversions.
//
// A non-empty inventory is cached permanently (see probeCacheEntryCurrent),
// which is right for playback and wrong for an operator who just upgraded a
// driver or an FFmpeg build in place: the binary's identity key only changes
// when the file does, and a driver has no key at all. This is the seam an
// operator-triggered re-probe uses to force the matrix to run again.
//
// A probe already in flight is neither canceled nor discarded — canceling
// shared work would fail the unrelated playback request waiting on it — but it
// is superseded: bumping the generation moves every cache and singleflight key,
// so the in-flight probe stores its inventory where nothing will read it and
// the next caller runs a genuinely cold probe rather than joining the old
// flight. Without that, a re-probe racing a background capability fetch would
// republish the very inventory it was asked to discard.
func InvalidateProbeCache() {
	probeCache.Lock()
	defer probeCache.Unlock()
	probeCache.generation++
	probeCache.entries = make(map[string]probeCacheEntry)
	// Every key just moved to a new generation; the old lines are dead.
	probeResultLogged.Clear()
}

// probesInFlight counts tone-map probes this process has claimed the encoder
// for, including ones whose caller has already given up on them.
var probesInFlight atomic.Int64

// ProbesInFlight reports how many tone-map probes this process has claimed the
// encoder for.
//
// The matrix behind one of these is real FFmpeg smoke encodes, and a probe
// outlives its caller by design: the singleflight task runs on a background
// context so a canceled request cannot kill work another request is waiting on.
// A component that released its own claim on the GPU when its call returned —
// the transcode node's capability build does exactly that — can therefore leave
// encodes running with nothing accounting for them. Anything that needs the
// encoder exclusively must add this to whatever else it counts as busy, or it
// will start a second matrix beside the first and publish the collision as a
// capability failure.
//
// It counts claims rather than processes and errs high, for the same reason its
// hardware-probe counterpart does: an overcount costs a retry, an undercount
// costs a false verdict.
func ProbesInFlight() int {
	count := probesInFlight.Load()
	if count < 0 {
		return 0
	}
	return int(count)
}

// probeCacheEntryCurrent reports whether a complete result or unexpired
// incomplete result may be reused.
func probeCacheEntryCurrent(entry probeCacheEntry, now time.Time) bool {
	return entry.expiresAt.IsZero() || now.Before(entry.expiresAt)
}

// ProbeRetryAt reports when Probe will next run for these inputs instead of
// answering from its cache, for a result it keeps only until a retry: an
// incomplete inventory, or a Dolby Vision smoke that failed for a passing
// reason. ok is false for a settled result or none.
func ProbeRetryAt(ffmpegPath, hardwareBackend, hardwareDevice string) (time.Time, bool) {
	probeCache.Lock()
	defer probeCache.Unlock()
	entry, ok := probeCache.entries[probeCacheKey(probeCache.generation, ffmpegPath, hardwareBackend, hardwareDevice)]
	if !ok || entry.expiresAt.IsZero() {
		return time.Time{}, false
	}
	return entry.expiresAt, true
}

// CapabilitiesComplete reports whether discovery found a reusable result for
// every executor class it was asked to inspect: a Probe result Probe keeps
// rather than retries after the negative-cache interval. A software capability does
// not make a missing configured hardware executor permanent: temporary device
// contention must be retried after the negative-cache interval.
//
// The standard kinds count, plus full-range PQ on a filter that converts it:
// its smoke differs from the PQ smoke only in leaving the frame's range alone,
// so it fails when they do. A Dolby Vision smoke that FFmpeg refuses is a
// genuine answer for that build, and executors that cannot apply an RPU never
// run it; counting it would re-probe those devices every negative-cache
// interval for good.
func CapabilitiesComplete(capabilities Capabilities, hardwareBackend string) bool {
	if !capabilityCoversAllSourceKinds(capabilities, ModeSoftware, BackendSoftware) {
		return false
	}
	backend := strings.ToLower(strings.TrimSpace(hardwareBackend))
	switch backend {
	case BackendQSV, BackendVAAPI, BackendNVENC, BackendVideoToolbox:
		return capabilityCoversAllSourceKinds(capabilities, ModeHardware, backend)
	default:
		return true
	}
}

func capabilityCoversAllSourceKinds(capabilities Capabilities, mode Mode, backend string) bool {
	index := slices.IndexFunc(capabilities, func(capability Capability) bool {
		return capability.Mode == mode && capability.Backend == backend
	})
	if index < 0 {
		return false
	}
	return !slices.ContainsFunc(requiredSourceKinds(capabilities[index].Filter), func(kind SourceKind) bool {
		return !slices.Contains(capabilities[index].SourceKinds, kind)
	})
}

// ProbeTotalTimeout budgets one bounded deadline for every listing and smoke
// command the selected backend and device set can execute. The software filter
// is only known after the listing, so both tonemapx (AllSourceKinds) and a
// potential fallback to tonemap (Hable) are counted.
func ProbeTotalTimeout(hardwareBackend, hardwareDevice string) time.Duration {
	softwareCommands := len(AllSourceKinds()) + len(smokeKindsForFilter(SoftwareFilterHable))
	total := time.Duration(2+softwareCommands) * probeCommandTimeout
	backend := strings.ToLower(strings.TrimSpace(hardwareBackend))
	switch backend {
	case BackendQSV, BackendVAAPI, BackendNVENC, BackendVideoToolbox:
		hardwareCommandCount := len(smokeKindBudget(backend)) * len(probeDevices(hardwareDevice, backend))
		total += time.Duration(hardwareCommandCount) * hardwareProbeCommandTimeout(backend)
	}
	return total + probeTimeoutSlack
}

// smokeKindBudget is the most source kinds a backend's smoke matrix can test on
// one device. It doesn't read the host's devices, because a server also prices
// a remote node's probe with it: VAAPI counts the smokes of the OpenCL path it
// runs on Intel, which include Dolby Vision.
func smokeKindBudget(backend string) []SourceKind {
	if backend == BackendVAAPI {
		return smokeKindsForFilter(HardwareFilterOpenCL)
	}
	return smokeKindsForFilter(hardwareFilter(backend, ""))
}

// ProbeEndpointTimeout includes auto-backend discovery and response overhead
// around the full tone-map command matrix. Callers of a remote capability
// endpoint must allow this budget or a cold, valid node will be abandoned while
// its shared probe is still warming the cache.
func ProbeEndpointTimeout(hardwareBackend, hardwareDevice string) time.Duration {
	backend := strings.ToLower(strings.TrimSpace(hardwareBackend))
	if backend == "" || backend == "auto" {
		backend = BackendQSV
	}
	return ProbeTotalTimeout(backend, hardwareDevice) + probeEndpointSlack
}

// ProbeRequestSlack is the transport and response margin a remote caller adds
// on top of a node's endpoint budget. Exported so playback can compose the same
// request budget without duplicating the number.
const ProbeRequestSlack = probeRequestSlack

// MaxProbedDevices is the device count the ceiling on an advertised probe
// budget is derived from.
//
// The matrix grows with the device set, which has no hard limit — an operator
// can list as many render devices as the host has. This is the largest set a
// caller will keep waiting for, chosen well above any real GPU node so that a
// legitimate configuration never meets it and the ceiling only ever bounds a
// worker advertising something absurd.
const MaxProbedDevices = 16

// MaxProbeRequestTimeout is the largest budget a node may advertise and be
// believed, derived from the same formula the node itself uses so the two
// cannot drift apart.
func MaxProbeRequestTimeout() time.Duration {
	devices := make([]string, 0, MaxProbedDevices)
	for i := range MaxProbedDevices {
		devices = append(devices, defaultDRIRenderDevice+strconv.Itoa(i))
	}
	return ProbeRequestTimeout(BackendNVENC, strings.Join(devices, ","))
}

// ProbeRequestTimeout gives a remote caller additional transport and response
// margin beyond the server-side endpoint budget.
func ProbeRequestTimeout(hardwareBackend, hardwareDevice string) time.Duration {
	return ProbeEndpointTimeout(hardwareBackend, hardwareDevice) + probeRequestSlack
}

// ProbeWithRunner inventories executors by checking FFmpeg listings and then
// converting a deterministic HEVC frame for every supported source kind.
func ProbeWithRunner(
	ctx context.Context,
	ffmpegPath, hardwareBackend, hardwareDevice string,
	run CommandRunner,
) Capabilities {
	capabilities, _ := probeInventory(ctx, ffmpegPath, hardwareBackend, hardwareDevice, run, false)
	return capabilities
}

// hardwareProbeVerdict says why a configured hardware executor did or did not
// validate, for the line logProbeResult writes. Playback never reads it.
type hardwareProbeVerdict struct {
	filter string
	// listed is true when the FFmpeg build lists every filter and the encoder
	// the hardware graph needs, so the smoke conversions ran.
	listed bool
	// failure is the first failed smoke conversion's last FFmpeg error line.
	failure string
	// timedOut names the first command that ran out of time when the probe
	// did not finish.
	timedOut string
}

// probeCommandKind names a probe command for the unfinished-probe log line.
func probeCommandKind(args []string) string {
	switch {
	case slices.Contains(args, "-filters") || slices.Contains(args, "-encoders"):
		return "FFmpeg filter and encoder listing"
	case slices.Contains(args, "-init_hw_device") || slices.Contains(args, "-hwaccel"):
		return "hardware test conversion"
	default:
		return "software test conversion"
	}
}

// probeInventory is ProbeWithRunner plus the hardware verdict.
func probeInventory(
	ctx context.Context,
	ffmpegPath, hardwareBackend, hardwareDevice string,
	run CommandRunner,
	checkDeviceAccess bool,
) (Capabilities, hardwareProbeVerdict) {
	if strings.TrimSpace(ffmpegPath) == "" {
		ffmpegPath = "ffmpeg"
	}
	backend := strings.ToLower(strings.TrimSpace(hardwareBackend))
	devices := probeDevicesForHost(hardwareDevice, backend, checkDeviceAccess)
	verdict := hardwareProbeVerdict{filter: hardwareFilterForDevices(backend, devices)}
	filters, filterErr := runBounded(ctx, run, ffmpegPath, ffmpegHideBannerArg, "-filters")
	encoders, encoderErr := runBounded(ctx, run, ffmpegPath, ffmpegHideBannerArg, "-encoders")
	if filterErr != nil || encoderErr != nil {
		verdict.failure = "could not list FFmpeg filters and encoders"
		return Capabilities{}, verdict
	}
	fixturePath, cleanupFixture, fixtureErr := writeDecodeProbeFixture()
	if fixtureErr != nil {
		verdict.failure = "could not write the probe's test frame"
		return Capabilities{}, verdict
	}
	defer cleanupFixture()

	capabilities := make(Capabilities, 0, 2)
	softwareFilter := ""
	if selected, _ := SelectSoftwareFilter(filters); hasToken(filters, "sidedata") {
		softwareFilter = selected
	}
	if softwareFilter != "" && hasToken(encoders, "libx264") {
		kinds, _ := smokeSourceKinds(ctx, run, ffmpegPath, probeCommandTimeout, smokeKindsForFilter(softwareFilter), func(kind SourceKind) []string {
			return softwareSmokeArgs(fixturePath, kind, softwareFilter)
		})
		if softwareFilter == SoftwareFilterBT2390 && !hasHDRSourceKind(kinds) && FilterListingHas(filters, SoftwareFilterHable) {
			hableKinds, _ := smokeSourceKinds(ctx, run, ffmpegPath, probeCommandTimeout, smokeKindsForFilter(SoftwareFilterHable), func(kind SourceKind) []string {
				return softwareSmokeArgs(fixturePath, kind, SoftwareFilterHable)
			})
			if hasHDRSourceKind(hableKinds) {
				softwareFilter = SoftwareFilterHable
				kinds = hableKinds
			}
		}
		if len(kinds) > 0 {
			capabilities = append(capabilities, Capability{Mode: ModeSoftware, Backend: BackendSoftware, Filter: softwareFilter, SourceKinds: kinds})
		}
	}

	filter := verdict.filter
	if hardwareProbeAvailable(backend, filter, filters, encoders) {
		verdict.listed = true
		kinds, failure := hardwareSmokeSourceKinds(ctx, run, ffmpegPath, fixturePath, backend, filter, devices)
		verdict.failure = failure
		if len(kinds) > 0 {
			capabilities = append(capabilities, Capability{Mode: ModeHardware, Backend: backend, Filter: filter, SourceKinds: kinds})
		}
	}
	return capabilities, verdict
}

func hasHDRSourceKind(kinds []SourceKind) bool {
	for _, kind := range kinds {
		if !IsSDRSource(kind) {
			return true
		}
	}
	return false
}

// hardwareSmokeSourceKinds returns only source kinds converted successfully on
// every configured device accessible to this process so the advertised union
// is safe for later selection, and the first failed conversion's error line.
func hardwareSmokeSourceKinds(ctx context.Context, run CommandRunner, ffmpegPath, fixturePath, backend, filter string, devices []string) ([]SourceKind, string) {
	if len(devices) == 0 {
		return nil, "configured hardware device is not accessible on this node"
	}
	firstFailure := ""
	validated := smokeKindsForFilter(filter)
	for _, device := range devices {
		if filter == HardwareFilterVAAPI && drmVendorUnreadable(device) {
			if _, warned := unreadableVendorWarned.LoadOrStore(device, true); !warned {
				slog.WarnContext(ctx, "could not read the VAAPI device's GPU vendor, so HDR is tone mapped with tonemap_vaapi, which gives wrong colors on Intel GPUs",
					"component", "tonemap", "device", device)
			}
		}
		supported, failure := smokeSourceKinds(ctx, run, ffmpegPath, hardwareProbeCommandTimeout(backend), validated, func(kind SourceKind) []string {
			return hardwareSmokeArgs(fixturePath, backend, filter, device, kind)
		})
		if firstFailure == "" {
			firstFailure = failure
		}
		validated = intersectSourceKinds(validated, supported)
		if len(validated) == 0 {
			break
		}
	}
	return validated, firstFailure
}

// hardwareProbeCommandTimeout allows CUDA and NVENC to finish cold driver
// initialization without widening the command deadline for other backends.
func hardwareProbeCommandTimeout(backend string) time.Duration {
	if strings.EqualFold(strings.TrimSpace(backend), BackendNVENC) {
		return nvencProbeCommandTimeout
	}
	return probeCommandTimeout
}

// probeDevices parses the configured device list and supplies the backend's
// deterministic default when the setting is empty.
func probeDevices(value, backend string) []string {
	parts := strings.Split(value, ",")
	devices := make([]string, 0, len(parts))
	for _, part := range parts {
		if device := strings.TrimSpace(part); device != "" {
			devices = append(devices, device)
		}
	}
	if len(devices) == 0 {
		if backend == BackendNVENC {
			return []string{"0"}
		}
		if backend == BackendVideoToolbox {
			return []string{""}
		}
		return []string{defaultDRIRenderDevice}
	}
	if len(devices) > MaxProbedDevices {
		// Past the cap the budget every caller allows stops covering the matrix,
		// so probing further would guarantee the request is canceled rather
		// than finished. Truncating is the honest failure: the devices that are
		// probed get real verdicts, and the omission is logged rather than
		// silently folded into a shorter answer.
		noteProbeDevicesTruncated(len(devices))
		devices = devices[:MaxProbedDevices]
	}
	return devices
}

// probeDevicesTruncatedLogged latches the truncation warning to one line per
// process: a device list is a standing configuration, not an event.
var probeDevicesTruncatedLogged sync.Once

func noteProbeDevicesTruncated(configured int) {
	probeDevicesTruncatedLogged.Do(func() {
		slog.Warn("tone-map probe covers only the first configured devices; the rest are not verified",
			"component", "tonemap", "configured", configured, "probed", MaxProbedDevices)
	})
}

// intersectSourceKinds preserves the left-hand ordering while retaining source
// kinds supported by both sets.
func intersectSourceKinds(left, right []SourceKind) []SourceKind {
	result := make([]SourceKind, 0, len(left))
	for _, kind := range left {
		for _, candidate := range right {
			if candidate == kind {
				result = append(result, kind)
				break
			}
		}
	}
	return result
}

// hardwareFilter returns the FFmpeg tone-map filter a backend uses on the
// configured devices.
func hardwareFilter(backend, hardwareDevice string) string {
	return hardwareFilterForDevices(backend, probeDevices(hardwareDevice, backend))
}

func hardwareFilterForDevices(backend string, devices []string) string {
	switch backend {
	case BackendQSV:
		return HardwareFilterOpenCL
	case BackendNVENC:
		return HardwareFilterCUDA
	case BackendVideoToolbox:
		return HardwareFilterVideoToolbox
	case BackendVAAPI:
		return vaapiFilterForDevices(devices)
	default:
		return HardwareFilterVAAPI
	}
}

// runCommand executes a probe command and retains stderr alongside stdout for
// capability detection and bounded diagnostics.
func runCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	return fspath.CommandContext(ctx, name, args...).CombinedOutput()
}

// runBounded applies the per-command probe deadline within the caller's total
// deadline.
func runBounded(ctx context.Context, run CommandRunner, name string, args ...string) ([]byte, error) {
	return runBoundedWithTimeout(ctx, probeCommandTimeout, run, name, args...)
}

// runBoundedWithTimeout executes one probe command under the supplied backend-
// specific deadline while retaining the caller's total probe deadline.
func runBoundedWithTimeout(ctx context.Context, timeout time.Duration, run CommandRunner, name string, args ...string) ([]byte, error) {
	commandCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return run(commandCtx, name, args...)
}

// hasToken performs the case-insensitive listing checks used during probing.
func hasToken(output []byte, token string) bool {
	return bytes.Contains(bytes.ToLower(output), []byte(strings.ToLower(token)))
}

// hardwareProbeAvailable performs the cheap listing gate before device smoke
// tests are attempted for a configured backend and its tone-map filter.
func hardwareProbeAvailable(backend, filter string, filters, encoders []byte) bool {
	switch backend {
	case BackendQSV:
		return intelOpenCLFiltersListed(filters) && hasToken(encoders, "h264_qsv")
	case BackendVAAPI:
		if filter == HardwareFilterOpenCL {
			return intelOpenCLFiltersListed(filters) && hasToken(encoders, "h264_vaapi")
		}
		return hasToken(filters, HardwareFilterVAAPI) && hasToken(filters, "scale_vaapi") && hasToken(encoders, "h264_vaapi")
	case BackendNVENC:
		return hasToken(filters, HardwareFilterCUDA) && hasToken(filters, "scale_cuda") && hasToken(encoders, "h264_nvenc")
	case BackendVideoToolbox:
		return hasToken(filters, HardwareFilterVideoToolbox) && hasToken(filters, "hwdownload") && hasToken(filters, "sidedata") && hasToken(encoders, "h264_videotoolbox")
	default:
		return false
	}
}

// intelOpenCLFiltersListed reports whether a -filters listing has every filter
// IntelFilter and the HDR bitmap subtitle graph use. Bitmap subtitle burn-in on
// HDR sources composites and scales on OpenCL, so a build without those
// filters falls back to software tone mapping instead of failing at transcode
// start.
func intelOpenCLFiltersListed(filters []byte) bool {
	return hasToken(filters, HardwareFilterOpenCL) && hasToken(filters, "hwmap") && hasToken(filters, "scale_vaapi") &&
		hasToken(filters, "overlay_opencl") && hasToken(filters, "scale_opencl")
}

// smokeKindsForFilter lists the source kinds worth smoke testing on an
// executor. The full-range PQ and Dolby Vision kinds are tried only where the
// filter can convert them; elsewhere the conversion would run and still be
// wrong.
//
// The embedded fixture carries no RPU, so a Dolby Vision smoke proves the
// filter accepts apply_dovi and the graph runs on the device, not the reshaping
// itself.
func smokeKindsForFilter(filter string) []SourceKind {
	kinds := requiredSourceKinds(filter)
	if FilterAppliesDolbyVision(filter) {
		kinds = append(kinds, SourceDolbyVision)
	}
	return kinds
}

// requiredSourceKinds lists the kinds a complete inventory for filter must
// contain; see CapabilitiesComplete.
func requiredSourceKinds(filter string) []SourceKind {
	kinds := StandardSourceKinds()
	if FilterConvertsFullRange(filter) {
		kinds = append(kinds, SourcePQFullRange)
	}
	return kinds
}

// smokeSourceKinds runs one bounded conversion per source kind and returns only
// the kinds whose command completed successfully, and the first failure's
// error line.
func smokeSourceKinds(
	ctx context.Context,
	run CommandRunner,
	ffmpegPath string,
	commandTimeout time.Duration,
	candidates []SourceKind,
	argsFor func(SourceKind) []string,
) ([]SourceKind, string) {
	kinds := make([]SourceKind, 0, len(candidates))
	firstFailure := ""
	for _, kind := range candidates {
		output, err := runBoundedWithTimeout(ctx, commandTimeout, run, ffmpegPath, argsFor(kind)...)
		if err == nil {
			kinds = append(kinds, kind)
		} else if firstFailure == "" {
			firstFailure = smokeFailureLine(output, err)
		}
	}
	return kinds, firstFailure
}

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
func logProbeResult(ctx context.Context, cacheKey, ffmpegPath, hardwareBackend, hardwareDevice string, capabilities Capabilities, verdict hardwareProbeVerdict) {
	backend := strings.ToLower(strings.TrimSpace(hardwareBackend))
	device := strings.TrimSpace(hardwareDevice)
	attrs := []any{"component", "tonemap", "ffmpeg", ffmpegPath}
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

// logProbeUnfinished records a probe that ran out of time. Nothing is cached
// then, so the next request that needs tone mapping probes again; the line is
// logged once per distinct failure for the same reason logProbeResult is.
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
	slog.WarnContext(ctx, "tone-map probe did not finish in time, so it runs again on the next request that needs tone mapping",
		"component", "tonemap", "ffmpeg", ffmpegPath, "hardware_backend", backend, "hardware_device", device,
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

// softwareSmokeArgs builds a single-frame software conversion command for the
// embedded decoder fixture and selected filter.
func softwareSmokeArgs(fixturePath string, kind SourceKind, filterName string) []string {
	return []string{
		ffmpegHideBannerArg, ffmpegLogLevelArg, ffmpegErrorLogLevel,
		"-f", codecHEVC, "-i", fixturePath,
		"-vf", SoftwareFilter(kind, filterName),
		"-frames:v", "1", "-c:v", "libx264", "-f", "null", "-",
	}
}

// hardwareSmokeArgs builds a single-frame decode, conversion, and encode
// command for one hardware backend, device, and source kind.
func hardwareSmokeArgs(fixturePath, backend, filter, hardwareDevice string, kind SourceKind) []string {
	device := firstDevice(hardwareDevice)
	if device == "" && backend != BackendNVENC && backend != BackendVideoToolbox {
		device = defaultDRIRenderDevice
	}
	base := []string{ffmpegHideBannerArg, ffmpegLogLevelArg, ffmpegErrorLogLevel}
	switch backend {
	case BackendQSV:
		base = append(base, QSVInitDeviceArgs(device)...)
		base = append(base,
			"-init_hw_device", "opencl=ocl@va",
			"-filter_hw_device", "va",
			"-hwaccel", BackendVAAPI, "-hwaccel_output_format", BackendVAAPI,
		)
	case BackendVAAPI:
		base = append(base, VAAPIInitDeviceArgs("va", device)...)
		base = append(base, VAAPIOpenCLInitArgs("va", filter, kind)...)
		base = append(base, "-filter_hw_device", "va", "-hwaccel", BackendVAAPI, "-hwaccel_output_format", BackendVAAPI)
	case BackendNVENC:
		cudaDevice := device
		if cudaDevice == "" {
			cudaDevice = "0"
		}
		base = append(base, CUDAInitDeviceArgs("cu", cudaDevice)...)
		base = append(base, "-filter_hw_device", "cu", "-hwaccel", "cuda", "-hwaccel_output_format", "cuda")
	case BackendVideoToolbox:
		base = append(base, "-hwaccel", BackendVideoToolbox, "-hwaccel_output_format", "videotoolbox_vld")
	}
	base = append(base,
		"-f", codecHEVC, "-i", fixturePath,
		"-vf", hardwareSmokeFilter(backend, filter, kind, decodeProbeFixtureBitDepth),
		"-frames:v", "1", "-c:v", hardwareEncoder(backend), "-f", "null", "-",
	)
	return base
}

// hardwareSmokeFilter builds the backend-specific graph used to validate both
// HDR and already-SDR Dolby Vision base layers.
func hardwareSmokeFilter(backend, filter string, kind SourceKind, sourceVideoBitDepth int) string {
	if backend == BackendVideoToolbox {
		return SourceParameters(kind) + "," + VideoToolboxFilter("iw", "ih") + "," + VideoToolboxDownloadFilter(sourceVideoBitDepth) + "," + HDRMetadataRemovalFilter()
	}
	if backend == BackendNVENC {
		if IsSDRSource(kind) {
			return "hwdownload,format=" + NVENCSoftwareFallbackPixelFormat(sourceVideoBitDepth) + "," + SoftwareFilter(kind, "") + ",format=nv12,hwupload_cuda"
		}
		return SourceParameters(kind) + "," + CUDAFilter(kind) + "," + HDRMetadataRemovalFilter()
	}
	switch {
	case backend == BackendQSV:
		return IntelFilter(kind, 0) + "," + QSVInteropFilter() + "," + HDRMetadataRemovalFilter()
	case filter == HardwareFilterOpenCL:
		return IntelFilter(kind, 0) + "," + HDRMetadataRemovalFilter()
	default:
		return VAAPIFilter(kind) + "," + HDRMetadataRemovalFilter()
	}
}

// writeDecodeProbeFixture materializes the embedded HEVC frame and returns an
// idempotent cleanup function for the caller.
func writeDecodeProbeFixture() (string, func(), error) {
	data, err := base64.StdEncoding.DecodeString(decodeProbeFixtureBase64)
	if err != nil {
		return "", func() {}, err
	}
	file, err := os.CreateTemp("", "silo-tonemap-probe-*.hevc")
	if err != nil {
		return "", func() {}, err
	}
	path := file.Name()
	cleanup := func() { _ = os.Remove(path) }
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		cleanup()
		return "", func() {}, err
	}
	if err := file.Close(); err != nil {
		cleanup()
		return "", func() {}, err
	}
	return path, cleanup, nil
}

// hardwareEncoder returns the H.264 encoder paired with a probed backend.
func hardwareEncoder(backend string) string {
	switch backend {
	case BackendQSV:
		return "h264_qsv"
	case BackendVAAPI:
		return "h264_vaapi"
	case BackendVideoToolbox:
		return "h264_videotoolbox"
	default:
		return "h264_nvenc"
	}
}

// firstDevice extracts the first configured device for a single FFmpeg command.
func firstDevice(value string) string {
	if i := strings.IndexByte(value, ','); i >= 0 {
		value = value[:i]
	}
	return strings.TrimSpace(value)
}
