package tonemap

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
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
	// Keep the same upper bound as a worker's normal capability snapshot.
	// Only a partial Vulkan result can serve starts during a retry.
	vulkanSnapshotTTL = 15 * time.Minute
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

// CommandRunner executes a bounded external command and returns its combined
// output. Tests inject it to model individual FFmpeg capabilities and failures.
type CommandRunner func(context.Context, string, ...string) ([]byte, error)

// retryAt schedules a new probe. Only a Vulkan timeout leaves verified
// routes available to callers during that retry, bounded by serveUntil.
type probeCacheEntry struct {
	// backend and device are the probe's arguments, as normalized for the cache
	// key. tested
	// is the devices it ran on, without those this process couldn't open.
	backend, device string
	tested          []string

	result     ProbeResult
	retryAt    time.Time
	serveUntil time.Time
	refreshing bool
	refreshErr error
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

type probeOptions struct {
	checkDeviceAccess bool
	servePartial      bool
}

// Probe returns the cached, smoke-tested tone-map capabilities for an FFmpeg
// binary and hardware configuration.
func Probe(ctx context.Context, ffmpegPath, hardwareBackend, hardwareDevice string) (ProbeResult, error) {
	return probeCachedWithAccess(ctx, ffmpegPath, hardwareBackend, hardwareDevice, runCommand, time.Now, probeOptions{checkDeviceAccess: true})
}

// ProbeAvailable returns validated routes while a timed out Vulkan
// conversion is being retried. Use Probe to build a fresh worker snapshot.
func ProbeAvailable(ctx context.Context, ffmpegPath, hardwareBackend, hardwareDevice string) (ProbeResult, error) {
	if err := ctx.Err(); err != nil {
		return ProbeResult{}, err
	}
	return probeCachedWithAccess(ctx, ffmpegPath, hardwareBackend, hardwareDevice, runCommand, time.Now, probeOptions{checkDeviceAccess: true, servePartial: true})
}

// probeCachedWithAccess coalesces identical probes without allowing one
// caller's cancellation to abort the shared work needed by other playback
// requests.
func probeCachedWithAccess(
	ctx context.Context,
	ffmpegPath, hardwareBackend, hardwareDevice string,
	run CommandRunner,
	now func() time.Time,
	opts probeOptions,
) (ProbeResult, error) {
	var available *ProbeResult
	var key string
	var probeGen uint64
	for {
		probeGen = probeCacheGeneration()
		key = probeCacheKey(probeGen, ffmpegPath, hardwareBackend, hardwareDevice)
		probeCache.Lock()
		if probeCache.generation != probeGen {
			probeCache.Unlock()
			continue
		}
		cached, ok := probeCache.entries[key]
		at := now()
		// The caller may have canceled while waiting for the lock or reading
		// device identities. Don't serve a route or start a retry on its behalf.
		if opts.servePartial && ctx.Err() != nil {
			probeCache.Unlock()
			return ProbeResult{}, ctx.Err()
		}
		if ok && probeCacheEntryCurrent(cached, at) {
			probeCache.Unlock()
			if !opts.servePartial && cached.refreshErr != nil {
				return ProbeResult{}, cached.refreshErr
			}
			return cached.result.Clone(), nil
		}
		if opts.servePartial && at.Before(cached.serveUntil) {
			available = &cached.result
			if cached.refreshing {
				probeCache.Unlock()
				return available.Clone(), nil
			}
			// Only the first reader needs a background waiter. A worker
			// building a fresh report joins the same flight below.
			cached.refreshing = true
			probeCache.entries[key] = cached
		}
		probeCache.Unlock()
		break
	}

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
			return cached.result.Clone(), cached.refreshErr
		}
		probeCtx, cancel := context.WithTimeout(context.Background(), ProbeTotalTimeout(hardwareBackend, hardwareDevice))
		defer cancel()
		result, verdict, dolbyVisionUnsettled, err := probeWithRunnerOptions(probeCtx, ffmpegPath, hardwareBackend, hardwareDevice, run, opts.checkDeviceAccess, true)
		if err != nil {
			backoffVulkanRetry(key, now(), err)
			logProbeUnfinished(probeCtx, key, ffmpegPath, hardwareBackend, hardwareDevice, verdict, err)
			return nil, err
		}
		if verdict.libplaceboShaderCacheProbed && probeCacheGeneration() == probeGen {
			libplaceboShaderCacheEnabled.Store(verdict.libplaceboShaderCache)
		}
		logProbeResult(probeCtx, key, ffmpegPath, hardwareBackend, hardwareDevice, result, verdict)
		entry := probeCacheEntry{backend: normalizeBackend(hardwareBackend), device: hardwareDevice, tested: verdict.devices, result: result.Clone()}
		completed := now()
		switch {
		case result.VulkanTimedOut():
			entry.retryAt = completed.Add(probeNegativeTTL)
			entry.serveUntil = completed.Add(vulkanSnapshotTTL)
		case !CapabilitiesComplete(result.Capabilities, hardwareBackend):
			entry.retryAt = completed.Add(probeNegativeTTL)
		case dolbyVisionUnsettled:
			entry.retryAt = completed.Add(probeUnsettledDolbyVisionTTL)
		}
		probeCache.Lock()
		probeCache.entries[key] = entry
		probeCache.Unlock()
		return result, nil
	})
	// A detached probe still owns its GPU claim until the flight ends.
	releaseAfterProbe := func() {
		<-resultCh
		probesInFlight.Add(-1)
	}
	if available != nil {
		go releaseAfterProbe()
		return available.Clone(), nil
	}
	select {
	case <-ctx.Done():
		go releaseAfterProbe()
		return ProbeResult{}, ctx.Err()
	case result := <-resultCh:
		probesInFlight.Add(-1)
		if result.Err != nil {
			return ProbeResult{}, result.Err
		}
		inventory, ok := result.Val.(ProbeResult)
		if !ok {
			return ProbeResult{}, errors.New("invalid shared tone-map probe result")
		}
		return inventory.Clone(), nil
	}
}

