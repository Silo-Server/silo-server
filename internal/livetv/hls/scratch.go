package hls

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/privatedir"
)

// ScratchDirEnv overrides where live segments are written.
const ScratchDirEnv = playback.LiveScratchEnv

// rootMarker is the file that makes a directory a scratch root. A directory
// without it is used only while empty: the scratch deletes whole trees in
// it, and a mistyped SILO_LIVETV_SCRATCH_DIR must not point that at
// someone's files.
const rootMarker = ".silo-livetv-scratch"

// Each server process writes under an instance directory of its own,
// <root>/i-<id>/, holding instanceLock locked for as long as the process
// lives. Another process sharing the root (a second server on the same
// volume, the next container of a rolling restart) wipes an instance only
// when it can take that lock: when the process that made it is gone.
const (
	instancePrefix = "i-"
	instanceLock   = ".lock"
	// makingPrefix names an instance directory while it is being made; a
	// wipe removes one only once makingGrace has passed and its lock is free.
	makingPrefix = ".making-"
	makingGrace  = time.Minute
)

// minFreeBytes is the free disk space the sweeper keeps under the scratch
// root, whatever the budget says: below it, the scratch counts as over
// budget by the difference.
const minFreeBytes = 256 << 20

// budgetTimeout bounds a read of the budget.
const budgetTimeout = 2 * time.Second

// freeSpace is freeBytes; tests replace it.
var freeSpace = freeBytes

// relaxBelow is the share of the budget under which a window the sweeper cut
// is given back.
const relaxBelow = 0.75

// DefaultScratchRoot places live segments on the configured transcode volume.
func DefaultScratchRoot(transcodeDir string) string { return playback.LiveScratchRoot(transcodeDir) }

// idPattern is what an ingest or rendition id must look like to become a
// directory name: one path element, no dot, no separator.
var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

func checkID(kind, id string) error {
	if !idPattern.MatchString(id) {
		return fmt.Errorf("%w: %s id is not a plain name", livetv.ErrInvalid, kind)
	}
	return nil
}

// errScratchUnverified is a scratch whose root has not been verified as the
// server's: it creates and deletes nothing.
var errScratchUnverified = errors.New("live segment scratch root is not verified")

// errScratchClosed is a scratch used after Close: it makes no new instance.
var errScratchClosed = errors.New("live segment scratch is closed")

// tenant is a running rendition as the scratch sees it: something that can
// give space back by serving a shorter window, or end.
type tenant interface {
	renditionID() string
	startedAt() time.Time
	// shed takes the oldest segments of the window, keeping the live edge,
	// out of what is served until at least want bytes are on their way out,
	// and returns those bytes. The files go after a grace, so a playlist
	// served a moment ago stays good.
	shed(want int64) (freed int64)
	// relax gives back a window the sweeper cut.
	relax()
	// leaving is the bytes shed or pruned and not yet deleted.
	leaving() int64
	// hurry deletes what is leaving now, its grace or not.
	hurry()
	// dirBytes is what the rendition's directory holds on disk, finished
	// segments not yet indexed and the one being written included.
	dirBytes() int64
	// evict ends the tenant with err, removing what it wrote.
	evict(err error)
}

// Scratch is the directory tree live segments are written to:
// <root>/i-<instance>/<ingest id>/<rendition id>/<epoch>/. Every directory it
// makes and every tree it deletes goes through an os.Root of its own
// instance directory, inside a root that is not a symbolic link and carries
// the marker: nothing it does follows a link out of it.
//
// The budget is each process's own: while the old and the new server of a
// rolling restart overlap, the two may hold twice as much. The lock that tells
// a live instance is only as good as the file system it is on, so a root is
// local storage, one per server: on a volume shared between hosts whose locks
// do not reach each other, one server's start could remove another's segments.
type Scratch struct {
	root   string
	budget func(context.Context) int64
	logger *slog.Logger

	sweepMu sync.Mutex // one sweep at a time

	mu       sync.Mutex
	closed   bool
	verified bool
	rootFS   *os.Root // the scratch root
	instance string   // the instance directory's name
	inst     *os.Root // the instance directory
	lock     *os.File // instanceLock, held
	retired  map[string]bool
	tenants  map[string]tenant
	evicted  map[tenant]bool
	usage    livetv.ScratchUsage
}

