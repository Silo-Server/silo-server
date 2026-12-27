package pgstext

import (
	"encoding/binary"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/embeddedsub"
	"github.com/Silo-Server/silo-server/internal/subtitles"
)

func segment(kind byte, payload ...byte) []byte {
	return append(binary.BigEndian.AppendUint16([]byte{kind}, uint16(len(payload))), payload...)
}

// show is a composition that places object 1 at row y under palette 0.
func show(state, update byte, y byte) []byte {
	return segment(segmentComposition, 7, 128, 4, 56, 16, 0, 0, state, update, 0, 1, 0, 1, 0, 0, 0, 0, 0, y)
}

func hideAll() []byte { return segment(segmentComposition, 7, 128, 4, 56, 16, 0, 0, 0, 0, 0, 0) }

// ink is palette 0 with colour 1 at brightness y and opacity alpha.
func ink(y, alpha byte) []byte { return segment(segmentPalette, 0, 0, 1, y, 128, 128, alpha) }

func packet(at time.Duration, segments ...[]byte) embeddedsub.Packet {
	return embeddedsub.Packet{PTS: at, Data: append(slices.Concat(segments...), segment(segmentEnd)...)}
}

// TestPicturesFollowTheDisplaySets draws the subtitles of one track: a set
// shows its object until the next one, a palette-only set is a fade that keeps
// the brightest look, an object may arrive in pieces, and one still on screen
// at the end is drawn too.
func TestPicturesFollowTheDisplaySets(t *testing.T) {
	const s = time.Second
	// Object 1 is 4x2: two inked pixels then two clear ones, then a full row
	// written as a run.
	first := segment(segmentObject, 0, 1, 0, firstInSequence, 0, 0, 10, 0, 4, 0, 2, 1, 1, 0, 2, 0, 0)
	rest := segment(segmentObject, 0, 1, 0, 0x40, 0, 0x84, 1, 0, 0)
	got := slices.Collect(pictures([]embeddedsub.Packet{
		packet(1*s, show(epochStart, 0, 0), ink(100, 255), first, rest),
		packet(2*s, show(0, paletteUpdateOnly, 0), ink(235, 255)),
		packet(3*s, show(0, paletteUpdateOnly, 0), ink(20, 255)),
		packet(4*s, hideAll()),
		// Nothing of the epoch before may be placed again.
		packet(5*s, show(epochStart, 0, 0), ink(235, 255)),
		packet(6*s, show(epochStart, 0, 0), ink(235, 255), first, rest),
	}))
	if len(got) != 2 {
		t.Fatalf("pictures = %d, want 2", len(got))
	}
	if got[0].start != 1*s || got[0].end != 4*s || got[1].start != 6*s || got[1].end != 6*s+lastShows {
		t.Fatalf("times = %v-%v, %v-%v, want 1s-4s and 6s to the end", got[0].start, got[0].end, got[1].start, got[1].end)
	}
	img := got[0].image
	var rows []string
	for y := range 2 {
		var row strings.Builder
		for x := range 4 {
			row.WriteByte(" #"[min(1, (255-int(img.GrayAt(margin+x, margin+y).Y))/200)])
		}
		rows = append(rows, row.String())
	}
	if want := []string{"##  ", "####"}; !slices.Equal(rows, want) {
		t.Fatalf("drawn at its brightest = %q, want %q", rows, want)
	}
}

// FuzzPictures feeds the decoder damaged tracks: the packets come from media
// files, and a bad one must cost a subtitle, not the server.
func FuzzPictures(f *testing.F) {
	object := segment(segmentObject, 0, 1, 0, firstInSequence, 0, 0, 10, 0, 4, 0, 2, 1, 1, 0, 0x7f, 255, 0, 0xc4, 1, 1, 0)
	whole := packet(0, show(epochStart, 0, 0), ink(235, 255), object).Data
	f.Add(whole)
	for i := range whole {
		damaged := slices.Clone(whole)
		damaged[i] ^= 0xff
		f.Add(damaged)
		f.Add(whole[:i])
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		for pic := range pictures([]embeddedsub.Packet{{Data: data}, {PTS: time.Second, Data: data}}) {
			if pic.image == nil {
				t.Fatal("a subtitle with no picture")
			}
		}
	})
}

// TestPagesBecomeCues reads Tesseract's TSV for a track of four pictures: its
// lines are kept, a bar is a capital I, a picture redrawn with the same text is
// one subtitle and an empty one is none.
func TestPagesBecomeCues(t *testing.T) {
	const tsv = "level\tpage_num\tblock_num\tpar_num\tline_num\tword_num\tleft\ttop\twidth\theight\tconf\ttext\n" +
		"1\t1\t0\t0\t0\t0\t0\t0\t9\t9\t-1\t\n" +
		"5\t1\t1\t1\t1\t1\t0\t0\t9\t9\t96.5\t|\n5\t1\t1\t1\t1\t2\t0\t0\t9\t9\t95\tknow,\n5\t1\t1\t1\t2\t1\t0\t0\t9\t9\t90\tTed.\n" +
		"5\t2\t1\t1\t1\t1\t0\t0\t9\t9\t96.5\tI\n5\t2\t1\t1\t1\t2\t0\t0\t9\t9\t95\tknow,\n5\t2\t1\t1\t2\t1\t0\t0\t9\t9\t90\tTed.\n" +
		"1\t3\t0\t0\t0\t0\t0\t0\t9\t9\t-1\t\n" +
		"5\t4\t1\t1\t1\t1\t0\t0\t9\t9\t91\tGo!\n"
	pages, err := parsePages(tsv, 4)
	if err != nil {
		t.Fatal(err)
	}
	at := func(start, end int) subtitles.SubtitleCue {
		return subtitles.SubtitleCue{Start: time.Duration(start) * time.Second, End: time.Duration(end) * time.Second}
	}
	cues, err := assemble([]subtitles.SubtitleCue{at(1, 3), at(3, 5), at(6, 7), at(8, 9)}, map[int][]page{0: pages})
	if err != nil {
		t.Fatal(err)
	}
	if len(cues) != 2 || cues[0].Start != time.Second || cues[0].End != 5*time.Second ||
		!slices.Equal(cues[0].Lines, []string{"I know,", "Ted."}) || !slices.Equal(cues[1].Lines, []string{"Go!"}) {
		t.Fatalf("cues = %+v, want one from 1 s to 5 s with two lines, then Go!", cues)
	}
}

// TestAGuessedTrackIsUnreadable: text Tesseract is not sure of fails the
// track, so a recap falls back to a language it can read.
func TestAGuessedTrackIsUnreadable(t *testing.T) {
	for name, p := range map[string]page{
		"low confidence": {lines: []string{"~ Wy"}, words: 2, confidence: 80},
		"no text":        {},
	} {
		if _, err := assemble(make([]subtitles.SubtitleCue, 1), map[int][]page{0: {p}}); !errors.Is(err, ErrUnreadable) {
			t.Errorf("%s: error = %v, want ErrUnreadable", name, err)
		}
	}
}