// A failed retry cannot renew a worker report. Keep its previous working
// routes for playback only, without extending their original expiry.
func backoffVulkanRetry(key string, now time.Time, err error) {
	probeCache.Lock()
	defer probeCache.Unlock()
	cached := probeCache.entries[key]
	if !now.Before(cached.serveUntil) {
		delete(probeCache.entries, key)
		return
	}
	cached.refreshing = false
	cached.refreshErr = err
	cached.retryAt = now.Add(probeNegativeTTL)
	if cached.retryAt.After(cached.serveUntil) {
		cached.retryAt = cached.serveUntil
	}
	probeCache.entries[key] = cached
}

// probeWithRunner keeps validated capabilities when a Vulkan or Dolby Vision
// conversion hits its own deadline. Cancellation or expiry of the whole
// probe discards the result.
func probeWithRunner(
	ctx context.Context,
	ffmpegPath, hardwareBackend, hardwareDevice string,
	run CommandRunner,
	checkDeviceAccess bool,
) (ProbeResult, hardwareProbeVerdict, bool, error) {
	return probeWithRunnerOptions(ctx, ffmpegPath, hardwareBackend, hardwareDevice, run, checkDeviceAccess, false)
}

func probeWithRunnerOptions(
	ctx context.Context,
	ffmpegPath, hardwareBackend, hardwareDevice string,
	run CommandRunner,
	checkDeviceAccess bool,
	cacheLibplaceboHelp bool,
) (ProbeResult, hardwareProbeVerdict, bool, error) {
	commands := &inventoryRunner{run: run, cacheLibplaceboHelp: cacheLibplaceboHelp}
	capabilities, verdict, err := probeInventory(ctx, ffmpegPath, hardwareBackend, hardwareDevice, commands, checkDeviceAccess)
	if err := errors.Join(commands.unfinished, ctx.Err()); err != nil {
		verdict.timedOut = commands.timedOut
		if verdict.timedOut == "" {
			verdict.timedOut = "the probe as a whole"
		}
		return ProbeResult{}, verdict, false, err
	}
	if err != nil {
		return ProbeResult{}, verdict, false, err
	}
	for _, check := range commands.sharedSDR {
		if check.deadline != nil {
			verdict.timedOut = "hardware test conversion"
			return ProbeResult{}, verdict, false, check.deadline
		}
	}
	result := ProbeResult{Capabilities: capabilities}
	if len(commands.vulkanTimeouts) > 0 {
		// With a listed fallback, an opening PQ timeout skips the rest
		// of the Vulkan checks. They need a retry too. A conversion that
		// actually ran and was refused has a definitive answer.
		for _, kind := range smokeKindsForFilter(HardwareFilterLibplacebo) {
			if slices.Contains(commands.vulkanTimeouts, kind) || !slices.Contains(commands.vulkanTried, kind) {
				result.MarkVulkanTimeout(kind)
			}
		}
	}
	return result, verdict, commands.dolbyVisionUnsettled, nil
}

// inventoryRunner records the outcome of one probe. Listing commands have
// no source kind. Only the two AMD filters share SDR checks.
type inventoryRunner struct {
	canGroup                    bool
	cacheLibplaceboHelp         bool
	libplaceboShaderCachePath   string
	run                         CommandRunner
	unfinished                  error
	timedOut                    string
	dolbyVisionUnsettled        bool
	vulkanTried, vulkanTimeouts []SourceKind
	sharedSDR                   []sdrCheck
}

