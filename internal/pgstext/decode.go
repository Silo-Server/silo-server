// Package pgstext reads the text of PGS (Blu-ray) subtitles, which are stored
// as pictures. It decodes a track's packets to one picture per subtitle and
// has Tesseract read them. It keeps nothing.
package pgstext

import (
	"encoding/binary"
	"image"
	"iter"
	"slices"
	"time"

	"github.com/Silo-Server/silo-server/internal/embeddedsub"
)

// The PGS segment types and the fields read from them.
const (
	segmentPalette     = 0x14
	segmentObject      = 0x15
	segmentComposition = embeddedsub.PGSSegmentPCS
	segmentEnd         = 0x80

	paletteUpdateOnly = 0x80
	firstInSequence   = 0x80
	croppedObject     = 0x80
)

const (
	// maxWidth and maxHeight bound an object to a 4K frame, and so the picture
	// drawn from maxPlaced of them.
	maxWidth, maxHeight = 4096, 2304
	// maxPlaced is how many objects one subtitle places; the format allows 2.
	maxPlaced = 2
	// margin is the white border drawn around and between a subtitle's
	// objects; Tesseract misreads text that touches an edge.
	margin = 20
)

// picture is one subtitle: dark text on white, and when it shows.
type picture struct {
	start, end time.Duration
	image      *image.Gray
}

type object struct {
	width, height int
	rle           []byte
}

// palette holds each colour's brightness once blended onto black: 0 is clear
// or black, 255 opaque white.
type palette [256]uint8

type placed struct {
	object *object
	y      int
	shown  image.Rectangle
	// counts is what pixels counted, nil until asked.
	counts *[256]int
}

// decoder follows the segments of one track. A display set defines palettes
// and objects, then shows some of them until the next set.
type decoder struct {
	objects  map[uint16]*object
	palettes map[uint8]*palette

	// The set being read.
	at          time.Duration
	open        bool
	paletteID   uint8
	paletteOnly bool
	places      []placement

	// The subtitle on screen. until is when its packets say it ends, 0 when
	// they don't.
	showing bool
	start   time.Duration
	until   time.Duration
	shown   []placed
	tones   palette
}

type placement struct {
	id uint16
	y  int
	// crop is the part of the object shown; empty shows all of it.
	crop image.Rectangle
}

// pictures yields the subtitles in packets, in order. A subtitle ends where
// the next display set starts, or sooner when its packet has a duration, which
// most have not. Damaged segments are left out.
func pictures(packets []embeddedsub.Packet) iter.Seq[picture] {
	return func(yield func(picture) bool) {
		d := decoder{objects: map[uint16]*object{}, palettes: map[uint8]*palette{}}
		for _, p := range packets {
			data := p.Data
			for len(data) >= 3 {
				size := int(binary.BigEndian.Uint16(data[1:]))
				if len(data) < 3+size {
					break
				}
				if data[0] == segmentEnd {
					if pic, ok := d.finishSet(p); ok && !yield(pic) {
						return
					}
				} else {
					d.segment(data[0], data[3:3+size], p.PTS)
				}
				data = data[3+size:]
			}
		}
		end := d.until
		if end == 0 {
			end = d.start + lastShows
		}
		if pic, ok := d.hide(end); ok {
			yield(pic)
		}
	}
}

// lastShows is how long a track's last subtitle shows when nothing clears it and
// its packet has no duration.
const lastShows = 5 * time.Second

func (d *decoder) segment(kind byte, s []byte, at time.Duration) {
	switch kind {
	case segmentComposition:
		d.composition(s, at)
	case segmentPalette:
		if len(s) < 2 {
			return
		}
		p := d.palettes[s[0]]
		if p == nil {
			p = &palette{}
			d.palettes[s[0]] = p
		}
		for e := range slices.Chunk(s[2:], 5) {
			if len(e) == 5 {
				p[e[0]] = uint8(int(e[1]) * int(e[4]) / 255) //nolint:gosec // G115: at most 255*255/255.
			}
		}
	case segmentObject:
		d.object(s)
	}
}

func (d *decoder) composition(s []byte, at time.Duration) {
	if len(s) < 11 {
		return
	}
	// Such a set brings every palette and object it shows.
	if embeddedsub.PGSDecoderReset(s) {
		clear(d.objects)
		clear(d.palettes)
	}
	d.open, d.at, d.paletteOnly, d.paletteID = true, at, s[8]&paletteUpdateOnly != 0, s[9]
	d.places = d.places[:0]
	for rest := s[11:]; len(rest) >= 8 && len(d.places) < min(int(s[10]), maxPlaced); {
		p := placement{id: binary.BigEndian.Uint16(rest), y: int(binary.BigEndian.Uint16(rest[6:]))}
		step := 8
		if rest[3]&croppedObject != 0 {
			if step = 16; len(rest) < step {
				break
			}
			x, y := int(binary.BigEndian.Uint16(rest[8:])), int(binary.BigEndian.Uint16(rest[10:]))
			p.crop = image.Rect(x, y, x+int(binary.BigEndian.Uint16(rest[12:])), y+int(binary.BigEndian.Uint16(rest[14:])))
		}
		d.places = append(d.places, p)
		rest = rest[step:]
	}
}

