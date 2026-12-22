package keyframes

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/matroska"
)

func TestLoadCachesUntilTheFileChanges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.mkv")
	contents := file(layout{})
	if err := os.WriteFile(path, contents, 0o644); err != nil {
		t.Fatal(err)
	}
	stamp := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	got, err := Load(t.Context(), path)
	wantIndex(t, got, err)

	// An unchanged source shares the cached keyframe slice.
	again, err := Load(t.Context(), path)
	wantIndex(t, again, err)
	if &again.Keyframes[0] != &got.Keyframes[0] {
		t.Fatal("reread the unchanged source")
	}
	// A local change time can also reveal an edit hidden by the mtime.
	damaged := slices.Clone(contents)
	for i := range damaged[:8] {
		damaged[i] = 0
	}
	if err := os.WriteFile(path, damaged, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	if got.File.Revision == "" {
		got, err = Load(t.Context(), path)
		wantIndex(t, got, err)
	}
	// A new modification time always reads the file again.
	later := stamp.Add(time.Hour)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(t.Context(), path); !errors.Is(err, ErrNoIndex) {
		t.Fatalf("err = %v, want ErrNoIndex for the changed file", err)
	}
}

// A library replacement can preserve both size and modification time.
// Reusing the old Cues could make the playlist point at the wrong packets.
func TestLoadIgnoresPreviousIndexAfterReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "movie.mkv")
	stamp := time.Unix(1770000000, 0)
	replace := func(data []byte) {
		t.Helper()
		next := path + ".next"
		if err := os.WriteFile(next, data, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(next, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(next, path); err != nil {
			t.Fatal(err)
		}
	}
	contents := file(layout{})
	replace(contents)
	idx, err := Load(t.Context(), path)
	wantIndex(t, idx, err)
	if idx.File.Revision == "" {
		t.Skip("filesystem exposes no revision for same-size replacements")
	}
	replace(make([]byte, len(contents)))
	if _, err := Load(t.Context(), path); !errors.Is(err, ErrNoIndex) {
		t.Fatalf("replaced file reused old cues: %v", err)
	}
	Reject(idx.File)
	replace(contents)
	idx, err = Load(t.Context(), path)
	wantIndex(t, idx, err)
}

func TestLoadReportsOtherFilesAsUnindexed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.mp4")
	if err := os.WriteFile(path, []byte("\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isomiso2"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(t.Context(), path); !errors.Is(err, ErrNoIndex) {
		t.Fatalf("err = %v, want ErrNoIndex", err)
	}
	if _, err := Load(t.Context(), filepath.Join(t.TempDir(), "missing.mkv")); err == nil || errors.Is(err, ErrNoIndex) {
		t.Fatalf("missing file err = %v, want a read error", err)
	}
}

type readerAtFunc func(p []byte, off int64) (int, error)

func (f readerAtFunc) ReadAt(p []byte, off int64) (int, error) { return f(p, off) }

// A relayed read cut mid-transfer fails with an end-of-file error inside a
// path error. That is a failed read, not a file too short to be Matroska: it
// stays transient, so Load does not cache it as a lasting missing index.
func TestACutReadIsNotAShortFile(t *testing.T) {
	cut := readerAtFunc(func([]byte, int64) (int, error) {
		return 0, &fs.PathError{Op: "read", Path: "source", Err: io.ErrUnexpectedEOF}
	})
	if _, err := readPlanIndex(t.Context(), cut, 1<<20); err == nil || !transient(err) {
		t.Fatalf("err = %v, want the read error", err)
	}
	// The same for a read that delivered part of a header before it failed.
	partial := readerAtFunc(func(p []byte, _ int64) (int, error) {
		return copy(p, []byte{0x1A, 0x45}), &fs.PathError{Op: "read", Path: "source", Err: io.EOF}
	})
	if _, err := readPlanIndex(t.Context(), partial, 1<<20); err == nil || !transient(err) {
		t.Fatalf("partial read err = %v, want the read error", err)
	}
	// And for a read that fails inside the segment, after both headers.
	ebml := el(idEBML)
	data := append(ebml, el(idSegment, make([]byte, 64))...)
	inSegment := readerAtFunc(func(p []byte, off int64) (int, error) {
		if off > int64(len(ebml)) {
			return 0, &fs.PathError{Op: "read", Path: "source", Err: io.EOF}
		}
		return bytes.NewReader(data).ReadAt(p, off)
	})
	if _, err := readPlanIndex(t.Context(), inSegment, int64(len(data))); err == nil || !transient(err) {
		t.Fatalf("segment read err = %v, want the read error", err)
	}
}

// The first Load returns the index, video end included, so the first
// playback of a file can plan from it (#2453).
func TestLoadReturnsTheIndexTheFirstTime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "b.mkv")
	if err := os.WriteFile(path, file(layout{}), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := Load(t.Context(), path)
	wantIndex(t, got, err)
	if got.VideoEnd <= got.Keyframes[len(got.Keyframes)-1] {
		t.Fatalf("VideoEnd = %v, want it after the last keyframe", got.VideoEnd)
	}
}

// A file a playback rejected isn't planned from again until it changes.
func TestRejectHoldsUntilTheFileChanges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rejected.mkv")
	if err := os.WriteFile(path, file(layout{}), 0o644); err != nil {
		t.Fatal(err)
	}
	stamp := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	got, err := Load(t.Context(), path)
	wantIndex(t, got, err)

	Reject(got.File)
	if _, err := Load(t.Context(), path); !errors.Is(err, ErrIncompleteIndex) || !errors.Is(err, ErrNoIndex) {
		t.Fatalf("after Reject err = %v, want ErrIncompleteIndex (an ErrNoIndex)", err)
	}

	// A Load that read the file before the Reject and stores after it
	// doesn't undo it.
	if _, err := storeFirst(got.File, got, nil); !errors.Is(err, ErrIncompleteIndex) {
		t.Fatalf("a late load's store err = %v, want the rejection kept", err)
	}

	// Evicting the results doesn't forget the rejection.
	for i := range maxCachedFiles + 1 {
		storeFirst(Version{Path: filepath.Join("evict", strconv.Itoa(i))}, Index{}, ErrNoIndex)
	}
	if _, err := Load(t.Context(), path); !errors.Is(err, ErrIncompleteIndex) {
		t.Fatalf("after evictions err = %v, want the rejection kept", err)
	}

	later := stamp.Add(time.Hour)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	rejected := got.File
	got, err = Load(t.Context(), path)
	wantIndex(t, got, err)

	// A late rejection of the old version, from a playback that read the
	// file before it changed, leaves the new version alone.
	Reject(rejected)
	got, err = Load(t.Context(), path)
	wantIndex(t, got, err)
}

