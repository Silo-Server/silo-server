package scanbench

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/matroska"
)

// clipKind names one generated video. Each stands for a reason real files
// need FFprobe, or don't (found in a sample of real files).
type clipKind string

const (
	clipPlain        clipKind = "plain.mkv"         // the Go reader settles it
	clipOpenChapters clipKind = "open-chapters.mkv" // chapters without an end time
	clipShortAudio   clipKind = "short-audio.mkv"   // audio ends well before the video
	clipLargeTail    clipKind = "large-tail.mkv"    // last seconds exceed the Go reader's limit
	clipMP4          clipKind = "faststart.mp4"
	clipMP4Late      clipKind = "late-index.mp4" // index after the media
	clipAVI          clipKind = "clip.avi"
	clipTS           clipKind = "clip.ts"
	clipTheme        clipKind = "theme.mp3" // a show's theme song, never picked for a video
)

func (k clipKind) ext() string { return filepath.Ext(string(k)) }

// clipShares is the mix in a library. About a quarter of MKV files need no
// FFprobe, as in the sampled library.
var clipShares = []struct {
	kind  clipKind
	share float64
}{
	{clipPlain, 0.24}, {clipOpenChapters, 0.31}, {clipShortAudio, 0.18}, {clipLargeTail, 0.13},
	{clipMP4, 0.07}, {clipMP4Late, 0.03}, {clipAVI, 0.02}, {clipTS, 0.02},
}

// clipSet knows the folder with one encoded clip of each kind, and holds the
// artwork images.
type clipSet struct {
	dir    string
	images map[string][]byte
}

func (c *clipSet) pick(r *rand.Rand, largeTails bool) clipKind {
	at := r.Float64()
	for _, s := range clipShares {
		if at < s.share {
			if s.kind == clipLargeTail && !largeTails {
				return clipOpenChapters
			}
			return s.kind
		}
		at -= s.share
	}
	return clipPlain
}

// loadClips encodes the clips into dir, or reads the ones already there. A
// comparison must use one directory: two FFmpeg builds encode differently.
func loadClips(ctx context.Context, ffmpegPath, dir string) (*clipSet, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	// Whoever comes first encodes them, and the others wait.
	lock, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // Benchmark directory chosen by the operator.
	if err != nil {
		return nil, err
	}
	defer func() { _ = lock.Close() }()
	if err := waitForLock(ctx, lock, syscall.LOCK_EX, 10*time.Minute); err != nil {
		return nil, fmt.Errorf("wait for the clips in %s: %w", dir, err)
	}
	kinds := []clipKind{clipTheme}
	for _, s := range clipShares {
		kinds = append(kinds, s.kind)
	}
	var encodes errgroup.Group
	for _, kind := range kinds {
		encodes.Go(func() error {
			path := filepath.Join(dir, string(kind))
			if _, err := os.Stat(path); err == nil {
				return nil
			}
			return encodeClip(ctx, ffmpegPath, kind, path)
		})
	}
	if err := encodes.Wait(); err != nil {
		return nil, err
	}
	return &clipSet{dir: dir, images: map[string][]byte{"poster": benchJPEG(300, 450), "fanart": benchJPEG(640, 360)}}, nil
}

