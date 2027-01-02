package fspath

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/Silo-Server/silo-server/internal/procgroup"
)

// The functions below are the os, path/filepath, and os/exec calls Silo makes
// on media paths. Each takes encoded paths, decodes them for the system call,
// and encodes any names it returns.

// Open is os.Open for an encoded path. A relayed input has no file
// (ErrRelayed); OpenReader reads either.
func Open(name string) (*os.File, error) {
	if IsRelayed(name) {
		return nil, relayedOpenError("open")
	}
	return os.Open(Decode(name))
}

// OpenFile is os.OpenFile for an encoded path. A relayed input has no file
// (ErrRelayed).
func OpenFile(name string, flag int, perm os.FileMode) (*os.File, error) {
	if IsRelayed(name) {
		return nil, relayedOpenError("open")
	}
	return os.OpenFile(Decode(name), flag, perm)
}

// Stat is os.Stat for an encoded path. The returned FileInfo reports the
// encoded base name. A relayed input is described by the relay: a regular
// file of its granted size and modification time.
func Stat(name string) (os.FileInfo, error) {
	if r := relayedSources(); r != nil && r.Owns(name) {
		return r.Stat(context.Background(), name)
	}
	info, err := osStat(Decode(name))
	return encodedInfo(info), err
}

// osStat is os.Stat; tests swap it to simulate a stat that never returns.
var osStat = os.Stat

// statCall is one in-flight stat that StatContext, LstatContext or
// StatOpenContext callers for a path share.
type statCall struct {
	done chan struct{}
	info os.FileInfo
	err  error
}

// statCallKey names one shared call: the same path is shared separately by
// StatContext, LstatContext and StatOpenContext, which can answer differently.
type statCallKey struct {
	revision bool
	name     string
	link     bool
	open     bool
}

var (
	statCallsMu sync.Mutex
	statCalls   = map[statCallKey]*statCall{}
)

// StatContext is Stat that returns ctx.Err() once ctx ends, even while the
// stat system call is still blocked, as it can be on a stalled network or
// FUSE mount. The call keeps running until the kernel returns; concurrent
// callers for the same path share it, so a wedged path holds one goroutine
// however many requests give up on it.
func StatContext(ctx context.Context, name string) (os.FileInfo, error) {
	return sharedStat(ctx, statCallKey{name: name}, Stat, nil)
}

// LstatContext is Lstat that returns at the end of ctx as StatContext does.
func LstatContext(ctx context.Context, name string) (os.FileInfo, error) {
	return sharedStat(ctx, statCallKey{name: name, link: true}, Lstat, nil)
}

// OpenLimit bounds the StatOpenContext opens that one caller starts and that
// have not returned. Each caller holds its own, so the opens one leaves behind
// on a hung mount never use up another's room: a transcode node's folder
// check cannot refuse its jobs. The process's bound is the sum of its
// callers' bounds.
type OpenLimit struct{ slots chan struct{} }

// NewOpenLimit returns a bound of n opens.
func NewOpenLimit(n int) *OpenLimit { return &OpenLimit{slots: make(chan struct{}, n)} }

// StatOpenContext is StatContext through an open: it opens name, stats the
// open file or directory and closes it. A path this process can see but not
// read fails here, as it would for FFmpeg: file permissions, or on macOS a
// network volume the user has not allowed this program to read. While macOS
// asks the user, the open blocks, and StatOpenContext returns at the end of
// ctx as StatContext does. The open does not wait for a FIFO's writer or on
// a device, so either returns at once with a stat that shows it is neither a
// regular file nor a directory.
//
// Only callers of one path share its call, so opens of other paths on a hung
// mount each stay behind until the kernel answers them, each holding an OS
// thread blocked in the kernel. l bounds how many: an open holds one of its
// slots from its start until it returns, whenever ctx ends. While every slot is
// held it fails at once with ErrOpensBusy, except for a path with an open
// already in flight, which it joins whoever started it, taking no slot: one
// open holds one slot however many callers wait on it.
func (l *OpenLimit) StatOpenContext(ctx context.Context, name string) (os.FileInfo, error) {
	return sharedStat(ctx, statCallKey{name: name, open: true}, statOpen, l.slots)
}