var _ livetv.Scratch = (*Scratch)(nil)

// NewScratch makes a scratch at root, held under budget (read on every
// sweep that has something to hold). It touches nothing on disk until it is
// first used.
func NewScratch(root string, budget func(context.Context) int64, logger *slog.Logger) *Scratch {
	if logger == nil {
		logger = slog.Default()
	}
	return &Scratch{root: filepath.Clean(root), budget: budget, logger: logger,
		retired: map[string]bool{}, tenants: map[string]tenant{}, evicted: map[tenant]bool{}}
}

// Root is the scratch root.
func (s *Scratch) Root() string { return s.root }

// instanceDir is this process's instance directory, "" before the root is
// verified.
func (s *Scratch) instanceDir() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.verified {
		return ""
	}
	return filepath.Join(s.root, s.instance)
}

// verifyLocked makes the root if it is missing, checks that it is a real
// directory that is the server's (it carries the marker, or was empty and
// now does), and makes and locks this process's instance directory in it.
func (s *Scratch) verifyLocked() error {
	if s.verified {
		return nil
	}
	if !filepath.IsAbs(s.root) || filepath.Dir(s.root) == s.root {
		return fmt.Errorf("live segment scratch root %q must be an absolute path below the file system root", s.root)
	}
	if s.closed {
		return errScratchClosed
	}
	// The root must be this process's alone: made owner-only when missing,
	// and refused when it is a symbolic link, another user's, or writable by
	// its group or others, since whoever can write it could swap what the
	// server writes into. The default sits in the shared temp directory.
	root, err := privatedir.OpenRoot(s.root)
	if err != nil {
		return fmt.Errorf("live segment scratch root (set %s to a directory only the server's user can write): %w", ScratchDirEnv, err)
	}
	if err := markRoot(root, s.root); err != nil {
		_ = root.Close()
		return err
	}
	// The directory is made and its lock taken under a name no wipe looks
	// at, and only then given an instance's name, so another process's
	// wipe never sees an instance directory whose lock is not yet held.
	id := randomHex(8)
	name, making := instancePrefix+id, makingPrefix+id
	if err := root.Mkdir(making, 0o700); err != nil {
		_ = root.Close()
		return fmt.Errorf("making the live segment instance directory: %w", err)
	}
	lock, err := root.OpenFile(path.Join(making, instanceLock), os.O_CREATE|os.O_RDWR, 0o600)
	if err == nil {
		if err = lockFile(lock); err != nil {
			_ = lock.Close()
		}
	}
	if err == nil {
		if err = root.Rename(making, name); err != nil {
			_ = lock.Close()
		}
	}
	if err != nil {
		_ = root.RemoveAll(making)
		_ = root.Close()
		return fmt.Errorf("locking the live segment instance directory: %w", err)
	}
	inst, err := root.OpenRoot(name)
	if err != nil {
		_ = lock.Close()
		_ = root.RemoveAll(name)
		_ = root.Close()
		return fmt.Errorf("opening the live segment instance directory: %w", err)
	}
	s.rootFS, s.instance, s.inst, s.lock, s.verified = root, name, inst, lock, true
	return nil
}

