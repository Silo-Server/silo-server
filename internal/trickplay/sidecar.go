package trickplay

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/mediacontainer"
	"github.com/Silo-Server/silo-server/internal/pathscope"
)

// Seek previews can come from a sidecar another tool wrote beside the video
// instead of FFmpeg: a Jellyfin "saved with media" folder
// (<stem>.trickplay/<width> - <columns>x<rows>/<n>.jpg) or an Emby/Roku BIF
// file (<stem>.bif, <stem>-<width>.bif, <stem>-<width>-<interval>.bif).
// Media Preview Generator writes either, with an optional JSON journal
// (<sheet 0>.meta or <bif>.meta) naming the source file it was made from.
// See docs/architecture/trickplay.md.

// Where a file's published sheets came from, as the admin status reports it.
const (
	SourceGenerated = "generated"
	SourceTrickplay = "sidecar_trickplay"
	SourceBIF       = "sidecar_bif"
)

// Why a file has no sidecar previews (media_file_trickplay.sidecar_status).
const (
	SidecarAwaiting = "awaiting_sidecar"
	SidecarStale    = "sidecar_stale"
	SidecarInvalid  = "sidecar_invalid"
)

const (
	trickplayDirSuffix = ".trickplay"
	bifSuffix          = ".bif"
	journalSuffix      = ".meta"
	// maxJournalBytes bounds a journal read; MPG's are well under 1 KiB.
	maxJournalBytes = 64 << 10
	// maxSheetFileBytes bounds one Jellyfin sheet read into memory.
	maxSheetFileBytes = 16 << 20
	// maxSidecarSheets bounds a Jellyfin folder: a day of video at five
	// seconds a thumbnail fills 173 sheets of 10x10.
	maxSidecarSheets = 2000
	// maxSidecarBytes bounds the sheets one job stores across the sidecars
	// it tries: a Jellyfin folder's, stored as they are, and a BIF's, which
	// Silo encodes from frames that may take far less.
	maxSidecarBytes int64 = 1 << 30
	// maxSidecarPixels bounds the pixels one import decodes, so many copies
	// of one large sheet cannot hold a worker for minutes. Four hours at a
	// thumbnail a second at 640x360 is 3.3 billion.
	maxSidecarPixels int64 = 4 << 30
	// maxSidecarCandidates bounds the sidecars a job tries, best first: a
	// .trickplay folder and a BIF or two cover every writer, and many names
	// for one bad file cannot each cost a read.
	maxSidecarCandidates = 4
	// maxImportedSheetHeight is the tallest sheet every client loads (the
	// Android client refuses sides over 8192 pixels).
	maxImportedSheetHeight = 8192
)

// publishedRecipe is the published_recipe of sheets imported from a sidecar
// of kind source under recipe. Carrying the recipe makes a settings change
// re-evaluate imported sheets too, since the width picks among a sidecar's
// resolutions and the interval reads a Jellyfin folder.
func publishedRecipe(source string, recipe Recipe) string {
	return source + ":" + recipe.String()
}

// SourceOf names where sheets published under publishedRecipe came from.
func SourceOf(publishedRecipe string) string {
	switch {
	case strings.HasPrefix(publishedRecipe, SourceTrickplay+":"):
		return SourceTrickplay
	case strings.HasPrefix(publishedRecipe, SourceBIF+":"):
		return SourceBIF
	}
	return SourceGenerated
}

var (
	// errSidecarStale is a sidecar whose journal names another version of
	// the video.
	errSidecarStale = errors.New("sidecar was made from another version of the video")
	// errSidecarChanged is a sidecar that changed or vanished while it was
	// read, as a writer replacing it does; the file is retried shortly.
	errSidecarChanged = errors.New("sidecar changed while it was read")
)

// sidecarInvalidError is a sidecar Silo cannot use: malformed, unreadable by
// this server, or inconsistent with the video.
type sidecarInvalidError struct{ reason string }

func (e *sidecarInvalidError) Error() string { return "invalid sidecar: " + e.reason }

func invalidSidecar(format string, args ...any) error {
	return &sidecarInvalidError{reason: fmt.Sprintf(format, args...)}
}

var videoExtensions = mediacontainer.VideoExtensions()