func encodeClip(ctx context.Context, ffmpegPath string, kind clipKind, path string) error {
	chapters := path + ".chapters"
	if err := os.WriteFile(chapters, []byte(";FFMETADATA1\n[CHAPTER]\nTIMEBASE=1/1000\nSTART=0\nEND=3000\ntitle=One\n"+
		"[CHAPTER]\nTIMEBASE=1/1000\nSTART=3000\nEND=6000\ntitle=Two\n"), 0o600); err != nil {
		return err
	}
	defer func() { _ = os.Remove(chapters) }()
	seconds, audioSeconds, size := "6", "6", "1280x720"
	video := []string{"-c:v", "libx264", "-preset", "veryfast", "-crf", "38", "-g", "24", "-pix_fmt", "yuv420p"}
	audio := []string{"-c:a", "aac", "-b:a", "64k", "-ac", "2"}
	switch kind {
	case clipShortAudio:
		audioSeconds = "5.2"
		audio = []string{"-c:a", "ac3", "-b:a", "192k", "-ac", "6"}
	case clipLargeTail:
		seconds, audioSeconds, size = "8", "8", "1920x1080"
		video = []string{"-c:v", "libx264", "-preset", "ultrafast", "-b:v", "16M", "-minrate", "16M", "-maxrate", "16M", "-bufsize", "4M",
			"-nal-hrd", "cbr", "-g", "24", "-pix_fmt", "yuv420p"}
	case clipAVI:
		video = []string{"-c:v", "mpeg4", "-q:v", "12", "-g", "24"}
		audio = []string{"-c:a", "libmp3lame", "-b:a", "128k"}
	case clipTS:
		audio = []string{"-c:a", "ac3", "-b:a", "192k"}
	}
	args := []string{
		"-y", "-nostdin", "-hide_banner", "-loglevel", "error", "-fflags", "+bitexact",
		"-f", "lavfi", "-i", "testsrc2=size=" + size + ":rate=24:duration=" + seconds,
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=" + audioSeconds,
		"-i", chapters, "-map", "0:v", "-map", "1:a", "-metadata:s:a:0", "language=eng",
	}
	args = append(append(args, video...), audio...)
	if kind == clipTheme {
		args = []string{"-y", "-nostdin", "-hide_banner", "-loglevel", "error", "-fflags", "+bitexact",
			"-f", "lavfi", "-i", "sine=frequency=330:sample_rate=44100:duration=20", "-c:a", "libmp3lame", "-b:a", "128k"}
	}
	switch kind.ext() {
	case ".mkv":
		// The checksums would no longer fit once openChapters edits an element.
		args = append(args, "-map_chapters", "2", "-write_crc32", "0")
	case ".mp4":
		args = append(args, "-map_chapters", "2")
		if kind == clipMP4 {
			args = append(args, "-movflags", "+faststart")
		}
	}
	temp := path + ".tmp" + kind.ext()
	// Not fspath.CommandContext: it refuses the chapters file's format.
	out, err := exec.CommandContext(ctx, ffmpegPath, append(args, temp)...).CombinedOutput() //nolint:gosec // Binary named by the operator.
	if err != nil {
		return fmt.Errorf("encode %s with %s: %w: %s", kind, ffmpegPath, err, strings.TrimSpace(string(out)))
	}
	if kind == clipOpenChapters {
		if err := openChapters(temp); err != nil {
			return err
		}
	}
	return os.Rename(temp, path)
}

// openChapters hides every ChapterTimeEnd in a Matroska file, which FFmpeg
// always writes and other muxers often leave out.
func openChapters(path string) error {
	const (
		idChapters   = 0x1043A770
		idEdition    = 0x45B9
		idAtom       = 0xB6
		idTimeEnd    = 0x92
		wantChapters = 2
	)
	data, err := os.ReadFile(path) //nolint:gosec // Clip the harness just encoded.
	if err != nil {
		return err
	}
	hidden := 0
	var walk func(from, to int64) error
	walk = func(from, to int64) error {
		for from < to {
			id, size, header, err := matroska.ReadElementHeader(bytes.NewReader(data), from)
			if err != nil {
				return err
			}
			if size < 0 || from+header+size > to {
				return errors.New("unexpected element size")
			}
			switch id {
			case matroska.IDSegment, idChapters, idEdition, idAtom:
				if err := walk(from+header, from+header+size); err != nil {
					return err
				}
			case idTimeEnd:
				data[from] = matroska.IDVoid // Both IDs take one byte.
				hidden++
			}
			from += header + size
		}
		return nil
	}
	if err := walk(0, int64(len(data))); err != nil {
		return fmt.Errorf("edit chapters: %w", err)
	}
	if hidden != wantChapters {
		return fmt.Errorf("hid %d chapter ends, want %d", hidden, wantChapters)
	}
	return os.WriteFile(path, data, 0o600) //nolint:gosec // Clip the harness just encoded.
}

// write stores a copy with its own content hash and size, so no two files of a
// library look like the same file moved.
func (c *clipSet) write(kind clipKind, path string, uid uint64) error {
	f, size, err := c.copyTo(kind, path)
	if err != nil {
		return err
	}
	return errors.Join(makeUnique(f, size, kind, uid), f.Close())
}

// shareUnit is the block size of common file systems. One with larger blocks
// copies the clips whole.
const shareUnit = 4096

// copyTo leaves the copying of the middle to the kernel. A file system that can
// share blocks between files then stores a library of a million clips in a few
// GB. The start and the end, which makeUnique changes, are written as blocks of
// their own: changing a shared block makes XFS reserve 128 KB for it, and taking
// back a million of those blocks everybody else on the disk.
func (c *clipSet) copyTo(kind clipKind, path string) (*os.File, int64, error) {
	src, err := os.Open(filepath.Join(c.dir, string(kind)))
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = src.Close() }()
	info, err := src.Stat()
	if err != nil {
		return nil, 0, err
	}
	dst, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // Path generated by the harness.
	if err != nil {
		return nil, 0, err
	}
	size := info.Size()
	middle := max(size/shareUnit-1, 0) * shareUnit // after the first unit, without the last part
	for _, part := range []struct {
		length int64
		shared bool
	}{{min(size, shareUnit), false}, {middle, true}, {max(size-shareUnit-middle, 0), false}} {
		var to io.Writer = dst
		if !part.shared {
			to = struct{ io.Writer }{dst} // Hides the file, so that Go copies through memory.
		}
		if _, err := io.CopyN(to, src, part.length); err != nil {
			return nil, 0, errors.Join(err, dst.Close())
		}
	}
	return dst, size, nil
}