// markRoot checks the marker, or writes it in a root that is empty. A probe
// file proves the root writable either way.
func markRoot(root *os.Root, at string) error {
	if _, err := root.Lstat(rootMarker); err != nil {
		entries, readErr := fs.ReadDir(root.FS(), ".")
		if readErr != nil {
			return fmt.Errorf("reading the live segment scratch root: %w", readErr)
		}
		if len(entries) > 0 {
			return fmt.Errorf("live segment scratch root %q holds files the server did not write; point %s at an empty directory", at, ScratchDirEnv)
		}
		if err := root.WriteFile(rootMarker, []byte("live TV segments; the server deletes everything here\n"), 0o600); err != nil {
			return fmt.Errorf("marking the live segment scratch root: %w", err)
		}
	}
	return nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func epochRel(ingestID, renditionID string, epoch int64) string {
	return path.Join(ingestID, renditionID, strconv.FormatInt(epoch, 10))
}

// openEpoch makes an epoch's directory and returns an os.Root of it and its
// path, for FFmpeg.
func (s *Scratch) openEpoch(ingestID, renditionID string, epoch int64) (*os.Root, string, error) {
	if err := checkID("ingest", ingestID); err != nil {
		return nil, "", err
	}
	if err := checkID("rendition", renditionID); err != nil {
		return nil, "", err
	}
	if epoch <= 0 {
		return nil, "", fmt.Errorf("%w: epoch %d", livetv.ErrInvalid, epoch)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.verifyLocked(); err != nil {
		return nil, "", err
	}
	rel := epochRel(ingestID, renditionID, epoch)
	if err := s.inst.MkdirAll(rel, 0o700); err != nil {
		return nil, "", err
	}
	dir, err := s.inst.OpenRoot(rel)
	if err != nil {
		return nil, "", err
	}
	return dir, filepath.Join(s.root, s.instance, filepath.FromSlash(rel)), nil
}

// RetireEpoch marks an epoch as no longer written. It serves nothing, so the
// next sweep removes it whatever the budget.
func (s *Scratch) RetireEpoch(ingestID, renditionID string, epoch int64) {
	if checkID("ingest", ingestID) != nil || checkID("rendition", renditionID) != nil || epoch <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retired[epochRel(ingestID, renditionID, epoch)] = true
}

// removeLocked deletes rel inside the instance directory, following no
// link, and forgets the retired epochs under it. An unverified scratch
// deletes nothing.
func (s *Scratch) removeLocked(rel string) error {
	if !s.verified {
		return errScratchUnverified
	}
	for r := range s.retired {
		if r == rel || strings.HasPrefix(r, rel+"/") {
			delete(s.retired, r)
		}
	}
	return s.inst.RemoveAll(rel)
}

// removeRendition deletes a rendition's directory: the rendition calls it
// when its process has ended.
func (s *Scratch) removeRendition(ingestID, renditionID string) error {
	if err := checkID("ingest", ingestID); err != nil {
		return err
	}
	if err := checkID("rendition", renditionID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.verified {
		return nil // nothing was written
	}
	err := s.removeLocked(path.Join(ingestID, renditionID))
	// The ingest directory goes too once it is empty; another rendition of
	// the same ingest keeps it.
	_ = s.inst.Remove(ingestID)
	return err
}

// WipeOrphans verifies the root (making it, so a root that cannot be written
// fails here, at start, rather than at the first viewer), then deletes every
// instance directory whose process is gone. Directories of a live process
// sharing the root are left alone.
func (s *Scratch) WipeOrphans() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.verifyLocked(); err != nil {
		return err
	}
	entries, err := fs.ReadDir(s.rootFS.FS(), ".")
	if err != nil {
		return err
	}
	var errs []error
	for _, entry := range entries {
		name := entry.Name()
		if name == s.instance || !entry.IsDir() {
			continue
		}
		switch {
		case strings.HasPrefix(name, instancePrefix):
		case strings.HasPrefix(name, makingPrefix):
			// One left by a process that died while making it. A minute's
			// grace keeps a wipe from racing a process between making the
			// lock file and taking the lock.
			if info, err := entry.Info(); err != nil || time.Since(info.ModTime()) < makingGrace {
				continue
			}
		default:
			continue
		}
		if !s.orphaned(name) {
			continue
		}
		errs = append(errs, s.rootFS.RemoveAll(name))
	}
	clear(s.retired)
	return errors.Join(errs...)
}

// orphaned reports that an instance directory's process is gone: its lock
// can be taken.
func (s *Scratch) orphaned(name string) bool {
	lock, err := s.rootFS.OpenFile(path.Join(name, instanceLock), os.O_RDWR, 0)
	if err != nil {
		// No lock file, no instance directory: it is not the scratch's to
		// remove, whatever its name.
		return false
	}
	free := lockFile(lock) == nil
	_ = lock.Close()
	return free
}

// Close deletes this process's instance directory and lets go of it. The
// renditions must have ended.
func (s *Scratch) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	if !s.verified {
		return nil
	}
	_ = s.inst.Close()
	err := s.rootFS.RemoveAll(s.instance)
	_ = s.lock.Close()
	_ = s.rootFS.Close()
	s.verified, s.inst, s.rootFS, s.lock = false, nil, nil, nil
	clear(s.retired)
	return err
}

// register adds a running rendition to those the sweeper may shorten.
func (s *Scratch) register(t tenant) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tenants[t.renditionID()] = t
}

