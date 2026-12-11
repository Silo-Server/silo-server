package trickplay

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"io"
	"io/fs"
	"math"
	"path"
	"slices"
	"strconv"
	"strings"
)

// sidecarSheets is what an imported sidecar publishes; its sheets were
// handed to the upload callback in order.
type sidecarSheets struct {
	source            string
	width, height     int
	columns, rows     int
	intervalMS, count int
	sheetBytes        []int
}

// uploadFunc stores sheet index of the attempt's revision.
// The caller reuses the JPEG buffer once upload returns.
type uploadFunc func(index int, jpegData []byte) error

// importTrickplayFolder imports the Jellyfin folder name: the resolution
// folder whose width is closest to the recipe's, its sheets copied as they
// are, after the last one (checked first, so a folder made at another
// interval is refused before anything is stored) shows they fit the video
// (trickplayThumbnails).
func importTrickplayFolder(ctx context.Context, dir *sidecarDir, name string, video fs.FileInfo, durationSeconds int, recipe Recipe, upload uploadFunc) (sidecarSheets, error) {
	res, err := pickResolution(dir, name, recipe)
	if err != nil {
		return sidecarSheets{}, err
	}
	sub := path.Join(name, res.name)
	resDir, err := dir.sub(sub)
	if err != nil {
		return sidecarSheets{}, sidecarReadError(sub, err)
	}
	defer func() { _ = resDir.Close() }()
	meta, err := readJournal(resDir, "0.jpg"+journalSuffix, video)
	if err != nil {
		return sidecarSheets{}, err
	}
	if meta.checked && !meta.matches {
		return sidecarSheets{}, errSidecarStale
	}
	sheetCount, err := countSheets(resDir, sub)
	if err != nil {
		return sidecarSheets{}, err
	}
	sheetFile := func(i int) string { return strconv.Itoa(i) + ".jpg" }
	sheetName := func(i int) string { return path.Join(sub, sheetFile(i)) }
	last, err := resDir.readFile(sheetFile(sheetCount-1), maxSheetFileBytes)
	if err != nil {
		return sidecarSheets{}, sidecarReadError(sheetName(sheetCount-1), err)
	}
	geometry, lastImg, err := checkSheet(last, res)
	if err != nil {
		return sidecarSheets{}, invalidSidecar("%s: %v", sheetName(sheetCount-1), err)
	}
	intervalMS := cmp.Or(meta.intervalMS, recipe.IntervalMS)
	count, err := trickplayThumbnails(sub, lastImg, res, geometry, sheetCount, durationSeconds, intervalMS, meta.frameCount)
	if err != nil {
		return sidecarSheets{}, err
	}

	out := sidecarSheets{source: SourceTrickplay, width: geometry.tileW, height: geometry.tileH, columns: res.columns, rows: res.rows,
		intervalMS: intervalMS, count: count}
	pixels := int64(sheetCount) * int64(geometry.sheetW) * int64(geometry.sheetH)
	if pixels > maxSidecarPixels {
		return sidecarSheets{}, invalidSidecar("%s holds %d pixels of sheets, more than %d", sub, pixels, maxSidecarPixels)
	}
	// Sheets are stored as they are, so they may take no more than their
	// pixels as raw RGB, which no JPEG of video frames reaches.
	budget := pixels * 3
	var total int64
	for i := range sheetCount {
		if err := ctx.Err(); err != nil {
			return sidecarSheets{}, err
		}
		data := last
		if i < sheetCount-1 {
			if data, err = resDir.readFile(sheetFile(i), maxSheetFileBytes); err != nil {
				return sidecarSheets{}, sidecarReadError(sheetName(i), err)
			}
			g, _, err := checkSheet(data, res)
			if err != nil {
				return sidecarSheets{}, invalidSidecar("%s: %v", sheetName(i), err)
			}
			if g != geometry {
				return sidecarSheets{}, invalidSidecar("%s is %dx%d where the last sheet is %dx%d", sheetName(i), g.sheetW, g.sheetH, geometry.sheetW, geometry.sheetH)
			}
		}
		if total += int64(len(data)); total > budget {
			return sidecarSheets{}, invalidSidecar("%s holds more than %d bytes of sheets", sub, budget)
		}
		if err := upload(i, data); err != nil {
			return sidecarSheets{}, err
		}
		out.sheetBytes = append(out.sheetBytes, len(data))
	}
	return out, nil
}