// sidecarsByStem assigns each BIF to the longest matching video stem.
// Clip-2.bif belongs to Clip-2.mkv when present, even though it also looks
// like a width variant of Clip.mkv. Scans build this index once per directory.
func sidecarsByStem(names []string) map[string][]string {
	videos := make(map[string]bool)
	for _, name := range names {
		ext := filepath.Ext(name)
		if videoExtensions[strings.ToLower(ext)] {
			videos[strings.TrimSuffix(name, ext)] = true
		}
	}
	byStem := make(map[string][]string)
	for _, name := range names {
		stem, bif := strings.CutSuffix(name, bifSuffix)
		if !bif {
			if stem, ok := strings.CutSuffix(name, trickplayDirSuffix); ok {
				byStem[stem] = append(byStem[stem], name)
			}
			continue
		}
		// A BIF can have zero, one or two numeric suffixes.
		for range 3 {
			if videos[stem] {
				if _, _, ok := parseBIFName(stem, name); ok {
					byStem[stem] = append(byStem[stem], name)
				}
				break
			}
			i := strings.LastIndexByte(stem, '-')
			if i <= 0 {
				break
			}
			stem = stem[:i]
		}
	}
	for _, matches := range byStem {
		slices.Sort(matches)
	}
	return byStem
}

// sidecarEntries returns the worker's candidates in the same order a scan
// fingerprints them.
func sidecarEntries(base string, entries []fs.DirEntry) []string {
	var names []string
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	if stem == "" {
		return nil
	}
	for _, entry := range entries {
		// Only names starting with this stem can compete for its BIFs.
		name := entry.Name()
		suffix, ok := strings.CutPrefix(name, stem)
		if !ok || len(suffix) == 0 || (suffix[0] != '.' && suffix[0] != '-') {
			continue
		}
		if !entry.IsDir() || strings.HasSuffix(name, trickplayDirSuffix) || strings.HasSuffix(name, bifSuffix) {
			names = append(names, name)
		}
	}
	return sidecarsByStem(names)[stem]
}

// parseBIFName reports whether name is a BIF sidecar of stem, with the width
// and interval its name gives (zero when absent).
func parseBIFName(stem, name string) (width, intervalSec int, ok bool) {
	rest, found := strings.CutPrefix(name, stem)
	if !found {
		return 0, 0, false
	}
	rest, found = strings.CutSuffix(rest, bifSuffix)
	if !found {
		return 0, 0, false
	}
	if rest == "" {
		return 0, 0, true
	}
	rest, found = strings.CutPrefix(rest, "-")
	parts := strings.Split(rest, "-")
	if !found || len(parts) > 2 {
		return 0, 0, false
	}
	values := make([]int, len(parts))
	for i, part := range parts {
		n, err := strconv.Atoi(part)
		if err != nil || n <= 0 || n > 100000 || strconv.Itoa(n) != part {
			return 0, 0, false
		}
		values[i] = n
	}
	width = values[0]
	if len(values) == 2 {
		intervalSec = values[1]
	}
	return width, intervalSec, true
}

// sidecarFingerprint identifies the sidecars entries of a video in dir as
// they are on disk: names, sizes, and modification times to the second, of
// each BIF and its journal, and of each .trickplay folder, its resolution
// folders, and their sheets and journals. Device and inode numbers are left
// out because they differ between mounts of the same share. It is "" when
// there are no entries. Scans and workers compute it the same way, so a scan
// that sees a sidecar change requeues the file (see Service.CheckSidecars).
// It reports false, without a fingerprint, when a sidecar leads to one of the
// offline directories: reading there could block for as long as a mount hangs.
func sidecarFingerprint(dir string, entries, offline []string) (string, bool) {
	if len(entries) == 0 {
		return "", true
	}
	var lines []string
	reachable := true
	// stat adds a line for path, an optional one (a journal) only when it
	// exists, and reports whether path is a folder. Only a folder is listed
	// after it, so a FIFO named like a sidecar cannot block the listing.
	stat := func(name, path string, optional bool) bool {
		if _, leads := pathscope.OfflineTarget(path, offline); leads {
			reachable = false
			return false
		}
		info, err := fspath.Stat(path)
		switch {
		case err != nil && optional:
		case err != nil:
			lines = append(lines, name+":error")
		case info.IsDir():
			// A folder's size is noise; its time changes with its entries.
			lines = append(lines, fmt.Sprintf("%s:dir:%d", name, info.ModTime().Unix()))
			return true
		default:
			lines = append(lines, fmt.Sprintf("%s:%d:%d", name, info.Size(), info.ModTime().Unix()))
		}
		return false
	}
	for _, name := range entries {
		path := filepath.Join(dir, name)
		if !stat(name, path, false) {
			// A BIF: its journal, if any.
			stat(name+journalSuffix, path+journalSuffix, true)
			continue
		}
		subdirs, err := fspath.ReadDir(path)
		if err != nil {
			continue
		}
		for _, sub := range subdirs {
			// Stat follows a linked resolution folder, as the importer does.
			subName, subPath := name+"/"+sub.Name(), filepath.Join(path, sub.Name())
			if !stat(subName, subPath, false) {
				continue
			}
			// Each sheet too: a sheet rewritten in place, such as one repaired
			// after Silo refused the folder, leaves the folder's time alone.
			files, err := fspath.ReadDir(subPath)
			if err != nil {
				continue
			}
			for _, file := range files {
				if n := file.Name(); strings.HasSuffix(n, ".jpg") || strings.HasSuffix(n, ".jpg"+journalSuffix) {
					stat(subName+"/"+n, filepath.Join(subPath, n), true)
				}
			}
		}
	}
	if !reachable {
		return "", false
	}
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:16]), true
}