func (s *Scratch) unregister(t tenant) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tenants[t.renditionID()] == t {
		delete(s.tenants, t.renditionID())
	}
	delete(s.evicted, t)
}

// markEvicted marks the last of measured, the newest, as being evicted, unless
// one of them has ended by itself since they were measured. What that one held
// was counted and is room now, but how much it was can't be told any more. So
// none is evicted then: the next sweep measures anew.
func (s *Scratch) markEvicted(measured []tenant) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range measured {
		if s.tenants[t.renditionID()] != t {
			return false
		}
	}
	s.evicted[measured[len(measured)-1]] = true
	return true
}

// idle reports a scratch with nothing to hold: no rendition, no retired
// epoch. Its sweep does nothing and reads no setting.
func (s *Scratch) idle() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.tenants) == 0 && len(s.retired) == 0
}

// Sweep keeps the scratch within its budget, in this order. Retired epochs are
// removed; if the scratch is still over its budget (or the disk under it has less than
// minFreeBytes free), the oldest renditions give up the oldest part of
// their window, down to the live edge; if that is not enough, the newest
// renditions are ended with livetv.ErrScratchFull until it is. Well under
// budget, windows that were cut are given back. One sweep runs at a time,
// and a rendition being evicted is neither evicted again nor counted
// against the others.
func (s *Scratch) Sweep(ctx context.Context) error {
	s.sweepMu.Lock()
	defer s.sweepMu.Unlock()
	s.mu.Lock()
	if !s.verified {
		s.mu.Unlock()
		return nil
	}
	var errs []error
	for rel := range s.retired {
		if err := s.inst.RemoveAll(rel); err != nil {
			errs = append(errs, err)
			continue
		}
		delete(s.retired, rel)
	}
	var tenants []tenant
	var leaving int64
	for _, t := range s.tenants {
		if s.evicted[t] {
			continue
		}
		tenants = append(tenants, t)
	}
	evicted := make([]tenant, 0, len(s.evicted))
	for t := range s.evicted {
		evicted = append(evicted, t)
	}
	inst := s.inst
	s.mu.Unlock()

	// Below the free space the sweeper keeps, bytes on their way out are not
	// room yet, and FFmpeg could fill the disk while they wait out their
	// grace: they go now, and what is shed below goes at once too. A player
	// holding an older playlist may then miss a segment it lists.
	hurryIfShort(s.root, tenants)

	// What an evicted rendition still holds is going, and what renditions
	// have shed or pruned is going after its grace: neither is room to be
	// made by cutting another window. It is read before all there is, since
	// files can go between the two. Then too little is counted, until the next
	// sweep. The other way round, what had gone would count against the
	// renditions that stay, and could end one.
	gone := int64(0)
	for _, t := range evicted {
		gone += t.dirBytes()
	}
	for _, t := range tenants {
		leaving += t.leaving()
	}
	used, epochs, err := measure(inst)
	if err != nil {
		errs = append(errs, err)
	}
	counted := max(used-gone-leaving, 0)

	budget := int64(0)
	if s.budget != nil {
		// It is a setting: a database connection that hangs must not hold the
		// sweep, nor what else reads the budget.
		reading, done := context.WithTimeout(ctx, budgetTimeout)
		budget = s.budget(reading)
		done()
	}
	over := int64(0)
	if budget > 0 {
		over = counted - budget
	}
	short, diskShort := diskShortage(s.root, gone+leaving)
	over = max(over, short)

	slices.SortFunc(tenants, func(a, b tenant) int { return a.startedAt().Compare(b.startedAt()) })
	switch {
	case over > 0:
		for _, t := range tenants {
			if over <= 0 {
				break
			}
			if freed := t.shed(over); freed > 0 {
				over -= freed
				counted -= freed
				if diskShort {
					t.hurry()
				}
			}
		}
		for i := len(tenants) - 1; i >= 0 && over > 0; i-- {
			t := tenants[i]
			held := t.dirBytes() - t.leaving()
			if !s.markEvicted(tenants[:i+1]) {
				break
			}
			s.logger.WarnContext(ctx, "live channel ended: its segments do not fit the scratch budget or the disk",
				"component", "tv", "rendition", t.renditionID(), "budget_bytes", budget, "used_bytes", counted)
			t.evict(livetv.ErrScratchFull)
			over -= held
			counted -= held
		}
	case budget > 0 && float64(counted) < relaxBelow*float64(budget):
		for _, t := range tenants {
			t.relax()
		}
	}

	s.mu.Lock()
	s.usage = livetv.ScratchUsage{Bytes: max(counted, 0), BudgetBytes: budget, Epochs: epochs}
	s.mu.Unlock()
	return errors.Join(errs...)
}