// pickResolution picks the resolution folder of the Jellyfin folder name
// whose width is closest to the recipe's, among those whose sheets fit
// maxSheetWidth.
func pickResolution(dir *sidecarDir, name string, recipe Recipe) (trickplayResolution, error) {
	names, err := dir.readDirNames(name)
	if err != nil {
		return trickplayResolution{}, sidecarReadError(name, err)
	}
	var resolutions []trickplayResolution
	for _, n := range names {
		if res, ok := parseResolutionName(n); ok && res.width*res.columns <= maxSheetWidth {
			resolutions = append(resolutions, res)
		}
	}
	if len(resolutions) == 0 {
		return trickplayResolution{}, invalidSidecar("%s has no resolution folder within %d pixels a sheet", name, maxSheetWidth)
	}
	byWidth := closestWidth(recipe.Width)
	return slices.MinFunc(resolutions, func(a, b trickplayResolution) int { return byWidth(a.width, b.width) }), nil
}

// countSheets counts the <n>.jpg sheets of a resolution folder, which must
// be numbered from 0 without a gap. sub names the folder in errors.
func countSheets(resDir *sidecarDir, sub string) (int, error) {
	files, err := resDir.readDirNames(".")
	if err != nil {
		return 0, sidecarReadError(sub, err)
	}
	indexes := map[int]bool{}
	for _, f := range files {
		if index, ok := strings.CutSuffix(f, ".jpg"); ok {
			if n, err := strconv.Atoi(index); err == nil && strconv.Itoa(n) == index {
				indexes[n] = true
			}
		}
	}
	count := len(indexes)
	if count == 0 || count > maxSidecarSheets {
		return 0, invalidSidecar("%s has %d sheets", sub, count)
	}
	for i := range count {
		if !indexes[i] {
			return 0, invalidSidecar("%s has no sheet %d.jpg among its %d sheets", sub, i, count)
		}
	}
	return count, nil
}

// trickplayThumbnails is how many thumbnails a Jellyfin folder holds. The
// layout records neither that nor the interval, so the count is the
// journal's frame_count when it has one, else what the video's duration
// needs at intervalMS, and the folder must fit it: its sheet count within
// one of what the count needs, and the thumbnails visible on its last sheet,
// whose unused cells are black, no more than two over the count and no fewer
// than two thirds of it for more than 15 thumbnails. A dark ending can
// hide real frames, so this catches only large interval mismatches.
func trickplayThumbnails(sub string, last image.Image, res trickplayResolution, g sheetGeometry, sheetCount, durationSeconds, intervalMS, frameCount int) (int, error) {
	perSheet := res.columns * res.rows
	count := max(1, int(math.Ceil(float64(durationSeconds)*1000/float64(intervalMS))))
	if frameCount > 0 {
		// A journal's frame count must fit the video, as a BIF's must.
		if !fitsDuration(frameCount, count) {
			return 0, invalidSidecar("%s has %d frames where a %d s video at %d ms a thumbnail needs %d", sub, frameCount, durationSeconds, intervalMS, count)
		}
		count = frameCount
	}
	expected := (count + perSheet - 1) / perSheet
	if diff := sheetCount - expected; diff > 1 || diff < -1 || (frameCount > 0 && diff != 0) {
		return 0, invalidSidecar("%s has %d sheets where a %d s video at %d ms a thumbnail needs %d", sub, sheetCount, durationSeconds, intervalMS, expected)
	}
	if frameCount > 0 {
		return count, nil
	}
	visible := (sheetCount-1)*perSheet + lastVisibleCell(last, res.columns, res.rows, g.tileW, g.tileH)
	if visible > count+2 || (count > 15 && visible*3 < count*2) {
		return 0, invalidSidecar("%s shows %d thumbnails where %d s at %d ms a thumbnail makes %d; its interval differs from this server's",
			sub, visible, durationSeconds, intervalMS, count)
	}
	return min(max(count, (sheetCount-1)*perSheet+1), sheetCount*perSheet), nil
}