// object stores an object's first segment, or adds a later one to it.
func (d *decoder) object(s []byte) {
	if len(s) < 4 {
		return
	}
	id := binary.BigEndian.Uint16(s)
	if s[3]&firstInSequence == 0 {
		if o := d.objects[id]; o != nil {
			o.rle = append(o.rle, s[4:]...)
		}
		return
	}
	delete(d.objects, id)
	if len(s) < 11 {
		return
	}
	o := &object{width: int(binary.BigEndian.Uint16(s[7:])), height: int(binary.BigEndian.Uint16(s[9:])), rle: slices.Clone(s[11:])}
	if o.width > 0 && o.height > 0 && o.width <= maxWidth && o.height <= maxHeight {
		d.objects[id] = o
	}
}

// finishSet applies the set just read, and returns the subtitle it takes off
// the screen, if any. last is the packet that completes the set. A set that
// only changes the palette is a fade: the subtitle stays, in the brightest
// palette it was shown in.
func (d *decoder) finishSet(last embeddedsub.Packet) (picture, bool) {
	if !d.open {
		return picture{}, false
	}
	d.open = false
	var until time.Duration
	if last.Duration > 0 {
		until = last.End()
	}
	tones := d.palettes[d.paletteID]
	if d.showing && d.paletteOnly && len(d.places) > 0 {
		d.until = until
		if tones != nil && d.ink(tones) > d.ink(&d.tones) {
			d.tones = *tones
		}
		return picture{}, false
	}
	done, ok := d.hide(d.at)
	var shown []placed
	for _, p := range d.places {
		o := d.objects[p.id]
		if o == nil {
			continue
		}
		part := image.Rect(0, 0, o.width, o.height)
		if !p.crop.Empty() {
			part = part.Intersect(p.crop)
		}
		if !part.Empty() {
			shown = append(shown, placed{object: o, y: p.y, shown: part})
		}
	}
	if len(shown) > 0 && tones != nil {
		slices.SortStableFunc(shown, func(a, b placed) int { return a.y - b.y })
		d.showing, d.start, d.until, d.shown, d.tones = true, d.at, until, shown, *tones
	}
	return done, ok
}

// hide draws the subtitle on screen as one that ended at end, or when its
// packets said it would.
func (d *decoder) hide(end time.Duration) (picture, bool) {
	if !d.showing {
		return picture{}, false
	}
	d.showing = false
	if d.until > 0 {
		end = min(end, d.until)
	}
	return picture{start: d.start, end: end, image: draw(d.shown, &d.tones)}, true
}

// ink is how bright the subtitle on screen is in tones. Only the colours its
// objects draw count: a disc may change others in the same fade.
func (d *decoder) ink(tones *palette) int {
	var sum int
	for i := range d.shown {
		for color, pixels := range d.shown[i].pixels() {
			sum += pixels * int(tones[color])
		}
	}
	return sum
}

// draw stacks objects from the top down, bright text drawn dark on white. The
// dark outline and box a disc draws around its text come out light.
func draw(objects []placed, tones *palette) *image.Gray {
	width, height := 0, margin
	for _, p := range objects {
		width = max(width, p.shown.Dx())
		height += p.shown.Dy() + margin
	}
	img := image.NewGray(image.Rect(0, 0, width+2*margin, height))
	for i := range img.Pix {
		img.Pix[i] = 255
	}
	top := margin
	for i := range objects {
		objects[i].draw(img, top, tones)
		top += objects[i].shown.Dy() + margin
	}
	return img
}

// pixels counts the pixels shown in each colour.
func (p *placed) pixels() *[256]int {
	if p.counts == nil {
		p.counts = &[256]int{}
		for r := range p.runs() {
			p.counts[r.color] += r.to - r.from
		}
	}
	return p.counts
}

// draw puts the part of the object shown on img from row top.
func (p *placed) draw(img *image.Gray, top int, tones *palette) {
	for r := range p.runs() {
		tone := tones[r.color]
		if tone == 0 {
			continue
		}
		at := img.PixOffset(margin+r.from-p.shown.Min.X, top+r.y-p.shown.Min.Y)
		for j := range r.to - r.from {
			img.Pix[at+j] = 255 - tone
		}
	}
}

// run is the pixels of row y from column from up to to, all of one colour.
type run struct {
	y, from, to int
	color       uint8
}

// runs expands the object's run-length coding and yields the part shown. A byte
// other than 0 is one pixel of that colour. After a 0 comes a flag byte: 0
// ends the row, else its low 6 bits, extended by a byte when 0x40 is set, are
// the run's length, and 0x80 says a colour follows.
func (p *placed) runs() iter.Seq[run] {
	return func(yield func(run) bool) {
		o := p.object
		x, y := 0, 0
		for i := 0; i < len(o.rle) && y < o.height; {
			color, length := o.rle[i], 1
			i++
			if color == 0 {
				if i >= len(o.rle) {
					return
				}
				flags := o.rle[i]
				i++
				if flags == 0 {
					x, y = 0, y+1
					continue
				}
				length = int(flags & 0x3f)
				if flags&0x40 != 0 && i < len(o.rle) {
					length = length<<8 | int(o.rle[i])
					i++
				}
				if flags&0x80 != 0 && i < len(o.rle) {
					color = o.rle[i]
					i++
				}
			}
			length = min(length, o.width-x)
			r := run{y: y, from: max(x, p.shown.Min.X), to: min(x+length, p.shown.Max.X), color: color}
			if r.from < r.to && y >= p.shown.Min.Y && y < p.shown.Max.Y && !yield(r) {
				return
			}
			x += length
		}
	}
}