func (r *inventoryRunner) forKind(kind SourceKind) CommandRunner {
	return func(ctx context.Context, name string, args ...string) ([]byte, error) {
		var check *sdrCheck
		if r.sharedSDR != nil && IsSDRSource(kind) {
			check = r.sdrCheck(args)
			if check.passed {
				return nil, ctx.Err()
			}
		}
		output, err := r.run(ctx, name, args...)
		commandErr := ctx.Err()
		if commandErr == nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			commandErr = err
		}
		if check != nil && commandErr == nil && err == nil {
			check.passed = true
			check.deadline = nil
		}
		if slices.Contains(args, vulkanDeviceArg) {
			r.vulkanTried = append(r.vulkanTried, kind)
			if errors.Is(commandErr, context.DeadlineExceeded) {
				r.vulkanTimeouts = append(r.vulkanTimeouts, kind)
				return output, commandErr
			}
		}
		if check != nil && errors.Is(commandErr, context.DeadlineExceeded) {
			check.deadline = commandErr
			return output, commandErr
		}
		if err != nil && kind == SourceDolbyVision {
			if !hasToken(output, "option 'apply_dovi'") && !hasToken(output, "option 'apply_dolbyvision'") {
				r.dolbyVisionUnsettled = true
			}
			return output, err
		}
		if commandErr != nil {
			r.unfinished = errors.Join(r.unfinished, commandErr)
			if r.timedOut == "" {
				r.timedOut = probeCommandKind(args)
			}
		}
		return output, err
	}
}

func normalizeBackend(backend string) string {
	return strings.ToLower(strings.TrimSpace(backend))
}

func probeCacheGeneration() uint64 {
	probeCache.Lock()
	gen := probeCache.generation
	probeCache.Unlock()
	return gen
}

func resolveProbeBinaryIdentity(ffmpegPath string) string {
	binaryIdentity := strings.TrimSpace(ffmpegPath)
	if _, cacheKey, cacheable := FFmpegBinaryIdentity(binaryIdentity); cacheable {
		return cacheKey
	}
	return binaryIdentity
}

// probeCacheKey binds reusable capabilities to the resolved FFmpeg binary and
// the driver facts for every configured hardware device.
func probeCacheKey(generation uint64, ffmpegPath, hardwareBackend, hardwareDevice string) string {
	return probeCacheKeyWithIdentity(generation, resolveProbeBinaryIdentity(ffmpegPath), hardwareBackend, hardwareDevice)
}

func probeCacheKeyWithIdentity(generation uint64, binaryIdentity, hardwareBackend, hardwareDevice string) string {
	backend := normalizeBackend(hardwareBackend)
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
// A settled inventory is cached permanently (see probeCacheEntryCurrent),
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
	probeCache.generation++
	probeCache.entries = make(map[string]probeCacheEntry)
	probeCache.Unlock()
	// Every key just moved to a new generation; the old lines are dead.
	probeResultLogged.Clear()
	resetLibplaceboShaderCacheState()
	invalidateDriverFingerprintCache()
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
	return entry.retryAt.IsZero() || now.Before(entry.retryAt)
}

// ProbeRetryAt reports when Probe will rerun checks for an incomplete
// inventory, a Vulkan timeout or a transient Dolby Vision failure.
// ok is false for a settled result or none.
func ProbeRetryAt(ffmpegPath, hardwareBackend, hardwareDevice string) (time.Time, bool) {
	for {
		gen := probeCacheGeneration()
		key := probeCacheKey(gen, ffmpegPath, hardwareBackend, hardwareDevice)
		probeCache.Lock()
		if probeCache.generation != gen {
			probeCache.Unlock()
			continue
		}
		entry, ok := probeCache.entries[key]
		probeCache.Unlock()
		if !ok || entry.retryAt.IsZero() {
			return time.Time{}, false
		}
		return entry.retryAt, true
	}
}

// ExecutorAppliesRPU reports whether the executor running filter on
// hardwareDevice passed the SourceDolbyVision conversion, so a graph may apply
// an RPU there. It probes only when no cached inventory can say. A failed probe
// means no, because the caller can still convert the base layer. The error is
// ctx's own: the caller must not start work for a request that has ended.
func ExecutorAppliesRPU(ctx context.Context, ffmpegPath string, mode Mode, hardwareBackend, hardwareDevice, filter string) (bool, error) {
	executor := rpuExecutor{ffmpegPath: ffmpegPath, mode: mode, backend: normalizeBackend(hardwareBackend), device: hardwareDevice, filter: filter}
	return executor.appliesRPU(ctx, runCommand, time.Now)
}