// fitsDuration reports whether a sidecar's frame count is within 5%, or two
// frames, of the count the video's duration gives.
func fitsDuration(frames, expected int) bool {
	tolerance := max(2, expected/20)
	return frames-expected <= tolerance && expected-frames <= tolerance
}

type sheetGeometry struct{ sheetW, sheetH, tileW, tileH int }

// checkSheet reads and decodes a Jellyfin sheet: a complete JPEG whose size
// divides into the resolution's grid, with tiles no wider than the folder's
// width (narrower for a portrait video) and a sheet every client loads.
func checkSheet(data []byte, res trickplayResolution) (sheetGeometry, image.Image, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return sheetGeometry{}, nil, err
	}
	if format != "jpeg" {
		return sheetGeometry{}, nil, errors.New("not a JPEG")
	}
	if !bytes.HasSuffix(bytes.TrimRight(data, "\x00"), []byte{0xFF, 0xD9}) {
		return sheetGeometry{}, nil, errors.New("truncated JPEG")
	}
	g := sheetGeometry{sheetW: cfg.Width, sheetH: cfg.Height}
	if g.sheetW%res.columns != 0 || g.sheetH%res.rows != 0 {
		return sheetGeometry{}, nil, fmt.Errorf("size %dx%d does not divide into %s", g.sheetW, g.sheetH, res.name)
	}
	g.tileW, g.tileH = g.sheetW/res.columns, g.sheetH/res.rows
	if g.tileW < 16 || g.tileW > res.width || g.tileH < 16 || g.tileH > 1920 || g.sheetW > maxSheetWidth || g.sheetH > maxImportedSheetHeight {
		return sheetGeometry{}, nil, fmt.Errorf("tile size %dx%d is out of bounds", g.tileW, g.tileH)
	}
	// Decoded only now that its size is in bounds: headers and an end marker
	// do not show the image data between them is whole.
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		return sheetGeometry{}, nil, err
	}
	return g, img, nil
}

// blackLuma is the brightest luma a cell may have and still count as an
// unused black cell; JPEG noise keeps black a little above zero.
const blackLuma = 24

// lastVisibleCell is the 1-based index of a sheet's last cell with any
// pixel brighter than black, sampling a grid of each cell's interior, or 0.
func lastVisibleCell(img image.Image, columns, rows, tileW, tileH int) int {
	b := img.Bounds()
	for cell := columns*rows - 1; cell >= 0; cell-- {
		x0, y0 := b.Min.X+(cell%columns)*tileW, b.Min.Y+(cell/columns)*tileH
		for y := y0 + 1; y < y0+tileH-1; y += max(1, tileH/16) {
			for x := x0 + 1; x < x0+tileW-1; x += max(1, tileW/16) {
				if r, g, b, _ := img.At(x, y).RGBA(); (19595*r+38470*g+7471*b+1<<15)>>24 > blackLuma {
					return cell + 1
				}
			}
		}
	}
	return 0
}

// BIF layout: a 64-byte header (magic, version, image count, timestamp
// multiplier in ms, reserved), then an index of (timestamp, offset) pairs
// ending with timestamp 0xFFFFFFFF and the end offset, then the JPEGs.
var bifMagic = []byte{0x89, 0x42, 0x49, 0x46, 0x0D, 0x0A, 0x1A, 0x0A}

const (
	bifHeaderSize    = 64
	bifSentinel      = 0xFFFFFFFF
	maxBIFImages     = 200_000
	maxBIFFrameBytes = 8 << 20
	maxBIFFileBytes  = 4 << 30
)

type bifFrame struct{ offset, size int64 }

