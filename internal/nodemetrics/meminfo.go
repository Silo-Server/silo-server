package nodemetrics

import (
	"bufio"
	"errors"
	"fmt"
	"math"
	"os"
	"path"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
)

const bytesPerKB = int64(1024)

// cgroupInactiveFileKeyV2 is the cgroup v2 memory.stat key for reclaimable
// page cache. cgroup v1's memory.stat spells the same figure
// "total_inactive_file".
const (
	cgroupInactiveFileKeyV2 = "inactive_file"
	// cgroupInactiveFileKeyV1 is the same quantity under cgroup v1, which
	// prefixes its memory.stat totals.
	cgroupInactiveFileKeyV1 = "total_inactive_file"
)

// CgroupMemoryLimitPaths returns the memory-limit files to consult, cgroup v2
// first. A container that has a limit publishes it in exactly one of these; a
// host has neither.
//
// It returns a fresh slice per call so a caller iterating it cannot reorder the
// preference for everyone else.
func CgroupMemoryLimitPaths() []string {
	paths := make([]string, 0, len(cgroupMemoryUsagePaths))
	for _, level := range cgroupMemoryUsagePaths {
		paths = append(paths, level.limit)
	}
	return paths
}

// cgroupUsagePath pairs one cgroup level's limit with the current-usage file,
// the stat file, and the key that names its page cache.
//
// All four move together because a limit and the usage measured against it have
// to describe the same cgroup. When the binding limit comes from an ancestor —
// a pod cgroup shared with sidecars, a systemd slice shared with other services
// — the memory that fills it is everything charged to that ancestor, not just
// this process's leaf. Pairing the parent's capacity with the leaf's working
// set shows headroom that does not exist, right up until the parent OOMs.
type cgroupUsagePath struct {
	limit        string
	usage        string
	stat         string
	inactiveFile string
}

// cgroupMemoryUsagePaths lists where to read current memory charge, v2 first.
//
// Usage counts reclaimable page cache, so reporting it raw would show a node
// that merely read a large file as nearly out of memory; subtracting inactive
// file pages yields the working set, which is the number that actually predicts
// an OOM kill (and is what `docker stats` reports).
var cgroupMemoryUsagePaths = []cgroupUsagePath{
	{
		limit:        "/sys/fs/cgroup/memory.max",
		usage:        "/sys/fs/cgroup/memory.current",
		stat:         "/sys/fs/cgroup/memory.stat",
		inactiveFile: cgroupInactiveFileKeyV2,
	},
	{
		limit:        "/sys/fs/cgroup/memory/memory.limit_in_bytes",
		usage:        "/sys/fs/cgroup/memory/memory.usage_in_bytes",
		stat:         "/sys/fs/cgroup/memory/memory.stat",
		inactiveFile: cgroupInactiveFileKeyV1,
	},
}

// ReadMeminfoTotalBytes returns MemTotal from a /proc/meminfo-formatted file.
//
// This lives here rather than beside its first caller because two unrelated
// subsystems need the same answer — Postgres auto-tuning sizes shared_buffers
// from it, and node metrics report it — and a host's memory is one fact, not
// two implementations of one fact.
func ReadMeminfoTotalBytes(path string) (int64, error) {
	fields, err := ReadMeminfoBytes(path)
	if err != nil {
		return 0, err
	}
	total, ok := fields["MemTotal"]
	if !ok {
		return 0, errors.New("MemTotal not found")
	}
	return total, nil
}

// ReadMeminfoBytes parses a /proc/meminfo-formatted file into bytes per key.
// Keys are returned without the trailing colon. Lines that do not parse are
// skipped rather than failing the read: meminfo grows new keys across kernel
// versions, and one unfamiliar line must not cost the caller every familiar
// one.
func ReadMeminfoBytes(path string) (map[string]int64, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()

	values := make(map[string]int64)
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		key, value, ok := parseMeminfoLine(scanner.Text())
		if !ok {
			continue
		}
		values[key] = value
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return values, nil
}

// parseMeminfoLine reads one "Key:  <value> kB" line, converting to bytes. The
// unit column is optional (a handful of meminfo entries are bare counts).
func parseMeminfoLine(line string) (string, int64, bool) {
	key, rest, ok := strings.Cut(line, ":")
	if !ok {
		return "", 0, false
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return "", 0, false
	}
	value, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil {
		return "", 0, false
	}
	if len(fields) > 1 && strings.EqualFold(fields[1], "kB") {
		value *= bytesPerKB
	}
	return strings.TrimSpace(key), value, true
}

// EffectiveMemoryLimitBytes returns the tightest cgroup memory limit in force
// on this process, or 0 when none is set.
//
// The root-level limit files alone are only right inside a cgroup-namespaced
// container. A systemd unit with MemoryMax=, or a leaf inheriting a tighter
// limit from a slice or pod ancestor, publishes its limit at this process's
// own cgroup or somewhere above it while the root file reads "max" — so this
// walks the process's own cgroup, every ancestor, and the mount root, and
// takes the tightest concrete limit found, mirroring what the sampler reports
// (the kernel OOM-kills against the tightest level).
func EffectiveMemoryLimitBytes() int64 {
	return effectiveMemoryLimitBytes("/proc", cgroupMemoryUsagePaths)
}

