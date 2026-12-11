package trickplay

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"
)

func TestSidecarEntries(t *testing.T) {
	names := []string{"Movie (2010).mkv", "Movie (2010).trickplay", "Movie (2010)-320-10.bif", "Movie (2010).bif",
		"Movie (2010)-320.bif", "Movie (2010)-extra.bif", "Movie (2010).bif.meta", "Other.trickplay", "Movie (2010)-320-10-1.bif",
		"Movie (2010)-2.mp4", "Movie (2010)-2.bif", "Movie (2010)-2-320.bif"}
	dir := t.TempDir()
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := sidecarEntries("Movie (2010).mkv", entries)
	want := []string{"Movie (2010)-320-10.bif", "Movie (2010)-320.bif", "Movie (2010).bif", "Movie (2010).trickplay"}
	if !slices.Equal(got, want) {
		t.Fatalf("sidecarEntries = %q, want %q", got, want)
	}
	got = sidecarEntries("Movie (2010)-2.mp4", entries)
	if !slices.Equal(got, []string{"Movie (2010)-2-320.bif", "Movie (2010)-2.bif"}) {
		t.Fatalf("second video's previews = %q", got)
	}
}

// bif builds a BIF of frames at the given timestamps and multiplier.
func bif(t *testing.T, multiplier uint32, timestamps []uint32, frames [][]byte) []byte {
	t.Helper()
	var b bytes.Buffer
	b.Write(bifMagic)
	header := make([]byte, bifHeaderSize-len(bifMagic))
	binary.LittleEndian.PutUint32(header[4:], uint32(len(frames)))
	binary.LittleEndian.PutUint32(header[8:], multiplier)
	b.Write(header)
	offset := uint32(bifHeaderSize + (len(frames)+1)*8)
	for i, frame := range frames {
		_ = binary.Write(&b, binary.LittleEndian, [2]uint32{timestamps[i], offset})
		offset += uint32(len(frame))
	}
	_ = binary.Write(&b, binary.LittleEndian, [2]uint32{bifSentinel, offset})
	for _, frame := range frames {
		b.Write(frame)
	}
	return b.Bytes()
}

func jpegOf(t *testing.T, img image.Image) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func solid(w, h int, c color.Color) image.Image {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := range img.Pix {
		img.Pix[i] = 0xFF
	}
	r, g, b, _ := c.RGBA()
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i], img.Pix[i+1], img.Pix[i+2] = uint8(r>>8), uint8(g>>8), uint8(b>>8)
	}
	return img
}

// failingReader fails every read, as a share that has dropped does.
type failingReader struct{}

func (failingReader) ReadAt([]byte, int64) (int, error) { return 0, syscall.EIO }

func TestReadBIFIndex(t *testing.T) {
	t.Run("read error", func(t *testing.T) {
		// Retried, not refused: the file may be fine once the share is back.
		_, _, err := readBIFIndex(failingReader{}, 4096, 10000)
		var invalid *sidecarInvalidError
		if !errors.Is(err, syscall.EIO) || errors.As(err, &invalid) {
			t.Fatalf("err = %v, want EIO", err)
		}
	})
	frame := jpegOf(t, solid(64, 36, color.White))
	frames := [][]byte{frame, frame, frame}
	for _, tc := range []struct {
		name       string
		multiplier uint32
		timestamps []uint32
		intervalMS int
		invalid    bool
	}{
		// Media Preview Generator: the interval as the multiplier, frame indexes.
		{name: "mpg", multiplier: 10000, timestamps: []uint32{0, 1, 2}, intervalMS: 10000},
		// Other writers: multiplier 0 (1000 ms) and seconds.
		{name: "seconds", multiplier: 0, timestamps: []uint32{0, 2, 4}, intervalMS: 2000},
		{name: "uneven", multiplier: 1000, timestamps: []uint32{0, 2, 5}, invalid: true},
		{name: "late start", multiplier: 1000, timestamps: []uint32{10, 12, 14}, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := bif(t, tc.multiplier, tc.timestamps, frames)
			got, interval, err := readBIFIndex(bytes.NewReader(data), int64(len(data)), 10000)
			var invalid *sidecarInvalidError
			if tc.invalid {
				if !errors.As(err, &invalid) {
					t.Fatalf("err = %v, want invalid", err)
				}
				return
			}
			if err != nil || interval != tc.intervalMS || len(got) != 3 || got[2].size != int64(len(frame)) {
				t.Fatalf("frames %v, interval %d, err %v", got, interval, err)
			}
		})
	}
}

// sidecarFixture is a video folder with a video file and a journal-writing
// helper, as Media Preview Generator leaves it.
type sidecarFixture struct {
	dir   string
	video os.FileInfo
}

func newSidecarFixture(t *testing.T) *sidecarFixture {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "Movie.mkv")
	if err := os.WriteFile(path, make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return &sidecarFixture{dir: dir, video: info}
}