// importBIF imports the BIF file name: its frames, at the interval its index
// gives, drawn onto sheets of Silo's grid for their size.
func importBIF(ctx context.Context, dir *sidecarDir, name string, nameIntervalSec int, video fs.FileInfo, durationSeconds int, recipe Recipe, upload uploadFunc) (sidecarSheets, error) {
	meta, err := readJournal(dir, name+journalSuffix, video)
	if err != nil {
		return sidecarSheets{}, err
	}
	if meta.checked && !meta.matches {
		return sidecarSheets{}, errSidecarStale
	}
	f, info, err := dir.open(name)
	if err != nil {
		return sidecarSheets{}, sidecarReadError(name, err)
	}
	defer func() { _ = f.Close() }()
	if info.Size() > maxBIFFileBytes {
		return sidecarSheets{}, invalidSidecar("%s is larger than %d bytes", name, int64(maxBIFFileBytes))
	}
	frames, intervalMS, err := readBIFIndex(f, info.Size(), cmp.Or(nameIntervalSec*1000, recipe.IntervalMS))
	if err != nil {
		return sidecarSheets{}, sidecarReadError(name, err)
	}
	expected := max(1, int(math.Ceil(float64(durationSeconds)*1000/float64(intervalMS))))
	if !fitsDuration(len(frames), expected) || (meta.frameCount > 0 && meta.frameCount != len(frames)) {
		return sidecarSheets{}, invalidSidecar("%s has %d frames where a %d s video at %d ms a frame needs %d", name, len(frames), durationSeconds, intervalMS, expected)
	}

	first, err := readBIFFrame(f, name, frames, 0, 0, 0)
	if err != nil {
		return sidecarSheets{}, err
	}
	fw, fh := first.Bounds().Dx(), first.Bounds().Dy()
	if pixels := int64(len(frames)) * int64(fw) * int64(fh); pixels > maxSidecarPixels {
		return sidecarSheets{}, invalidSidecar("%s holds %d pixels of frames, more than %d", name, pixels, maxSidecarPixels)
	}
	columns := min(maxGrid, maxSheetWidth/fw)
	rows := max(1, min(columns, maxSheetRows, maxImportedSheetHeight/fh))
	perSheet := columns * rows
	out := sidecarSheets{source: SourceBIF, width: fw, height: fh, columns: columns, rows: rows, intervalMS: intervalMS, count: len(frames)}
	canvas := image.NewRGBA(image.Rect(0, 0, columns*fw, rows*fh))
	var encoded bytes.Buffer
	for sheet := 0; sheet*perSheet < len(frames); sheet++ {
		draw.Draw(canvas, canvas.Bounds(), image.Black, image.Point{}, draw.Src)
		for cell := range perSheet {
			i := sheet*perSheet + cell
			if i >= len(frames) {
				break
			}
			if err := ctx.Err(); err != nil {
				return sidecarSheets{}, err
			}
			img := first
			if i > 0 {
				if img, err = readBIFFrame(f, name, frames, i, fw, fh); err != nil {
					return sidecarSheets{}, err
				}
			}
			at := image.Pt((cell%columns)*fw, (cell/columns)*fh)
			draw.Draw(canvas, image.Rectangle{Min: at, Max: at.Add(image.Pt(fw, fh))}, img, img.Bounds().Min, draw.Src)
		}
		encoded.Reset()
		if err := jpeg.Encode(&encoded, canvas, &jpeg.Options{Quality: Quality}); err != nil {
			return sidecarSheets{}, err
		}
		data := encoded.Bytes()
		if err := upload(sheet, data); err != nil {
			return sidecarSheets{}, err
		}
		out.sheetBytes = append(out.sheetBytes, len(data))
	}
	if now, err := f.Stat(); err != nil || now.Size() != info.Size() || !now.ModTime().Equal(info.ModTime()) {
		return sidecarSheets{}, errSidecarChanged
	}
	return out, nil
}

// readBIFFrame decodes frame i of the BIF name. Its header is checked
// first, so a frame that claims a huge picture is refused before the decoder
// allocates it: frame 0 must fit Silo's tile bounds, and every other frame
// must be frame 0's size, w x h.
func readBIFFrame(r io.ReaderAt, name string, frames []bifFrame, i, w, h int) (image.Image, error) {
	data := make([]byte, frames[i].size)
	if _, err := r.ReadAt(data, frames[i].offset); err != nil {
		return nil, sidecarReadError(name, err)
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	switch {
	case err != nil:
		return nil, invalidSidecar("%s frame %d: %v", name, i, err)
	case i == 0 && (cfg.Width < 16 || cfg.Height < 16 || cfg.Width > maxSheetWidth || cfg.Height > 1920):
		return nil, invalidSidecar("%s frames are %dx%d", name, cfg.Width, cfg.Height)
	case i > 0 && (cfg.Width != w || cfg.Height != h):
		return nil, invalidSidecar("%s frame %d is %dx%d where frame 0 is %dx%d", name, i, cfg.Width, cfg.Height, w, h)
	}
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, invalidSidecar("%s frame %d: %v", name, i, err)
	}
	return img, nil
}