type fakeFileInfo struct {
	name    string
	size    int64
	modTime time.Time
}

func (i fakeFileInfo) Name() string       { return i.name }
func (i fakeFileInfo) Size() int64        { return i.size }
func (i fakeFileInfo) Mode() fs.FileMode  { return 0o644 }
func (i fakeFileInfo) ModTime() time.Time { return i.modTime }
func (i fakeFileInfo) IsDir() bool        { return false }
func (i fakeFileInfo) Sys() any           { return nil }

type fakeSourceReader struct {
	r    io.ReaderAt
	info fakeFileInfo
}

func (r *fakeSourceReader) ReadAt(p []byte, off int64) (int, error) { return r.r.ReadAt(p, off) }
func (r *fakeSourceReader) Close() error                            { return nil }
func (r *fakeSourceReader) Stat() (os.FileInfo, error)              { return r.info, nil }

type fakeRelayedSources struct {
	prefix string
	open   func(ctx context.Context, name string) (fspath.Reader, error)
}

func (s fakeRelayedSources) Owns(name string) bool { return strings.HasPrefix(name, s.prefix) }
func (s fakeRelayedSources) Stat(ctx context.Context, name string) (os.FileInfo, error) {
	r, err := s.open(ctx, name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	return r.Stat()
}
func (s fakeRelayedSources) OpenReader(ctx context.Context, name string) (fspath.Reader, error) {
	return s.open(ctx, name)
}
func (s fakeRelayedSources) GuardArgs(_ bool, args []string) []string { return args }
func (s fakeRelayedSources) Redact(str string) string                 { return str }

// Canceling ctx mid-walk must abort Load promptly even on a reader that does
// not itself check ctx (such as a local *os.File), and must not cache ErrNoIndex
// for that file version.
func TestLoadCancelsMidWalkWithoutCaching(t *testing.T) {
	data := file(layout{})
	stamp := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)

	t.Run("during element walk", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		var reads int
		const cancelOnRead = 4
		active := true
		fspath.RegisterRelayedSources(fakeRelayedSources{
			prefix: "test-cancel-walk://",
			open: func(_ context.Context, name string) (fspath.Reader, error) {
				br := bytes.NewReader(data)
				return &fakeSourceReader{
					info: fakeFileInfo{name: name, size: int64(len(data)), modTime: stamp},
					r: readerAtFunc(func(p []byte, off int64) (int, error) {
						reads++
						if active && reads == cancelOnRead {
							cancel()
						}
						return br.ReadAt(p, off)
					}),
				}, nil
			},
		})
		t.Cleanup(func() { fspath.RegisterRelayedSources(nil) })

		// A path of its own per run, so -count=N doesn't hit the index
		// the retry below cached.
		path := "test-cancel-walk://" + t.TempDir() + "/movie.mkv"
		_, err := Load(ctx, path)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v (reads=%d), want context.Canceled", err, reads)
		}
		if errors.Is(err, ErrNoIndex) {
			t.Fatalf("canceled Load returned ErrNoIndex: %v", err)
		}
		if reads != cancelOnRead {
			t.Fatalf("reads = %d, want Load to stop after read %d", reads, cancelOnRead)
		}

		// Cancellation is transient and must not poison the cache.
		active = false
		got, err := Load(t.Context(), path)
		wantIndex(t, got, err)
	})

	t.Run("during cues parse", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		// Cues sit at the end of file(layout{}); cancel as soon as their
		// payload is read, so Load must stop at its next read.
		cuesOff := int64(bytes.LastIndex(data, []byte{0x1C, 0x53, 0xBB, 0x6B}))
		if cuesOff < 0 {
			t.Fatal("fixture missing Cues")
		}
		var reads, readsAtCancel int
		active := true
		fspath.RegisterRelayedSources(fakeRelayedSources{
			prefix: "test-cancel-cues://",
			open: func(_ context.Context, name string) (fspath.Reader, error) {
				br := bytes.NewReader(data)
				return &fakeSourceReader{
					info: fakeFileInfo{name: name, size: int64(len(data)), modTime: stamp},
					r: readerAtFunc(func(p []byte, off int64) (int, error) {
						reads++
						n, err := br.ReadAt(p, off)
						if active && off > cuesOff {
							readsAtCancel = reads
							cancel()
						}
						return n, err
					}),
				}, nil
			},
		})
		t.Cleanup(func() { fspath.RegisterRelayedSources(nil) })

		// A path of its own per run, so -count=N doesn't hit the index
		// the retry below cached.
		path := "test-cancel-cues://" + t.TempDir() + "/movie.mkv"
		_, err := Load(ctx, path)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v (reads=%d, atCancel=%d), want context.Canceled", err, reads, readsAtCancel)
		}
		if reads != readsAtCancel {
			t.Fatalf("reads = %d after cancel at read %d, want no reads after Cues cancel", reads, readsAtCancel)
		}

		active = false
		got, err := Load(t.Context(), path)
		wantIndex(t, got, err)
	})
}