type rpuExecutor struct {
	ffmpegPath              string
	mode                    Mode
	backend, device, filter string
}

func (e rpuExecutor) appliesRPU(ctx context.Context, run CommandRunner, now func() time.Time) (bool, error) {
	applies, known := e.cachedRPUVerdict(now())
	if !known {
		// Judge the new result from the cache, with any inventory that finished
		// or was invalidated while this probe ran.
		if _, err := probeCachedWithAccess(ctx, e.ffmpegPath, e.backend, e.device, run, now, probeOptions{checkDeviceAccess: true, servePartial: true}); err == nil {
			applies, _ = e.cachedRPUVerdict(now())
		}
	}
	return applies, ctx.Err()
}

// cachedRPUVerdict reads every inventory ProbeAvailable would still serve that
// tested this executor: a start runs on one device of the probed list, and
// software is tested whatever the backend. All of them have to have passed,
// since a list's inventory doesn't say which device failed. known is false when
// there is none.
func (e rpuExecutor) cachedRPUVerdict(at time.Time) (applies, known bool) {
	devices := probeDevices(e.device, e.backend)
	binaryIdentity := resolveProbeBinaryIdentity(e.ffmpegPath)
	type candidateEntry struct {
		key     string
		backend string
		device  string
		result  ProbeResult
	}
	probeCache.Lock()
	gen := probeCache.generation
	candidates := make([]candidateEntry, 0, len(probeCache.entries))
	for key, entry := range probeCache.entries {
		if !probeCacheEntryCurrent(entry, at) && !at.Before(entry.serveUntil) {
			continue
		}
		if e.mode == ModeHardware && (entry.backend != e.backend || !entry.testedAll(devices)) {
			continue
		}
		candidates = append(candidates, candidateEntry{
			key:     key,
			backend: entry.backend,
			device:  entry.device,
			result:  entry.result,
		})
	}
	probeCache.Unlock()

	for _, candidate := range candidates {
		// The key also holds the generation, the binary and the drivers.
		if candidate.key != probeCacheKeyWithIdentity(gen, binaryIdentity, candidate.backend, candidate.device) {
			continue
		}
		passed, tested := candidate.result.rpuVerdict(e.mode, e.filter)
		if tested && !passed {
			return false, true
		}
		known = known || tested
	}
	return known, known
}

func (entry probeCacheEntry) testedAll(devices []string) bool {
	return !slices.ContainsFunc(devices, func(device string) bool { return !slices.Contains(entry.tested, device) })
}

// CapabilitiesComplete reports whether discovery found a reusable result for
// every executor class it was asked to inspect. A complete fallback can
// still be due for a retry (see ProbeRetryAt). A software capability does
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
// command the selected backend and device set can execute, including partial-
// coverage fallbacks across preferred and legacy filter candidates.
func ProbeTotalTimeout(hardwareBackend, hardwareDevice string) time.Duration {
	total := time.Duration(2+softwareCommandBudget()) * probeCommandTimeout
	backend := strings.ToLower(strings.TrimSpace(hardwareBackend))
	switch backend {
	case BackendQSV, BackendVAAPI, BackendNVENC, BackendVideoToolbox:
		hardwareCommandCount := hardwareCommandBudgetPerDevice(backend) * len(probeDevices(hardwareDevice, backend))
		total += time.Duration(hardwareCommandCount) * hardwareProbeCommandTimeout(backend)
	}
	return total + probeTimeoutSlack
}

// softwareCommandBudget is the maximum number of software smoke commands a
// probe can execute across the ordered software candidates (silo_tonemap,
// tonemapx, tonemap).
func softwareCommandBudget() int {
	return len(smokeKindsForFilter(SoftwareFilterSilo)) +
		len(smokeKindsForFilter(SoftwareFilterBT2390)) +
		len(smokeKindsForFilter(SoftwareFilterHable))
}

// hardwareCommandBudgetPerDevice is the maximum number of hardware smoke
// commands a probe can execute per configured device across a backend's
// preferred and fallback filters. It doesn't read the host's devices, because
// a server also prices a remote node's probe with it.
func hardwareCommandBudgetPerDevice(backend string) int {
	switch backend {
	case BackendNVENC:
		return len(smokeKindsForFilter(HardwareFilterSiloCUDA)) + len(smokeKindsForFilter(HardwareFilterCUDA))
	case BackendQSV, BackendVAAPI:
		return len(smokeKindsForFilter(HardwareFilterSiloOpenCL)) + len(smokeKindsForFilter(HardwareFilterOpenCL))
	case BackendVideoToolbox:
		return len(smokeKindsForFilter(HardwareFilterSiloVideoToolbox)) + len(smokeKindsForFilter(HardwareFilterVideoToolbox))
	default:
		return len(smokeKindsForFilter(hardwareFilter(backend, "")))
	}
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
	result, _, _, _ := probeWithRunner(ctx, ffmpegPath, hardwareBackend, hardwareDevice, run, false)
	return result.Capabilities
}

