// Package subtitlefont serves the Noto CJK font the server image installs for
// subtitle burn-in to clients that draw subtitles but have no CJK font.
package subtitlefont

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/image/font/sfnt"
)

// DefaultCJKPath is where Debian's fonts-noto-cjk package, which the server
// image installs, keeps the regular weight.
const DefaultCJKPath = "/usr/share/fonts/opentype/noto/NotoSansCJK-Regular.ttc"

// CJKMediaType is the media type of an OpenType collection.
const CJKMediaType = "font/collection"

// ErrUnavailable reports that this server has no usable CJK font, or not the
// requested region's forms.
var ErrUnavailable = errors.New("subtitle font unavailable")

// familyPrefix is the family name of the collection's proportional faces,
// before the region.
const familyPrefix = "Noto Sans CJK "

// Regions lists the regional forms a client may ask for, by the suffix Noto
// names them with.
var Regions = []string{"SC", "TC", "HK", "JP", "KR"}

// An OpenType collection opens with a 12-byte header (tag, version, face
// count) and one 32-bit offset per face.
const (
	collectionTag    = "ttcf"
	collectionHeader = 12
	offsetSize       = 4
	maxFaces         = 64
)

// CJK is the installed collection. Every face maps the same characters and
// differs in which region's forms it draws by default.
type CJK struct {
	path string

	mu     sync.Mutex
	size   int64
	mod    time.Time
	faces  map[string][offsetSize]byte
	loaded bool
}

// NewCJK reads the collection at path when it is first asked for.
func NewCJK(path string) *CJK { return &CJK{path: path} }

// File is one region's view of the collection, open for reading.
type File struct {
	io.ReadSeeker
	Size    int64
	ModTime time.Time
	file    *os.File
}

// Close releases the underlying file.
func (f *File) Close() error { return f.file.Close() }

// Available reports the regions the installed collection has and its size.
// It is empty when there is no readable collection.
func (c *CJK) Available() (regions []string, size int64) {
	file, err := c.open()
	if err != nil {
		return nil, 0
	}
	defer func() { _ = file.Close() }()
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, region := range Regions {
		if _, ok := c.faces[region]; ok {
			regions = append(regions, region)
		}
	}
	return regions, c.size
}

// Open returns the collection with region's face first, for renderers that
// only draw a collection's first face. Only the header's face order differs
// from the installed file, so the length is the same for every region.
func (c *CJK) Open(region string) (*File, error) {
	file, err := c.open()
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	face, ok := c.faces[region]
	if !ok {
		_ = file.Close()
		return nil, ErrUnavailable
	}
	reader := &firstFace{file: file, face: face}
	return &File{ReadSeeker: io.NewSectionReader(reader, 0, c.size), Size: c.size, ModTime: c.mod, file: file}, nil
}

// open opens the collection and indexes its faces unless the file is the one
// already indexed.
func (c *CJK) open() (*os.File, error) {
	file, err := os.Open(c.path)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.loaded && c.size == info.Size() && c.mod.Equal(info.ModTime()) {
		return file, nil
	}
	faces, err := indexFaces(file)
	if err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	c.faces, c.size, c.mod, c.loaded = faces, info.Size(), info.ModTime(), true
	return file, nil
}

// indexFaces maps each region to its face's offset, as the header writes it.
func indexFaces(file io.ReaderAt) (map[string][offsetSize]byte, error) {
	var header [collectionHeader]byte
	if _, err := file.ReadAt(header[:], 0); err != nil {
		return nil, err
	}
	if string(header[:len(collectionTag)]) != collectionTag {
		return nil, errors.New("not an OpenType collection")
	}
	count := binary.BigEndian.Uint32(header[8:])
	if count == 0 || count > maxFaces {
		return nil, fmt.Errorf("collection has %d faces", count)
	}
	collection, err := sfnt.ParseCollectionReaderAt(file)
	if err != nil {
		return nil, err
	}
	faces := map[string][offsetSize]byte{}
	for i := range collection.NumFonts() {
		font, err := collection.Font(i)
		if err != nil {
			return nil, err
		}
		family, err := font.Name(nil, sfnt.NameIDFamily)
		if err != nil {
			return nil, err
		}
		region, ok := strings.CutPrefix(family, familyPrefix)
		if !ok {
			continue
		}
		var offset [offsetSize]byte
		if _, err := file.ReadAt(offset[:], int64(collectionHeader+i*offsetSize)); err != nil {
			return nil, err
		}
		faces[region] = offset
	}
	return faces, nil
}

// firstFace reads the collection with face's offset in the first face's slot.
type firstFace struct {
	file io.ReaderAt
	face [offsetSize]byte
}

func (r *firstFace) ReadAt(p []byte, off int64) (int, error) {
	n, err := r.file.ReadAt(p, off)
	for i, b := range r.face {
		if at := int64(collectionHeader+i) - off; at >= 0 && at < int64(n) {
			p[at] = b
		}
	}
	return n, err
}