func effectiveMemoryLimitBytes(procDir string, layouts []cgroupUsagePath) int64 {
	relative := cgroupRelativePaths(procDir)
	tightest := int64(0)
	for _, level := range withCgroupSelfUsagePaths(relative, layouts) {
		limit, err := ReadCgroupMemoryLimit(level.limit)
		if err != nil || limit <= 0 {
			continue
		}
		if tightest == 0 || limit < tightest {
			tightest = limit
		}
	}
	return tightest
}

// ReadCgroupMemoryLimit reads a cgroup memory-limit file and returns the limit
// in bytes, or an error when the cgroup imposes none.
//
// "No limit" is spelled three different ways depending on kernel and runtime —
// the literal "max", an empty file, or a saturated sentinel close to 2^63 — and
// all three must read as "ask the host instead", never as an enormous budget.
func ReadCgroupMemoryLimit(path string) (int64, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	value := strings.TrimSpace(string(raw))
	if value == "" || value == "max" {
		return 0, fmt.Errorf("no cgroup memory limit")
	}
	mem, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, err
	}
	// Docker may expose a huge sentinel when no concrete memory limit is set.
	if mem <= 0 || mem > 1<<60 {
		return 0, fmt.Errorf("no concrete cgroup memory limit")
	}
	return mem, nil
}

// readCgroupSingleValue reads a file holding one integer.
func readCgroupSingleValue(path string) (int64, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	value, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		return 0, err
	}
	if value < 0 {
		return 0, fmt.Errorf("negative cgroup value")
	}
	return value, nil
}

// readCgroupStatKey reads one key out of a "key value" cgroup stat file.
func readCgroupStatKey(path, key string) (int64, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	for line := range strings.Lines(string(raw)) {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != key {
			continue
		}
		return strconv.ParseInt(fields[1], 10, 64)
	}
	return 0, fmt.Errorf("%s not found in %s", key, path)
}

// CgroupOOMKills returns how many processes in this process's cgroup v2
// subtree the kernel has OOM-killed, or nil when that can't be read (macOS,
// cgroup v1, a host process at the root cgroup).
//
// memory.events counts kills by any OOM killer, whether the limit that ran out
// was this cgroup's, an ancestor's, or the whole machine's. It is read only
// from the process's own cgroup, because an ancestor's counter also counts its
// siblings: a cgroup whose directory exists without memory.events (its parent
// didn't enable the memory controller) has no counter. The mount root is read
// when the process sits at it (a namespaced container) or when its reported
// path doesn't exist under the mount, where the mount is the container's own
// cgroup. The host's root cgroup has no memory.events.
func CgroupOOMKills() *uint64 {
	return cgroupOOMKills("/proc")
}

func cgroupOOMKills(procDir string) *uint64 {
	file := path.Join(cgroupMountRoot, "memory.events")
	if own := cgroupSelfFile(cgroupRelativePaths(procDir), file); own != "" {
		if _, err := os.Stat(path.Dir(own)); err == nil {
			return cgroupCounter(own, "oom_kill")
		}
	}
	return cgroupCounter(file, "oom_kill")
}

// softMemoryLimit is the runtime memory limit SetSoftMemoryLimit set, or 0.
var softMemoryLimit atomic.Int64

// SetSoftMemoryLimit sets the Go runtime's memory limit without lowering what
// ProcessMemoryLimitBytes reports, which sizes work outside the Go heap.
func SetSoftMemoryLimit(limit int64) {
	softMemoryLimit.Store(limit)
	debug.SetMemoryLimit(limit)
}

// ProcessMemoryLimitBytes returns the tightest memory bound the process can
// see, or 0 when none is detectable (macOS dev boxes, bare Linux without
// cgroups). Every source is consulted and the smallest wins, because none
// implies the others: GOMEMLIMIT can be set looser than a cgroup limit, and
// the effective cgroup limit — own cgroup, ancestors, and root, so a systemd
// MemoryMax= or an inherited pod/slice limit binds, not just a namespaced
// container's root files — can sit above or below host memory.
//
// A limit set by SetSoftMemoryLimit is left out: it is Silo's own share of
// the bound this returns, not another bound.
func ProcessMemoryLimitBytes() int64 {
	goLimit := int64(0)
	if limit := debug.SetMemoryLimit(-1); limit < math.MaxInt64 && limit != softMemoryLimit.Load() {
		goLimit = limit
	}
	limits := []int64{goLimit, EffectiveMemoryLimitBytes()}
	for _, path := range meminfoPaths {
		total, _ := ReadMeminfoTotalBytes(path)
		limits = append(limits, total)
	}
	return tightestMemoryLimit(limits...)
}

// meminfoPaths are the files host memory is read from. In Docker inside an LXC
// container /proc/meminfo describes the physical machine, and the compose files
// mount the LXC's own, which lxcfs keeps to its limit, under /host/proc.
var meminfoPaths = []string{"/host/proc/meminfo", "/proc/meminfo"}

// tightestMemoryLimit returns the smallest positive limit, or 0 when none is.
func tightestMemoryLimit(limits ...int64) int64 {
	tightest := int64(0)
	for _, limit := range limits {
		if limit > 0 && (tightest == 0 || limit < tightest) {
			tightest = limit
		}
	}
	return tightest
}