// hardwareProbeVerdict says why a configured hardware executor did or did not
// validate, for the line logProbeResult writes. Playback never reads it.
type hardwareProbeVerdict struct {
	filter string
	// devices is the configured devices the probe could open and tested.
	devices []string
	// listed is true when the FFmpeg build lists every filter and the encoder
	// the hardware graph needs, so the smoke conversions ran.
	listed bool
	// failure is the first failed smoke conversion's last FFmpeg error line.
	failure string
	// timedOut names the first command that ran out of time when the probe
	// did not finish.
	timedOut string
	// libplaceboShaderCache records whether libplacebo advertised shader_cache.
	libplaceboShaderCacheProbed bool
	libplaceboShaderCache       bool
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
	run *inventoryRunner,
	checkDeviceAccess bool,
) (Capabilities, hardwareProbeVerdict, error) {
	if strings.TrimSpace(ffmpegPath) == "" {
		ffmpegPath = "ffmpeg"
	}
	backend := strings.ToLower(strings.TrimSpace(hardwareBackend))
	devices := probeDevicesForHost(hardwareDevice, backend, checkDeviceAccess)
	verdict := hardwareProbeVerdict{filter: hardwareFilterForDevices(backend, devices), devices: devices}
	filters, filterErr := runBounded(ctx, run.forKind(""), ffmpegPath, ffmpegHideBannerArg, "-filters")
	encoders, encoderErr := runBounded(ctx, run.forKind(""), ffmpegPath, ffmpegHideBannerArg, "-encoders")
	if filterErr != nil || encoderErr != nil {
		return nil, verdict, fmt.Errorf("list FFmpeg filters and encoders: %w", errors.Join(filterErr, encoderErr))
	}
	fixturePath, cleanupFixture, fixtureErr := writeDecodeProbeFixture()
	if fixtureErr != nil {
		return nil, verdict, fmt.Errorf("write tone-map test frame: %w", fixtureErr)
	}
	defer cleanupFixture()

	// Keep multi-device checks independent. Older or reduced builds may
	// lack the graph filters needed to test several conversions at once.
	run.canGroup = len(devices) <= 1 && FilterListingHas(filters, "split") && FilterListingHas(filters, "concat") && FilterListingHas(filters, "setpts")
	capabilities := make(Capabilities, 0, 2)
	if swCap, ok := probeSoftwareCapability(ctx, run, ffmpegPath, fixturePath, filters, encoders); ok {
		capabilities = append(capabilities, swCap)
	}
	var hwCap Capability
	var hwOK bool
	hwCap, verdict, hwOK = probeHardwareCapability(ctx, run, ffmpegPath, fixturePath, backend, devices, filters, encoders, verdict)
	if hwOK {
		capabilities = append(capabilities, hwCap)
	}
	return capabilities, verdict, nil
}

func probeSoftwareCapability(
	ctx context.Context,
	run *inventoryRunner,
	ffmpegPath, fixturePath string,
	filters, encoders []byte,
) (Capability, bool) {
	candidates := softwareFilterCandidates(filters)
	if len(candidates) == 0 || !hasToken(encoders, "libx264") {
		return Capability{}, false
	}
	selectedFilter := ""
	var selectedKinds []SourceKind
	for i, candidate := range candidates {
		smokeKinds := smokeKindsForFilter(candidate)
		if selectedFilter != "" && !betterProbeCandidate(selectedFilter, selectedKinds, candidate, smokeKinds) {
			continue
		}
		hasFallback := i+1 < len(candidates)
		kinds, _ := smokeSourceKinds(ctx, run, ffmpegPath, probeCommandTimeout, smokeKinds, hasFallback, func(kind SourceKind) smokeConversion {
			return softwareSmoke(fixturePath, kind, candidate)
		})
		if betterProbeCandidate(selectedFilter, selectedKinds, candidate, kinds) {
			selectedFilter = candidate
			selectedKinds = kinds
		}
		if len(kinds) == len(smokeKinds) {
			break
		}
	}
	if len(selectedKinds) == 0 {
		return Capability{}, false
	}
	return Capability{Mode: ModeSoftware, Backend: BackendSoftware, Filter: selectedFilter, SourceKinds: selectedKinds}, true
}