// ErrOpensBusy is OpenLimit.StatOpenContext refusing to start another open
// while every slot of its limit is held by an open that has not returned.
var ErrOpensBusy = errors.New("earlier opens have not returned: a mount may be hung or, on a Mac, waiting for someone to allow this program to read it")

// osOpenFile is os.OpenFile; tests swap it to simulate an open that never
// returns.
var osOpenFile = os.OpenFile

func statOpen(name string) (os.FileInfo, error) {
	if IsRelayed(name) {
		return nil, relayedOpenError("open")
	}
	// Read-only and non-blocking: a FIFO opens at once instead of waiting
	// for a writer, and so does a device. Opening a regular file or a
	// directory does not change, and nothing is read before the close.
	f, err := osOpenFile(Decode(name), os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	return encodedInfo(info), err
}

// sharedStat runs stat of key.name, or joins its call in flight. A new call
// takes a slot of slots, when not nil, until stat returns, and fails with
// ErrOpensBusy without one.
func sharedStat(ctx context.Context, key statCallKey, stat func(string) (os.FileInfo, error), slots chan struct{}) (os.FileInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r := relayedSources(); r != nil && r.Owns(key.name) {
		return r.Stat(ctx, key.name)
	}
	statCallsMu.Lock()
	call, ok := statCalls[key]
	if !ok {
		if slots != nil {
			select {
			case slots <- struct{}{}:
			default:
				statCallsMu.Unlock()
				return nil, ErrOpensBusy
			}
		}
		call = &statCall{done: make(chan struct{})}
		statCalls[key] = call
		go func() {
			call.info, call.err = stat(key.name)
			statCallsMu.Lock()
			delete(statCalls, key)
			statCallsMu.Unlock()
			if slots != nil {
				<-slots
			}
			close(call.done)
		}()
	}
	statCallsMu.Unlock()
	select {
	case <-call.done:
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return call.info, call.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Lstat is os.Lstat for an encoded path. The returned FileInfo reports the
// encoded base name. A relayed input is no link: it is described as Stat
// describes it.
func Lstat(name string) (os.FileInfo, error) {
	if r := relayedSources(); r != nil && r.Owns(name) {
		return r.Stat(context.Background(), name)
	}
	info, err := os.Lstat(Decode(name))
	return encodedInfo(info), err
}

// ReadFile is os.ReadFile for an encoded path.
func ReadFile(name string) ([]byte, error) { return os.ReadFile(Decode(name)) }

// ReadDir is os.ReadDir for an encoded directory. Entry names are encoded, so
// filepath.Join(name, entry.Name()) is an encoded path.
func ReadDir(name string) ([]os.DirEntry, error) {
	entries, err := os.ReadDir(Decode(name))
	encodeDirEntries(entries)
	return entries, err
}

// ReadDirBatched returns the same sorted listing as ReadDir. Once a
// directory has reached batch entries it calls beforeMore before reading
// any further batches. The caller can limit concurrent large allocations
// and stop a long read between batches.
func ReadDirBatched(name string, batch int, beforeMore func() error) ([]os.DirEntry, error) {
	return ReadDirBatchedAround(name, batch, beforeMore, nil)
}

// ReadDirAround is ReadDir for a directory with mount points that do not answer
// (ReadDirBatchedAround).
func ReadDirAround(name string, offline []string) ([]os.DirEntry, error) {
	if len(offline) == 0 {
		return ReadDir(name)
	}
	return ReadDirBatchedAround(name, 512, func() error { return nil }, offline)
}

// ReadDirBatchedAround is ReadDirBatched for a directory with mount points that
// do not answer, named in offline. On Linux it lists those without a lookup,
// which would block on a file system that lists entries without their type.
func ReadDirBatchedAround(name string, batch int, beforeMore func() error, offline []string) ([]os.DirEntry, error) {
	if batch <= 0 || beforeMore == nil {
		return nil, os.ErrInvalid
	}
	// Require a directory at open time even if a walk's entry has changed.
	dir, err := Open(name + string(os.PathSeparator))
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	reader := newDirReader(dir, DecodeAll(offline)...)
	defer reader.close()
	entries, err := reader.next(batch)
	for err == nil {
		// A short read does not establish EOF (entries may disappear
		// between getdents and stat). Finish that batch before admitting more.
		n := batch - len(entries)
		if n <= 0 {
			if err := beforeMore(); err != nil {
				return nil, err
			}
			n = batch
		}
		var more []os.DirEntry
		more, err = reader.next(n)
		entries = append(entries, more...)
	}
	if !errors.Is(err, io.EOF) {
		return nil, err
	}
	// The order of raw names determines which alias owns a directory.
	slices.SortFunc(entries, func(a, b os.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	encodeDirEntries(entries)
	return entries, nil
}

func encodeDirEntries(entries []os.DirEntry) {
	for i, entry := range entries {
		if raw := entry.Name(); Encode(raw) != raw {
			entries[i] = encodedDirEntry{entry}
		}
	}
}

// EvalSymlinks is filepath.EvalSymlinks for an encoded path and returns the
// encoded result.
func EvalSymlinks(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(Decode(path))
	if err != nil {
		return "", err
	}
	return Encode(resolved), nil
}

// Readlink is os.Readlink for an encoded path and returns the encoded link
// text.
func Readlink(name string) (string, error) {
	target, err := os.Readlink(Decode(name))
	if err != nil {
		return "", err
	}
	return Encode(target), nil
}

// CommandContext is procgroup.CommandContext with every argument decoded, so
// an encoded media path reaches ffmpeg or ffprobe as the real file name, also
// when it is embedded in a larger argument such as a filter graph. Arguments
// without reserved code points pass through unchanged. As with procgroup, the
// end of ctx kills every process the command started.
//
// Every relayed input in args is restricted here, once for every launch: it
// gets the relay's protocol whitelist and the admitted demuxers before it
// (RelayedSources.GuardArgs), in ffprobe's form when name is ffprobe, so
// FFmpeg reads nothing but the relayed source's own bytes. Every local media
// input without an explicit format (-f or -format_whitelist) is restricted the
// same way, to the file protocol and the cataloged container demuxers
// (mediacontainer.FormatWhitelist), so content sniffing cannot invoke a
// playlist or manifest demuxer such as dash, hls, or concat to read other
// files. Launch FFmpeg and ffprobe on media only through here.
//
// A launch with a relayed input also runs without the HTTP proxy variables
// of this process, as a second guard behind the -http_proxy the restriction
// sets: a relay URL is a loopback capability that must not reach a proxy.
// A launch that opens an OpenCL device sleeps while it waits for the GPU (see
// openCLWaitEnv). Every other launch inherits the environment as before.
func CommandContext(ctx context.Context, name string, args ...string) *exec.Cmd {
	guarded, relayed := guardArgs(name, args)
	cmd := procgroup.CommandContext(ctx, name, DecodeAll(guarded)...)
	if relayed {
		cmd.Env = withoutProxy(os.Environ())
	}
	sleepOnOpenCLWait(cmd)
	return cmd
}

// withoutProxy returns env without the variables FFmpeg reads a proxy from.
func withoutProxy(env []string) []string {
	return slices.DeleteFunc(env, func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		switch strings.ToLower(name) {
		case "http_proxy", "https_proxy", "all_proxy", "no_proxy":
			return true
		}
		return false
	})
}

// FFConcatFileURL returns path as a quoted file: URL for an ffmpeg ffconcat
// list. Inside single quotes ffconcat takes every character literally,
// backslashes included, so a single quote is written by closing the quotes,
// escaping it, and reopening them. A list is read line by line and ffmpeg URLs
// end at a NUL, so paths holding a line break or NUL are rejected. A list
// usually reaches ffmpeg on stdin, not as an argument that CommandContext
// decodes, so an encoded path is decoded here to name the real file.
//
// A relayed input is refused (ErrRelayed): a list, not the argv, names it, so
// CommandContext cannot restrict it, and only a list that holds each entry to
// the relay's protocols and demuxers itself may name one (mediasample's
// relayed Samples list).
func FFConcatFileURL(path string) (string, error) {
	if IsRelayed(path) {
		return "", relayedOpenError("name in an ffconcat list")
	}
	path = Decode(path)
	if strings.ContainsAny(path, "\n\r\x00") {
		return "", errors.New("an ffconcat path must not contain a line break or NUL")
	}
	return "'file:" + strings.ReplaceAll(path, "'", `'\''`) + "'", nil
}

// DecodeAll decodes each string in args. It returns args itself when no
// string needed decoding.
func DecodeAll(args []string) []string {
	var out []string
	for i, arg := range args {
		decoded := Decode(arg)
		if out == nil {
			if decoded == arg {
				continue
			}
			out = append(make([]string, 0, len(args)), args[:i]...)
		}
		out = append(out, decoded)
	}
	if out == nil {
		return args
	}
	return out
}

// FileStamp identifies the open file and changes to its permissions, ownership or links.
type FileStamp struct {
	ID, Device, Links uint64
	Mode, UID, GID    uint32
}

// FileRevision identifies a local file and its change time for in-memory
// caches. The file may be nil when stat reports both. On other platforms
// a missing handle returns false. A revision is local to this host.
// The file ID alone can survive metadata updates. It does not establish
// that the contents are unchanged.
func FileRevision(file *os.File, info os.FileInfo) (revision string, stamp FileStamp, ok bool) {
	return fileRevision(file, info)
}

// CurrentFileRevision rechecks the file at a path without leaving the
// caller blocked on a stalled mount. Windows needs an open handle to read
// a file ID. Other platforms can use the ordinary shared stat.
func CurrentFileRevision(ctx context.Context, name string) (string, error) {
	if runtime.GOOS != "windows" {
		info, err := StatContext(ctx, name)
		if err != nil {
			return "", err
		}
		rev, _, _ := FileRevision(nil, info)
		return rev, nil
	}

	type withRevision struct {
		os.FileInfo
		revision string
	}
	info, err := sharedStat(ctx, statCallKey{name: name, revision: true}, func(name string) (os.FileInfo, error) {
		f, err := Open(name)
		if err != nil {
			return nil, err
		}
		defer func() { _ = f.Close() }()
		info, err := f.Stat()
		if err != nil {
			return nil, err
		}
		rev, _, _ := FileRevision(f, info)
		return withRevision{info, rev}, nil
	}, nil)
	if err != nil {
		return "", err
	}
	local, _ := info.(withRevision)
	return local.revision, nil
}

// SameFile is os.SameFile for FileInfo values that may come from this
// package. os.SameFile only compares its own FileInfo type, so it reports
// false for the wrapper Stat, Lstat, and ReadDir return for an encoded name.
func SameFile(a, b os.FileInfo) bool { return os.SameFile(rawInfo(a), rawInfo(b)) }

func rawInfo(info os.FileInfo) os.FileInfo {
	if encoded, ok := info.(encodedFileInfo); ok {
		return encoded.FileInfo
	}
	return info
}

func encodedInfo(info os.FileInfo) os.FileInfo {
	if info == nil {
		return nil
	}
	if raw := info.Name(); Encode(raw) != raw {
		return encodedFileInfo{info}
	}
	return info
}

type encodedFileInfo struct{ fs.FileInfo }

func (i encodedFileInfo) Name() string { return Encode(i.FileInfo.Name()) }

type encodedDirEntry struct{ fs.DirEntry }

func (e encodedDirEntry) Name() string { return Encode(e.DirEntry.Name()) }

func (e encodedDirEntry) Info() (fs.FileInfo, error) {
	info, err := e.DirEntry.Info()
	return encodedInfo(info), err
}