// diskShortage is how far the disk under root is from minFreeBytes free
// once going, bytes on their way out, have gone (or each sweep would shed
// the same shortage again), and whether it is short now, after what was
// hurried away: then what is shed goes at once too.
func diskShortage(root string, going int64) (int64, bool) {
	free, measured := freeSpace(root)
	if !measured {
		return 0, false
	}
	return max(minFreeBytes-free-going, 0), free < minFreeBytes
}

// hurryIfShort deletes what tenants have leaving when the disk under root
// has less than minFreeBytes free.
func hurryIfShort(root string, tenants []tenant) {
	if free, measured := freeSpace(root); !measured || free >= minFreeBytes {
		return
	}
	for _, t := range tenants {
		t.hurry()
	}
}

// measure walks an instance directory, following no link: bytes held and
// epoch directories.
func measure(inst *os.Root) (used int64, epochs int, err error) {
	err = fs.WalkDir(inst.FS(), ".", func(name string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			// A file removed while the walk runs is no error.
			if errors.Is(walkErr, fs.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if d.IsDir() {
			if name != "." && strings.Count(name, "/") == 2 {
				epochs++
			}
			return nil
		}
		if info, infoErr := d.Info(); infoErr == nil && info.Mode().IsRegular() {
			used += info.Size()
		}
		return nil
	})
	return used, epochs, err
}

// renditionBytes is what a rendition's directory holds, following no link.
func (s *Scratch) renditionBytes(ingestID, renditionID string) int64 {
	s.mu.Lock()
	inst := s.inst
	s.mu.Unlock()
	if inst == nil {
		return 0
	}
	var n int64
	_ = fs.WalkDir(inst.FS(), path.Join(ingestID, renditionID), func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if info, infoErr := d.Info(); infoErr == nil && info.Mode().IsRegular() {
				n += info.Size()
			}
		}
		return nil
	})
	return n
}

// Usage is livetv.Scratch.Usage, as of the last sweep.
func (s *Scratch) Usage() livetv.ScratchUsage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.usage
}

// RunSweeper sweeps every interval until ctx ends. A scratch with nothing to
// hold is not swept, so an idle server reads no setting.
func (s *Scratch) RunSweeper(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if s.idle() {
			continue
		}
		if err := s.Sweep(ctx); err != nil {
			s.logger.WarnContext(ctx, "live segment sweep failed", "component", "tv", "error", err)
		}
	}
}