func probeHardwareCapability(
	ctx context.Context,
	run *inventoryRunner,
	ffmpegPath, fixturePath, backend string,
	devices []string,
	filters, encoders []byte,
	verdict hardwareProbeVerdict,
) (Capability, hardwareProbeVerdict, bool) {
	var listed []string
	for _, candidate := range hardwareFilterCandidates(backend, devices) {
		if hardwareProbeAvailable(backend, candidate, filters, encoders) {
			listed = append(listed, candidate)
		}
	}
	if len(listed) == 0 {
		return Capability{}, verdict, false
	}
	if slices.Contains(listed, HardwareFilterLibplacebo) {
		verdict.libplaceboShaderCacheProbed = true
		verdict.libplaceboShaderCache = probeLibplaceboShaderCache(ctx, run.run, ffmpegPath, run.cacheLibplaceboHelp)
		if verdict.libplaceboShaderCache {
			run.libplaceboShaderCachePath = LibplaceboShaderCachePath()
		}
	}
	shareSDR := len(listed) == 2 && IsVulkanFilter(listed[0]) && listed[1] == HardwareFilterVAAPI
	if shareSDR {
		run.sharedSDR = make([]sdrCheck, 0, 2*len(devices))
	}
	verdict.listed = true
	selectedFilter := ""
	var selectedKinds []SourceKind
	selectedFailure := ""
	for i, candidate := range listed {
		smokeKinds := smokeKindsForFilter(candidate)
		if selectedFilter != "" && !betterProbeCandidate(selectedFilter, selectedKinds, candidate, smokeKinds) {
			continue
		}
		hasFallback := i+1 < len(listed)
		kinds, failure := hardwareSmokeSourceKinds(ctx, run, ffmpegPath, fixturePath, backend, candidate, devices, hasFallback)
		// The fallback reuses passing SDR checks. Credit libplacebo
		// with any SDR kinds the fallback finished validating too.
		if shareSDR && candidate == HardwareFilterVAAPI {
			selectedKinds = withValidatedSDR(selectedKinds, kinds)
		}
		if betterProbeCandidate(selectedFilter, selectedKinds, candidate, kinds) {
			selectedFilter = candidate
			selectedKinds = kinds
			selectedFailure = failure
		}
		if len(kinds) == len(smokeKinds) {
			break
		}
	}
	verdict.filter = selectedFilter
	verdict.failure = selectedFailure
	if len(selectedKinds) == 0 {
		return Capability{}, verdict, false
	}
	return Capability{Mode: ModeHardware, Backend: backend, Filter: selectedFilter, SourceKinds: selectedKinds}, verdict, true
}

// The arguments identify both the device and the graph. Only a successful
// repeat of the identical command can settle an earlier SDR deadline.
type sdrCheck struct {
	args     []string
	passed   bool
	deadline error
}

func (r *inventoryRunner) sdrCheck(args []string) *sdrCheck {
	for i := range r.sharedSDR {
		if slices.Equal(r.sharedSDR[i].args, args) {
			return &r.sharedSDR[i]
		}
	}
	r.sharedSDR = append(r.sharedSDR, sdrCheck{args: args})
	return &r.sharedSDR[len(r.sharedSDR)-1]
}

func withValidatedSDR(kinds, other []SourceKind) []SourceKind {
	for _, kind := range other {
		if IsSDRSource(kind) && !slices.Contains(kinds, kind) {
			kinds = append(kinds, kind)
		}
	}
	return kinds
}

// softwareFilterCandidates returns the listed software tone-map filters in
// preference order: silo_tonemap > tonemapx > tonemap.
func softwareFilterCandidates(filters []byte) []string {
	if !FilterListingHas(filters, "sidedata") {
		return nil
	}
	var candidates []string
	if FilterListingHas(filters, SoftwareFilterSilo) {
		candidates = append(candidates, SoftwareFilterSilo)
	}
	if FilterListingHas(filters, "zscale") {
		if FilterListingHas(filters, SoftwareFilterBT2390) {
			candidates = append(candidates, SoftwareFilterBT2390)
		}
		if FilterListingHas(filters, SoftwareFilterHable) {
			candidates = append(candidates, SoftwareFilterHable)
		}
	}
	return candidates
}

// hardwareFilterCandidates returns the hardware tone-map filters a backend can
// run on devices, in preference order (Silo FFmpeg filter first, then Jellyfin /
// stock FFmpeg fallback).
func hardwareFilterCandidates(backend string, devices []string) []string {
	switch backend {
	case BackendQSV:
		return []string{HardwareFilterSiloOpenCL, HardwareFilterOpenCL}
	case BackendNVENC:
		return []string{HardwareFilterSiloCUDA, HardwareFilterCUDA}
	case BackendVideoToolbox:
		return []string{HardwareFilterSiloVideoToolbox, HardwareFilterVideoToolbox}
	case BackendVAAPI:
		return vaapiFilterCandidates(devices)
	default:
		return nil
	}
}