// sidecarDir reads a video's folder through an os.Root, so a sidecar's
// relative names cannot escape it. Files are opened non-blocking and must be
// regular files, so a FIFO named like a sidecar cannot stall a worker.
type sidecarDir struct{ root *os.Root }

func openSidecarDir(dir string) (*sidecarDir, error) {
	root, err := os.OpenRoot(fspath.Decode(dir))
	if err != nil {
		return nil, err
	}
	return &sidecarDir{root: root}, nil
}

func (d *sidecarDir) Close() error { return d.root.Close() }

// A link that remains in the listing but cannot be resolved would otherwise
// restart every attempt before it could try another sidecar. Preserve I/O
// errors from the filesystem so a temporary outage still retries.
func (d *sidecarDir) openError(name string, err error) error {
	var errno syscall.Errno
	if errors.As(err, &errno) && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ELOOP) && !errors.Is(err, syscall.ENOTDIR) {
		return err
	}
	if info, statErr := d.root.Lstat(name); statErr == nil && info.Mode()&fs.ModeSymlink != 0 {
		return invalidSidecar("cannot resolve link %s: %v", name, err)
	}
	return err
}

// open opens name, relative to the folder, as a regular file.
func (d *sidecarDir) open(name string) (*os.File, fs.FileInfo, error) {
	f, err := d.root.OpenFile(fspath.Decode(name), os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, d.openError(fspath.Decode(name), err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, invalidSidecar("%s is not a regular file", name)
	}
	return f, info, nil
}

// readFile reads name whole, refusing one larger than limit.
func (d *sidecarDir) readFile(name string, limit int64) ([]byte, error) {
	f, info, err := d.open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if info.Size() > limit {
		return nil, invalidSidecar("%s is larger than %d bytes", name, limit)
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != info.Size() {
		return nil, errSidecarChanged
	}
	return data, nil
}

// sub opens name, a folder relative to this one, as its own sidecarDir. It
// holds the folder itself, so a writer renaming a new copy into its place
// mid-import cannot mix the two copies' files.
func (d *sidecarDir) sub(name string) (*sidecarDir, error) {
	// os.Root opens a folder without O_DIRECTORY, so a FIFO in its place
	// would block the open: anything but a folder is refused first. A rename
	// between the check and the open can still swap one in, as it can during
	// a scan's walk.
	path := fspath.Decode(name)
	info, err := d.root.Stat(path)
	if err != nil {
		return nil, d.openError(path, err)
	}
	if !info.IsDir() {
		return nil, invalidSidecar("%s is not a folder", name)
	}
	root, err := d.root.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	return &sidecarDir{root: root}, nil
}

// readDirNames lists name, a folder relative to this one. Opening it as a
// root fails on anything but a folder, so a FIFO cannot stall the read.
func (d *sidecarDir) readDirNames(name string) ([]string, error) {
	sub, err := d.sub(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = sub.Close() }()
	f, err := sub.root.Open(".")
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	names, err := f.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	for i, n := range names {
		names[i] = fspath.Encode(n)
	}
	return names, nil
}

// sidecarReadError classifies an error reading a sidecar: one that vanished
// mid-read changed, one this server may not read is invalid here (another
// media server can write it under its own user), and anything else, such as
// an I/O error on a network share, is returned for the job to retry.
func sidecarReadError(name string, err error) error {
	var invalid *sidecarInvalidError
	switch {
	case err == nil, errors.As(err, &invalid), errors.Is(err, errSidecarChanged):
		return err
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return errSidecarChanged
	case errors.Is(err, fs.ErrPermission):
		return invalidSidecar("%s is not readable by this server: %v", name, err)
	}
	return fmt.Errorf("read sidecar %s: %w", name, err)
}

// journal is what an MPG journal (schema 1) tells about a sidecar.
type journal struct {
	// checked reports a journal that names its source file; matches whether
	// that is the video as it is now.
	checked, matches bool
	// intervalMS and frameCount are optional fields a writer may add for a
	// Jellyfin folder, whose layout records neither; zero when absent.
	intervalMS, frameCount int
}

// readJournal reads the journal name, if any. A missing or unrecognized
// journal, or one this server may not read, proves nothing, so it reads as no
// journal: MPG does the same with journals of another schema. An error
// reading a journal that is there is returned, so the job retries rather than
// importing a sidecar it could not check.
func readJournal(dir *sidecarDir, name string, video fs.FileInfo) (journal, error) {
	data, err := dir.readFile(name, maxJournalBytes)
	if err != nil {
		var invalid *sidecarInvalidError
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) || errors.As(err, &invalid) {
			return journal{}, nil
		}
		return journal{}, sidecarReadError(name, err)
	}
	var fields struct {
		Schema            *int          `json:"schema"`
		SourceFingerprint []json.Number `json:"source_fingerprint"`
		SourceSize        *json.Number  `json:"source_size"`
		SourceMtime       *json.Number  `json:"source_mtime"`
		IntervalSeconds   json.Number   `json:"interval_seconds"`
		FrameCount        json.Number   `json:"frame_count"`
	}
	if json.Unmarshal(data, &fields) != nil || fields.Schema == nil || *fields.Schema != 1 {
		return journal{}, nil //nolint:nilerr // An unrecognized journal reads as none.
	}
	var j journal
	// source_fingerprint is [st_dev, st_ino, st_size, st_mtime_ns,
	// st_ctime_ns]; MPG compares only the size and mtime, since device and
	// inode numbers change across mounts. source_size and source_mtime (whole
	// seconds) are its older form.
	size, mtimeNS, ok := int64(0), int64(0), false
	if len(fields.SourceFingerprint) == 5 {
		s, err1 := fields.SourceFingerprint[2].Int64()
		m, err2 := fields.SourceFingerprint[3].Int64()
		size, mtimeNS, ok = s, m, err1 == nil && err2 == nil
	} else if fields.SourceSize != nil && fields.SourceMtime != nil {
		s, err1 := fields.SourceSize.Int64()
		m, err2 := fields.SourceMtime.Float64()
		size, mtimeNS, ok = s, int64(math.Round(m*1e9)), err1 == nil && err2 == nil
	}
	if ok {
		// Within a second: a share can report modification times at a coarser
		// precision than the host that wrote the journal.
		drift := video.ModTime().UnixNano() - mtimeNS
		j.checked = true
		j.matches = size == video.Size() && drift > -int64(time.Second) && drift < int64(time.Second)
	}
	if n, err := fields.IntervalSeconds.Int64(); err == nil && n >= 1 && n <= 600 {
		j.intervalMS = int(n) * 1000
	}
	if n, err := fields.FrameCount.Int64(); err == nil && n > 0 && n <= maxSidecarSheets*maxGrid*maxGrid {
		j.frameCount = int(n)
	}
	return j, nil
}

// trickplayResolution is one "<width> - <columns>x<rows>" folder of a
// Jellyfin .trickplay folder.
type trickplayResolution struct {
	name                 string
	width, columns, rows int
}

// parseResolutionName reads a Jellyfin resolution folder name.
func parseResolutionName(name string) (trickplayResolution, bool) {
	width, grid, ok := strings.Cut(name, " - ")
	if !ok {
		return trickplayResolution{}, false
	}
	cols, rows, ok := strings.Cut(grid, "x")
	if !ok {
		return trickplayResolution{}, false
	}
	w, err1 := strconv.Atoi(width)
	c, err2 := strconv.Atoi(cols)
	r, err3 := strconv.Atoi(rows)
	if err1 != nil || err2 != nil || err3 != nil || w < 16 || w > maxSheetWidth || c < 1 || c > maxGrid || r < 1 || r > maxGrid {
		return trickplayResolution{}, false
	}
	return trickplayResolution{name: name, width: w, columns: c, rows: r}, true
}

// closestWidth orders candidates by how far their width is from target,
// smaller first on a tie.
func closestWidth(target int) func(a, b int) int {
	return func(a, b int) int {
		da, db := max(a-target, target-a), max(b-target, target-b)
		return cmp.Or(cmp.Compare(da, db), cmp.Compare(a, b))
	}
}