// makeUnique appends bytes that decoders skip to a copy of size bytes.
func makeUnique(f *os.File, size int64, kind clipKind, uid uint64) error {
	pad := make([]byte, 8+int(uid%4096))
	binary.BigEndian.PutUint64(pad, uid)
	var tail []byte
	switch kind.ext() {
	case ".mkv":
		return makeUniqueMKV(f, size, pad)
	case ".mp3":
		tail = pad
	case ".mp4":
		tail = binary.BigEndian.AppendUint32(nil, uint32(8+len(pad))) //nolint:gosec // At most a few KB.
		tail = append(append(tail, "free"...), pad...)
	case ".avi":
		if len(pad)%2 == 1 {
			pad = pad[:len(pad)-1]
		}
		tail = append(binary.LittleEndian.AppendUint32([]byte("JUNK"), uint32(len(pad))), pad...) //nolint:gosec // At most a few KB.
	case ".ts":
		for i := range 1 + uid%16 {
			// A null packet: decoders skip it.
			packet := append([]byte{0x47, 0x1F, 0xFF, 0x10}, bytes.Repeat([]byte{0xFF}, 184)...)
			if i == 0 {
				binary.BigEndian.PutUint64(packet[4:], uid)
			}
			tail = append(tail, packet...)
		}
	default:
		return fmt.Errorf("no way to make %s unique", kind)
	}
	_, err := f.WriteAt(tail, size)
	return err
}

// makeUniqueMKV puts the padding in a Void element inside the Segment, which
// must end at the end of the file and have an eight-byte size, as FFmpeg
// writes it. Seek and cue offsets stay valid because they are relative to the
// Segment's data.
func makeUniqueMKV(f *os.File, size int64, pad []byte) error {
	id, headerSize, header, err := matroska.ReadElementHeader(f, 0)
	if err != nil || id != matroska.IDEBML || headerSize < 0 {
		return errors.Join(errors.New("clip has no EBML header"), err)
	}
	const (
		sizeMarker = 1 << 56 // an eight-byte EBML size
		sizeBytes  = 8
		voidHeader = 1 + sizeBytes
		segmentID  = 4
	)
	segmentAt := header + headerSize
	id, segmentSize, segmentHeader, err := matroska.ReadElementHeader(f, segmentAt)
	if err != nil {
		return err
	}
	if id != matroska.IDSegment || segmentHeader != segmentID+sizeBytes || segmentAt+segmentHeader+segmentSize != size {
		return errors.New("clip must have one Segment with an eight-byte size, ending at the end of the file")
	}
	encoded := func(n int64) []byte {
		return binary.BigEndian.AppendUint64(nil, sizeMarker|uint64(n)) //nolint:gosec // Clip sizes are far below 2^56.
	}
	if _, err := f.WriteAt(encoded(segmentSize+voidHeader+int64(len(pad))), segmentAt+segmentID); err != nil {
		return err
	}
	_, err = f.WriteAt(slices.Concat([]byte{matroska.IDVoid}, encoded(int64(len(pad))), pad), size)
	return err
}

// image returns an artwork file with its own content hash. Bytes after a
// JPEG's end marker are ignored by decoders.
func (c *clipSet) image(name string, parts ...any) []byte {
	return fmt.Append(bytes.Clone(c.images[name]), parts...)
}

func benchJPEG(width, height int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	r := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // Deterministic test data.
	for y := range height {
		for x := range width {
			img.SetRGBA(x, y, color.RGBA{
				R: uint8(x * 255 / width),  //nolint:gosec // Below 256.
				G: uint8(y * 255 / height), //nolint:gosec // Below 256.
				B: uint8(r.IntN(64)),       //nolint:gosec // Below 256.
				A: 255,
			})
		}
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, img, &jpeg.Options{Quality: 70}); err != nil {
		panic(err) // Writing to memory cannot fail.
	}
	return out.Bytes()
}

// GenerateBaseClip encodes a 5-second 1080p H.264/AAC clip for probe benchmarks.
func GenerateBaseClip(ctx context.Context, ffmpegPath, outPath string) error {
	if ffmpegPath == "" {
		ffmpegPath = defaultFFmpeg
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o750); err != nil {
		return err
	}
	args := []string{
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=size=1920x1080:rate=24000/1001:duration=5",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=5:sample_rate=48000",
		"-c:v", "libx264", "-preset", "ultrafast", "-crf", "32", "-pix_fmt", "yuv420p", "-g", "24",
		"-c:a", "aac", "-b:a", "96k",
		outPath,
	}
	cmd := fspath.CommandContext(ctx, ffmpegPath, args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("generate base clip via %s: %w: %s", ffmpegPath, err, strings.TrimSpace(string(out)))
	}
	return nil
}