// HEVCKeyframeIsIDR must reject a BlockGroup padded with tiny Void elements
// instead of reading unbounded element headers.
func TestHEVCKeyframeIsIDRRejectsPaddedBlockGroup(t *testing.T) {
	hvcc := make([]byte, 23)
	hvcc[0] = 1    // configurationVersion
	hvcc[21] = 0x3 // lengthSizeMinusOne = 3 (4-byte NAL length)
	hevcTracks := el(idTracks, el(idTrackEntry,
		uintEl(idTrackNumber, videoTrack),
		uintEl(idTrackType, trackTypeVideo),
		el(matroska.IDCodecID, []byte("V_MPEGH/ISO/HEVC")),
		el(matroska.IDCodecPrivate, hvcc),
	))

	// Keep this fixture on the sampled path so only HEVCKeyframeIsIDR's
	// cueBlockData reads the padded BlockGroup in cluster 2.
	var ts [2]byte
	paddedGroup := el(idBlockGroup,
		bytes.Repeat([]byte{byte(idVoid), 0x80}, 500),
		el(idBlock, []byte{0x80 | byte(videoTrack)}, ts[:], []byte{0}, []byte{0, 0, 0, 2, hevcIDRNoLP << 1, 0x01}),
	)
	var clusters [][]byte
	var relOffsets []uint64
	for c := range 10 {
		tsEl := uintEl(idClusterTimestamp, uint64(c)*4000)
		blk := block(videoTrack, 0, true)
		if c == 2 {
			blk = paddedGroup
		}
		clusters = append(clusters, el(idCluster, tsEl, blk))
		relOffsets = append(relOffsets, uint64(len(tsEl)))
	}
	head := slices.Concat(info, hevcTracks)
	buildCues := func(positions []uint64) []byte {
		var points [][]byte
		for c := range 10 {
			points = append(points, el(idCuePoint, uintEl(idCueTime, uint64(c)*4000),
				el(idCueTrackPos,
					uintEl(idCueTrack, videoTrack),
					uintEl(idCueClusterPosition, positions[c]),
					uintEl(matroska.IDCueRelativePosition, relOffsets[c]))))
		}
		return el(idCues, points...)
	}
	positions := make([]uint64, 10)
	pos := uint64(len(head) + len(buildCues(positions)))
	for c, cl := range clusters {
		positions[c] = pos
		pos += uint64(len(cl))
	}
	padding := el(idVoid, make([]byte, compactCueBytes))
	data := slices.Concat(ebmlHeader, el(idSegment, head, buildCues(positions), slices.Concat(clusters...), padding))
	stamp := time.Date(2026, 4, 2, 0, 0, 0, 0, time.UTC)

	var reads, maxReads int
	fspath.RegisterRelayedSources(fakeRelayedSources{
		prefix: "test-hevc-pad://",
		open: func(_ context.Context, name string) (fspath.Reader, error) {
			br := bytes.NewReader(data)
			return &fakeSourceReader{
				info: fakeFileInfo{name: name, size: int64(len(data)), modTime: stamp},
				r: readerAtFunc(func(p []byte, off int64) (int, error) {
					reads++
					if maxReads > 0 && reads > maxReads {
						return 0, errReadLimitExceeded
					}
					return br.ReadAt(p, off)
				}),
			}, nil
		},
	})
	t.Cleanup(func() { fspath.RegisterRelayedSources(nil) })

	idx, err := Load(t.Context(), "test-hevc-pad://hevc.mkv")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	reads, maxReads = 0, 250
	if _, err := idx.HEVCKeyframeIsIDR(t.Context(), 2); !errors.Is(err, ErrNoHEVCBlock) {
		t.Fatalf("HEVCKeyframeIsIDR(2) err = %v (reads=%d), want ErrNoHEVCBlock", err, reads)
	}
	if reads > 150 {
		t.Fatalf("reads = %d, want bounded BlockGroup scan in cueBlockData", reads)
	}
}