func (f *sidecarFixture) write(t *testing.T, name string, data []byte) {
	t.Helper()
	path := filepath.Join(f.dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// journal writes MPG's schema-1 journal for a video of size and mtime.
func (f *sidecarFixture) journal(t *testing.T, name string, size int64, mtime time.Time) {
	f.write(t, name, fmt.Appendf(nil, `{"schema": 1, "source_path": "/media/Movie.mkv", "source_mtime": %d, "source_size": %d,
		"source_fingerprint": [2049, 1234, %d, %d, %d], "publisher": "jellyfin_trickplay", "results_version": 3}`,
		mtime.Unix(), size, size, mtime.UnixNano(), mtime.UnixNano()))
}

// trickplaySheets writes a Jellyfin folder of 10x10 sheets with tiles of
// w x h, the first visible thumbnails bright and the rest black.
func (f *sidecarFixture) trickplaySheets(t *testing.T, w, h, sheets, visible int) {
	t.Helper()
	for s := range sheets {
		img := image.NewRGBA(image.Rect(0, 0, w*10, h*10))
		for cell := range 100 {
			c := color.Color(color.Black)
			if s*100+cell < visible {
				c = color.White
			}
			for y := (cell / 10) * h; y < (cell/10+1)*h; y++ {
				for x := (cell % 10) * w; x < (cell%10+1)*w; x++ {
					img.Set(x, y, c)
				}
			}
		}
		f.write(t, fmt.Sprintf("Movie.trickplay/320 - 10x10/%d.jpg", s), jpegOf(t, img))
	}
}

func (f *sidecarFixture) importFolder(t *testing.T, durationSeconds int) (sidecarSheets, int, error) {
	t.Helper()
	dir, err := openSidecarDir(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dir.Close() }()
	uploads := 0
	sheets, err := importTrickplayFolder(context.Background(), dir, "Movie.trickplay", f.video, durationSeconds, NewRecipe(300, 10),
		func(int, []byte) error { uploads++; return nil })
	return sheets, uploads, err
}

// TestSidecarFingerprintSeesSheetRewrittenInPlace checks that repairing a
// later sheet in place, which leaves its folder's time alone, changes the
// fingerprint, so a refused folder is read again.
func TestSidecarFingerprintSeesSheetRewrittenInPlace(t *testing.T) {
	f := newSidecarFixture(t)
	f.trickplaySheets(t, 320, 180, 2, 150)
	before := sidecarFingerprint(f.dir, []string{"Movie.trickplay"})
	f.write(t, "Movie.trickplay/320 - 10x10/1.jpg", jpegOf(t, solid(3200, 1800, color.White)))
	if after := sidecarFingerprint(f.dir, []string{"Movie.trickplay"}); after == before {
		t.Fatal("a sheet rewritten in place left the fingerprint unchanged")
	}
}

func TestImportTrickplayFolder(t *testing.T) {
	t.Run("portrait tiles at their own width", func(t *testing.T) {
		f := newSidecarFixture(t)
		// MPG scales into 320x240, so a 9:16 video's tiles are 134 wide.
		f.trickplaySheets(t, 134, 240, 2, 150)
		f.journal(t, "Movie.trickplay/320 - 10x10/0.jpg.meta", f.video.Size(), f.video.ModTime())
		sheets, uploads, err := f.importFolder(t, 1500)
		if err != nil {
			t.Fatal(err)
		}
		if uploads != 2 || sheets.width != 134 || sheets.height != 240 || sheets.columns != 10 || sheets.rows != 10 ||
			sheets.count != 150 || sheets.intervalMS != 10000 {
			t.Fatalf("sheets %+v, %d uploads", sheets, uploads)
		}
	})
	t.Run("black end of the video", func(t *testing.T) {
		f := newSidecarFixture(t)
		// 600 s at 10 s is 60 thumbnails; the last 20 show black frames.
		f.trickplaySheets(t, 320, 180, 1, 40)
		if sheets, _, err := f.importFolder(t, 600); err != nil || sheets.count != 60 {
			t.Fatalf("sheets %+v, err %v", sheets, err)
		}
	})
	t.Run("twice the configured interval", func(t *testing.T) {
		f := newSidecarFixture(t)
		f.trickplaySheets(t, 64, 36, 1, 30)
		var invalid *sidecarInvalidError
		if _, uploads, err := f.importFolder(t, 600); !errors.As(err, &invalid) || uploads != 0 {
			t.Fatalf("err %v, %d uploads; want invalid before any upload", err, uploads)
		}
	})
	t.Run("made at another interval", func(t *testing.T) {
		f := newSidecarFixture(t)
		// 480 s made at 5 s is 96 thumbnails, where this server expects 48.
		f.trickplaySheets(t, 320, 180, 1, 96)
		var invalid *sidecarInvalidError
		if _, uploads, err := f.importFolder(t, 480); !errors.As(err, &invalid) || uploads != 0 {
			t.Fatalf("err %v, %d uploads; want invalid before any upload", err, uploads)
		}
	})
	t.Run("journal frame count the video does not fit", func(t *testing.T) {
		// 600 s at 10 s is 60 thumbnails; the journal claims 150, which two
		// sheets would hold.
		f := newSidecarFixture(t)
		f.trickplaySheets(t, 320, 180, 2, 150)
		f.write(t, "Movie.trickplay/320 - 10x10/0.jpg.meta", []byte(`{"schema": 1, "frame_count": 150}`))
		var invalid *sidecarInvalidError
		if _, uploads, err := f.importFolder(t, 600); !errors.As(err, &invalid) || uploads != 0 {
			t.Fatalf("err %v, %d uploads; want invalid before any upload", err, uploads)
		}
	})
	t.Run("sheets padded past their raw pixels", func(t *testing.T) {
		f := newSidecarFixture(t)
		f.trickplaySheets(t, 32, 18, 1, 60)
		sheet := filepath.Join(f.dir, "Movie.trickplay/320 - 10x10/0.jpg")
		data, err := os.ReadFile(sheet)
		if err != nil {
			t.Fatal(err)
		}
		f.write(t, "Movie.trickplay/320 - 10x10/0.jpg", append(data, make([]byte, 320*180*3)...))
		var invalid *sidecarInvalidError
		if _, uploads, err := f.importFolder(t, 600); !errors.As(err, &invalid) || uploads != 0 {
			t.Fatalf("err %v, %d uploads; want invalid before any upload", err, uploads)
		}
	})
	t.Run("an earlier sheet with its image data cut", func(t *testing.T) {
		// Headers and the end marker intact, so only decoding finds it.
		f := newSidecarFixture(t)
		f.trickplaySheets(t, 320, 180, 2, 150)
		sheet := filepath.Join(f.dir, "Movie.trickplay/320 - 10x10/0.jpg")
		data, err := os.ReadFile(sheet)
		if err != nil {
			t.Fatal(err)
		}
		scan := bytes.Index(data, []byte{0xFF, 0xDA})
		if scan < 0 {
			t.Fatal("no scan in the sheet")
		}
		f.write(t, "Movie.trickplay/320 - 10x10/0.jpg", append(data[:scan+20:scan+20], 0xFF, 0xD9))
		var invalid *sidecarInvalidError
		if _, uploads, err := f.importFolder(t, 1500); !errors.As(err, &invalid) {
			t.Fatalf("err %v, %d uploads; want invalid", err, uploads)
		}
	})
	t.Run("a file where the folder belongs", func(t *testing.T) {
		// Invalid, not retried, so a BIF or FFmpeg can take over.
		f := newSidecarFixture(t)
		f.write(t, "Movie.trickplay", []byte("not a folder"))
		var invalid *sidecarInvalidError
		if _, _, err := f.importFolder(t, 600); !errors.As(err, &invalid) {
			t.Fatalf("err = %v, want invalid", err)
		}
	})
	t.Run("journal of another version of the video", func(t *testing.T) {
		f := newSidecarFixture(t)
		f.trickplaySheets(t, 320, 180, 1, 60)
		f.journal(t, "Movie.trickplay/320 - 10x10/0.jpg.meta", f.video.Size()+1, f.video.ModTime())
		if _, _, err := f.importFolder(t, 600); !errors.Is(err, errSidecarStale) {
			t.Fatalf("err = %v, want stale", err)
		}
	})
}

func TestImportBIF(t *testing.T) {
	f := newSidecarFixture(t)
	frame := jpegOf(t, solid(64, 36, color.White))
	timestamps := make([]uint32, 25)
	frames := make([][]byte, 25)
	for i := range frames {
		timestamps[i], frames[i] = uint32(i), frame
	}
	f.write(t, "Movie-64-10.bif", bif(t, 10000, timestamps, frames))
	f.journal(t, "Movie-64-10.bif.meta", f.video.Size(), f.video.ModTime())
	dir, err := openSidecarDir(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dir.Close() }()
	var uploaded [][]byte
	sheets, err := importBIF(context.Background(), dir, "Movie-64-10.bif", 10, f.video, 250, NewRecipe(300, 10),
		func(_ int, data []byte) error { uploaded = append(uploaded, data); return nil })
	if err != nil {
		t.Fatal(err)
	}
	// 64-pixel frames get Silo's grid for their width: 10 columns, 8 rows.
	if len(uploaded) != 1 || sheets.columns != 10 || sheets.rows != 8 || sheets.count != 25 || sheets.width != 64 {
		t.Fatalf("sheets %+v, %d uploads", sheets, len(uploaded))
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(uploaded[0]))
	if err != nil || cfg.Width != 640 || cfg.Height != 288 {
		t.Fatalf("sheet %dx%d, err %v", cfg.Width, cfg.Height, err)
	}
}

func TestDanglingSidecarAllowsFallback(t *testing.T) {
	f := newSidecarFixture(t)
	if err := os.Symlink("missing", filepath.Join(f.dir, "Movie.trickplay")); err != nil {
		t.Skip(err)
	}
	var invalid *sidecarInvalidError
	if _, _, err := f.importFolder(t, 600); !errors.As(err, &invalid) {
		t.Fatalf("dangling link: %v, want invalid", err)
	}
}