// betterProbeCandidate reports whether candidate's passing kinds beat the best
// filter found so far. Candidates are ranked by standard HDR coverage first
// (so software-fallback SDR smokes on legacy NVENC can never displace working
// hardware HDR), then total standard-kind coverage, then Dolby Vision support,
// then total source-kind count, then completeness against their own required
// source kinds; ties keep the earlier (preferred) filter.
func betterProbeCandidate(bestFilter string, bestKinds []SourceKind, candFilter string, candKinds []SourceKind) bool {
	if bestFilter == "" {
		return true
	}
	if candHDR, bestHDR := countStandardHDRSourceKinds(candKinds), countStandardHDRSourceKinds(bestKinds); candHDR != bestHDR {
		return candHDR > bestHDR
	}
	if candStd, bestStd := countStandardSourceKinds(candKinds), countStandardSourceKinds(bestKinds); candStd != bestStd {
		return candStd > bestStd
	}
	if candDV, bestDV := slices.Contains(candKinds, SourceDolbyVision), slices.Contains(bestKinds, SourceDolbyVision); candDV != bestDV {
		return candDV
	}
	if len(candKinds) != len(bestKinds) {
		return len(candKinds) > len(bestKinds)
	}
	candComplete := coversAllRequiredKinds(candFilter, candKinds)
	bestComplete := coversAllRequiredKinds(bestFilter, bestKinds)
	return candComplete && !bestComplete
}

func countStandardHDRSourceKinds(kinds []SourceKind) int {
	count := 0
	for _, standard := range StandardSourceKinds() {
		if !IsSDRSource(standard) && slices.Contains(kinds, standard) {
			count++
		}
	}
	return count
}

func countStandardSourceKinds(kinds []SourceKind) int {
	count := 0
	for _, standard := range StandardSourceKinds() {
		if slices.Contains(kinds, standard) {
			count++
		}
	}
	return count
}

func coversAllRequiredKinds(filter string, kinds []SourceKind) bool {
	return !slices.ContainsFunc(requiredSourceKinds(filter), func(kind SourceKind) bool {
		return !slices.Contains(kinds, kind)
	})
}

func warnIfDRMVendorUnreadable(ctx context.Context, filter, device string) {
	if filter == HardwareFilterVAAPI && drmVendorUnreadable(device) {
		if _, warned := unreadableVendorWarned.LoadOrStore(device, true); !warned {
			slog.WarnContext(ctx, "could not read the VAAPI device's GPU vendor, so HDR is tone mapped with tonemap_vaapi, which gives wrong colors on Intel GPUs",
				"component", "tonemap", "device", device)
		}
	}
}

// hardwareSmokeSourceKinds returns only source kinds converted successfully on
// every configured device accessible to this process so the advertised union
// is safe for later selection, and the first failed conversion's error line.
func hardwareSmokeSourceKinds(ctx context.Context, run *inventoryRunner, ffmpegPath, fixturePath, backend, filter string, devices []string, shortCircuitOnFirstFailure bool) ([]SourceKind, string) {
	if len(devices) == 0 {
		return nil, "configured hardware device is not accessible on this node"
	}
	validated := smokeKindsForFilter(filter)
	if shortCircuitOnFirstFailure && len(devices) > 1 && len(validated) > 0 {
		// Test the opening SourcePQ kind across every device first so a mixed
		// multi-GPU node short-circuits to the fallback in at most len(devices)
		// commands instead of smoking the whole matrix on earlier devices first.
		opening := validated[0]
		for _, device := range devices {
			warnIfDRMVendorUnreadable(ctx, filter, device)
			args := hardwareSmokeArgsWithCache(fixturePath, backend, filter, device, opening, run.libplaceboShaderCachePath)
			output, err := runBoundedWithTimeout(ctx, hardwareProbeCommandTimeout(backend), run.forKind(opening), ffmpegPath, args...)
			if err != nil {
				return nil, smokeFailureLine(output, err)
			}
		}
		remaining, firstFailure := hardwareSmokeAcrossDevices(ctx, run, ffmpegPath, fixturePath, backend, filter, devices, validated[1:], false)
		return append([]SourceKind{opening}, remaining...), firstFailure
	}
	return hardwareSmokeAcrossDevices(ctx, run, ffmpegPath, fixturePath, backend, filter, devices, validated, shortCircuitOnFirstFailure)
}