// readBIFHeader reads a BIF's image count and timestamp multiplier. A file
// too short for what it states is invalid, and a failed read of one long
// enough is returned for sidecarReadError to classify, as is one of its
// index.
func readBIFHeader(r io.ReaderAt, size int64) (int, int64, error) {
	if size < bifHeaderSize {
		return 0, 0, invalidSidecar("BIF file is shorter than its header")
	}
	header := make([]byte, bifHeaderSize)
	if _, err := r.ReadAt(header, 0); err != nil {
		return 0, 0, err
	}
	if !bytes.Equal(header[:8], bifMagic) {
		return 0, 0, invalidSidecar("not a BIF file")
	}
	if version := binary.LittleEndian.Uint32(header[8:]); version != 0 {
		return 0, 0, invalidSidecar("BIF version %d", version)
	}
	count := int(binary.LittleEndian.Uint32(header[12:]))
	if count < 1 || count > maxBIFImages {
		return 0, 0, invalidSidecar("BIF holds %d images", count)
	}
	return count, int64(binary.LittleEndian.Uint32(header[16:])), nil
}

// readBIFIndex reads a BIF's frames and the time between them. Timestamps
// count in units of the header's multiplier (0 means 1000 ms) and must start
// within the first interval and step evenly: MPG writes the interval as the
// multiplier and 0, 1, 2..., other writers a multiplier of 0 and seconds. A
// single frame has no step, so the header's multiplier, else fallbackMS, is
// its interval.
func readBIFIndex(r io.ReaderAt, size int64, fallbackMS int) ([]bifFrame, int, error) {
	count, multiplier, err := readBIFHeader(r, size)
	if err != nil {
		return nil, 0, err
	}
	indexEnd := int64(bifHeaderSize + (count+1)*8)
	if indexEnd > size {
		return nil, 0, invalidSidecar("BIF index runs past the end of the file")
	}
	index := make([]byte, indexEnd-bifHeaderSize)
	if _, err := r.ReadAt(index, bifHeaderSize); err != nil {
		return nil, 0, err
	}
	unit := multiplier
	if unit == 0 {
		unit = 1000
	}
	frames := make([]bifFrame, count)
	timestamps := make([]int64, count)
	for i := range count + 1 {
		ts := binary.LittleEndian.Uint32(index[i*8:])
		offset := int64(binary.LittleEndian.Uint32(index[i*8+4:]))
		if i == count {
			if ts != bifSentinel || offset > size || offset <= frames[count-1].offset {
				return nil, 0, invalidSidecar("BIF index has no valid end entry")
			}
			frames[count-1].size = offset - frames[count-1].offset
			break
		}
		if ts == bifSentinel || offset < indexEnd || (i > 0 && offset <= frames[i-1].offset) {
			return nil, 0, invalidSidecar("BIF index entry %d is out of order", i)
		}
		frames[i].offset, timestamps[i] = offset, int64(ts)
		if i > 0 {
			frames[i-1].size = offset - frames[i-1].offset
		}
	}
	for _, frame := range frames {
		if frame.size > maxBIFFrameBytes {
			return nil, 0, invalidSidecar("BIF frame of %d bytes", frame.size)
		}
	}
	intervalMS := multiplier
	if count == 1 && intervalMS == 0 {
		intervalMS = int64(fallbackMS)
	}
	if count > 1 {
		step := timestamps[1] - timestamps[0]
		for i := 1; i < count; i++ {
			if timestamps[i]-timestamps[i-1] != step || step <= 0 {
				return nil, 0, invalidSidecar("BIF frames are not evenly spaced")
			}
		}
		intervalMS = step * unit
	}
	if intervalMS < 500 || intervalMS > 600_000 || timestamps[0]*unit >= intervalMS {
		return nil, 0, invalidSidecar("BIF interval of %d ms starting at %d ms", intervalMS, timestamps[0]*unit)
	}
	return frames, int(intervalMS), nil
}