func hardwareSmokeAcrossDevices(ctx context.Context, run *inventoryRunner, ffmpegPath, fixturePath, backend, filter string, devices []string, validated []SourceKind, shortCircuitOnFirstFailure bool) ([]SourceKind, string) {
	firstFailure := ""
	for _, device := range devices {
		warnIfDRMVendorUnreadable(ctx, filter, device)
		supported, failure := smokeSourceKinds(ctx, run, ffmpegPath, hardwareProbeCommandTimeout(backend), validated, shortCircuitOnFirstFailure, func(kind SourceKind) smokeConversion {
			return hardwareSmokeWithCache(fixturePath, backend, filter, device, kind, run.libplaceboShaderCachePath)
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
// Filter checks use FilterListingHas so a filter name like "silo_tonemap_cuda"
// cannot match "tonemap_cuda" by substring.
func hardwareProbeAvailable(backend, filter string, filters, encoders []byte) bool {
	switch backend {
	case BackendQSV:
		return intelOpenCLFiltersListed(filter, filters) && hasToken(encoders, "h264_qsv")
	case BackendVAAPI:
		if IsOpenCLFilter(filter) {
			return intelOpenCLFiltersListed(filter, filters) && hasToken(encoders, "h264_vaapi")
		}
		if IsVulkanFilter(filter) {
			return FilterListingHas(filters, filter) && FilterListingHas(filters, "hwmap") && FilterListingHas(filters, "hwupload") &&
				FilterListingHas(filters, "hwdownload") && FilterListingHas(filters, "scale_vaapi") && hasToken(encoders, "h264_vaapi")
		}
		return FilterListingHas(filters, HardwareFilterVAAPI) && FilterListingHas(filters, "scale_vaapi") && hasToken(encoders, "h264_vaapi")
	case BackendNVENC:
		return IsCUDAFilter(filter) && FilterListingHas(filters, filter) && FilterListingHas(filters, "scale_cuda") && hasToken(encoders, "h264_nvenc")
	case BackendVideoToolbox:
		return IsVideoToolboxFilter(filter) && FilterListingHas(filters, filter) && FilterListingHas(filters, "hwdownload") && FilterListingHas(filters, "sidedata") && hasToken(encoders, "h264_videotoolbox")
	default:
		return false
	}
}

// intelOpenCLFiltersListed reports whether a -filters listing has every filter
// IntelFilter and the HDR bitmap subtitle graph use. Bitmap subtitle burn-in on
// HDR sources composites and scales on OpenCL, so a build without those
// filters falls back to software tone mapping instead of failing at transcode
// start.
func intelOpenCLFiltersListed(filter string, filters []byte) bool {
	return IsOpenCLFilter(filter) && FilterListingHas(filters, filter) && FilterListingHas(filters, "hwmap") && FilterListingHas(filters, "scale_vaapi") &&
		FilterListingHas(filters, "overlay_opencl") && FilterListingHas(filters, "scale_opencl")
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

// smokeSourceKinds checks each source kind and returns only
// the kinds whose command completed successfully, and the first failure's
// error line. When shortCircuitOnFirstFailure is set (a preferred filter that
// has a listed fallback), failing the opening SourcePQ smoke stops immediately
// so fallback probing does not multiply the command budget.
func smokeSourceKinds(
	ctx context.Context,
	run *inventoryRunner,
	ffmpegPath string,
	commandTimeout time.Duration,
	candidates []SourceKind,
	shortCircuitOnFirstFailure bool,
	conversion func(SourceKind) smokeConversion,
) ([]SourceKind, string) {
	kinds := make([]SourceKind, 0, len(candidates))
	firstFailure := ""
	var verified []SourceKind
	// Spend only what is left of the opening check's deadline on the group.
	// An incomplete result leaves the rest of the individual checks intact.
	deadline := time.Now().Add(commandTimeout)
	for i, kind := range candidates {
		if slices.Contains(verified, kind) {
			kinds = append(kinds, kind)
			continue
		}
		current := conversion(kind)
		output, err := runBoundedWithTimeout(ctx, commandTimeout, run.forKind(kind), ffmpegPath, current.args()...)
		if err == nil {
			kinds = append(kinds, kind)
			if i == 0 && run.canGroup && current.groupable && len(candidates) > 2 {
				groupCtx, cancel := context.WithDeadline(ctx, deadline)
				verified = smokeTogether(groupCtx, run.run, ffmpegPath, current, candidates[1:], conversion)
				cancel()
			}
		} else {
			if firstFailure == "" {
				firstFailure = smokeFailureLine(output, err)
			}
			if shortCircuitOnFirstFailure && i == 0 {
				return nil, firstFailure
			}
		}
	}
	return kinds, firstFailure
}
