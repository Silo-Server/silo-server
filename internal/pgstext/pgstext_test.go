package pgstext

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/embeddedsub"
	"github.com/Silo-Server/silo-server/internal/subtitles"
)

const epochStart, acquisitionPoint = 0x80, 0x40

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
	if rows, want := inked(got[0].image, 4, 2), []string{"##  ", "####"}; !slices.Equal(rows, want) {
		t.Fatalf("drawn at its brightest = %q, want %q", rows, want)
	}
}

// TestAFadeFollowsTheTextAlone: a palette-only set that shows the text while it
// dims a colour the text does not use is not mistaken for a fade out.
func TestAFadeFollowsTheTextAlone(t *testing.T) {
	object := segment(segmentObject, 0, 1, 0, firstInSequence|0x40, 0, 0, 6, 0, 1, 0, 1, 1, 0, 0)
	tones := func(text, unused byte) []byte {
		return segment(segmentPalette, 0, 0, 1, text, 128, 128, 255, 2, unused, 128, 128, 255)
	}
	got := slices.Collect(pictures([]embeddedsub.Packet{
		packet(0, show(epochStart, 0, 0), tones(0, 255), object),
		packet(time.Second, show(0, paletteUpdateOnly, 0), tones(235, 0)),
	}))
	if len(got) != 1 || inked(got[0].image, 1, 1)[0] != "#" {
		t.Fatalf("drew %d pictures, want one with the text in it", len(got))
	}
}

// TestADurationEndsASubtitle: a packet that says how long it shows ends its
// subtitle then, or at the next set when that comes first; a fade carries the
// duration on.
func TestADurationEndsASubtitle(t *testing.T) {
	const s = time.Second
	object := segment(segmentObject, 0, 1, 0, firstInSequence|0x40, 0, 0, 6, 0, 1, 0, 1, 1, 0, 0)
	lasting := func(d time.Duration, p embeddedsub.Packet) embeddedsub.Packet {
		p.Duration = d
		return p
	}
	var ends []time.Duration
	for pic := range pictures([]embeddedsub.Packet{
		lasting(1*s, packet(1*s, show(epochStart, 0, 0), ink(235, 255), object)),
		lasting(9*s, packet(10*s, show(epochStart, 0, 0), ink(235, 255), object)),
		lasting(1*s, packet(12*s, show(epochStart, 0, 0), ink(100, 255), object)),
		lasting(2*s, packet(13*s, show(0, paletteUpdateOnly, 0), ink(235, 255))),
		packet(20*s, show(epochStart, 0, 0), ink(235, 255), object),
		packet(30*s, hideAll()),
		lasting(9*s, packet(31*s, show(epochStart, 0, 0), ink(235, 255), object)),
	}) {
		ends = append(ends, pic.end)
	}
	if want := []time.Duration{2 * s, 12 * s, 15 * s, 30 * s, 40 * s}; !slices.Equal(ends, want) {
		t.Fatalf("subtitles end at %v, want %v", ends, want)
	}
}

// inked is the top left of a picture inside its margin, # where text is.
func inked(img *image.Gray, width, height int) []string {
	rows := make([]string, height)
	for y := range rows {
		for x := range width {
			rows[y] += string(" #"[min(1, (255-int(img.GrayAt(margin+x, margin+y).Y))/200)])
		}
	}
	return rows
}

// TestPicturesDrawWhatIsShown: a set may show part of an object, place two,
// which are drawn in the order they stand on screen, and come one segment to a
// packet; an object no frame can hold is dropped before it is drawn.
func TestPicturesDrawWhatIsShown(t *testing.T) {
	whole := func(id, width, height byte, rle ...byte) []byte {
		return segment(segmentObject, append([]byte{0, id, 0, firstInSequence | 0x40, 0, 0, 9, 0, width, 0, height}, rle...)...)
	}
	place := func(objects ...[]byte) []byte {
		return segment(segmentComposition, append([]byte{7, 128, 4, 56, 16, 0, 0, acquisitionPoint, 0, 0, byte(len(objects))}, slices.Concat(objects...)...)...)
	}
	stripe := whole(1, 4, 2, 1, 1, 0, 2, 0, 0, 0, 0x84, 1, 0, 0)
	dot := whole(2, 1, 1, 1, 0, 0)
	draw := func(packets ...embeddedsub.Packet) []picture { return slices.Collect(pictures(packets)) }

	got := draw(packet(0, place([]byte{0, 1, 0, croppedObject, 0, 0, 0, 0, 0, 1, 0, 0, 0, 2, 0, 2}), ink(235, 255), stripe))
	if len(got) != 1 || !slices.Equal(inked(got[0].image, 2, 2), []string{"# ", "##"}) {
		t.Errorf("the middle of an object = %d pictures, want its columns 1 and 2", len(got))
	}

	// The left edge of the crop lies far beyond the width of the picture drawn.
	far := segment(segmentObject, 0, 1, 0, firstInSequence|0x40, 0, 0, 13, 4, 0, 0, 1, 0, 0xc4, 0, 1, 0, 0)
	got = draw(packet(0, place([]byte{0, 1, 0, croppedObject, 0, 0, 0, 0, 3, 0xe8, 0, 0, 0, 2, 0, 1}), ink(235, 255), far))
	if len(got) != 1 || inked(got[0].image, 2, 1)[0] != "##" {
		t.Errorf("a crop at the right of a wide object = %d pictures, want its two pixels", len(got))
	}

	got = draw(packet(0, place([]byte{0, 1, 0, 0, 0, 0, 0, 90}, []byte{0, 2, 0, 0, 0, 0, 0, 10}), ink(235, 255), stripe, dot))
	if len(got) != 1 || inked(got[0].image, 2, 1)[0] != "# " || got[0].image.Bounds().Dy() != 3*margin+3 {
		t.Errorf("two objects = %d pictures, want one with the higher object on top", len(got))
	}

	var split []embeddedsub.Packet
	for _, s := range [][]byte{place([]byte{0, 1, 0, 0, 0, 0, 0, 0}), ink(235, 255), stripe, segment(segmentEnd)} {
		split = append(split, embeddedsub.Packet{Data: s})
	}
	if got = draw(split...); len(got) != 1 {
		t.Errorf("a set split over packets = %d pictures, want 1", len(got))
	}

	wide := segment(segmentObject, 0, 1, 0, firstInSequence|0x40, 0, 0, 9, 0xff, 0xff, 0, 1, 1, 0, 0)
	tall := segment(segmentObject, 0, 2, 0, firstInSequence|0x40, 0, 0, 9, 0, 1, 0xff, 0xff, 1, 0, 0)
	if got = draw(packet(0, place([]byte{0, 1, 0, 0, 0, 0, 0, 0}, []byte{0, 2, 0, 0, 0, 0, 0, 0}), ink(235, 255), wide, tall)); len(got) != 0 {
		t.Errorf("objects larger than a frame were drawn at %v", got[0].image.Bounds())
	}
}

// fakeTesseract puts a tesseract on PATH that runs script, and points
// temporary files at the directory it returns.
func fakeTesseract(t *testing.T, script string) string {
	t.Helper()
	bin, tmp := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "tesseract"), []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMPDIR", tmp)
	return tmp
}

// track is n subtitles, a second each.
func track(n int) []embeddedsub.Packet {
	object := segment(segmentObject, 0, 1, 0, firstInSequence|0x40, 0, 0, 5, 0, 1, 0, 1, 1, 0, 0)
	packets := make([]embeddedsub.Packet, n)
	for i := range packets {
		packets[i] = packet(time.Duration(i)*time.Second, show(epochStart, 0, 0), ink(235, 255), object)
	}
	return packets
}

// TestReadCuesRunsTesseract reads a track over several processes: every
// picture's text comes back at its own time whichever ends first, an error or
// a cancelled read ends the rest, and no picture is left on disk.
func TestReadCuesRunsTesseract(t *testing.T) {
	const words = `[ "$1" = --list-langs ] && { echo eng; exit; }
n=0; while read -r p; do n=$((n+1)); b=$(basename "$p" .png); printf '5\t%s\t1\t1\t1\t1\t0\t0\t9\t9\t95\tLine%s\n' $n $b; done < "$1"`
	empty := func(dir string) {
		t.Helper()
		if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
			t.Errorf("left on disk: %v (%v)", left, err)
		}
	}

	tmp := fakeTesseract(t, words)
	r := NewReader()
	if !r.Reads("en") || r.Reads("es") {
		t.Fatalf("reads en %v, es %v, want English alone", r.Reads("en"), r.Reads("es"))
	}
	cues, err := r.ReadCues(t.Context(), track(2*batchSize+5), "en")
	if err != nil || len(cues) != 2*batchSize+5 {
		t.Fatalf("read %d cues (%v), want %d", len(cues), err, 2*batchSize+5)
	}
	for i, cue := range cues {
		if cue.Start != time.Duration(i)*time.Second || cue.Lines[0] != fmt.Sprintf("Line%d", i) {
			t.Fatalf("cue %d = %+v", i, cue)
		}
	}
	empty(tmp)

	// Pictures too big for a full batch are read in smaller ones, so few are on
	// disk at once: one written, and one with each process.
	tmp = fakeTesseract(t, `set -- "$1" "$(dirname "$1")"; ls "$2" | grep -c png >> "$PEAK"; `+words)
	peak := filepath.Join(t.TempDir(), "peak")
	t.Setenv("PEAK", peak)
	r.batchBytes = 1
	if cues, err = r.ReadCues(t.Context(), track(20), "en"); err != nil || len(cues) != 20 || cues[19].Lines[0] != "Line19" {
		t.Fatalf("read %d cues in small batches (%v), want 20", len(cues), err)
	}
	counts, err := os.ReadFile(peak)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range strings.Fields(string(counts)) {
		if n != "1" && n != "2" && n != "3" {
			t.Errorf("%s pictures on disk at once, want at most %d", n, workers+1)
		}
	}
	empty(tmp)

	tmp = fakeTesseract(t, "echo broken >&2; exit 1")
	if _, err := r.ReadCues(t.Context(), track(10*batchSize), "en"); err == nil || !strings.Contains(err.Error(), "broken") {
		t.Errorf("a failing process gave %v, want its message", err)
	}
	empty(tmp)

	tmp = fakeTesseract(t, "sleep 60")
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if _, err := r.ReadCues(ctx, track(10*batchSize), "en"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a read out of time gave %v, want the deadline", err)
	}
	empty(tmp)
}

// FuzzPictures feeds the decoder damaged tracks: the packets come from media
// files, and a bad one must cost a subtitle, not the server.
func FuzzPictures(f *testing.F) {
	object := segment(segmentObject, 0, 1, 0, firstInSequence, 0, 0, 10, 0, 4, 0, 2, 1, 1, 0, 0x7f, 255, 0, 0xc4, 1, 1, 0)
	cropped := segment(segmentComposition, 7, 128, 4, 56, 16, 0, 0, epochStart, 0, 0, 1, 0, 1, 0, croppedObject, 0, 0, 0, 0, 0, 1, 0, 0, 0, 2, 0, 2)
	for _, composition := range [][]byte{show(epochStart, 0, 0), cropped} {
		whole := packet(0, composition, ink(235, 255), object).Data
		f.Add(whole)
		for i := range whole {
			for _, flip := range []byte{0x01, 0x04, 0x80, 0xff} {
				damaged := slices.Clone(whole)
				damaged[i] ^= flip
				f.Add(damaged)
			}
			f.Add(whole[:i])
		}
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
	cues, err := assemble([]subtitles.SubtitleCue{at(1, 3), at(3, 5), at(6, 7), at(8, 9)}, map[int]page{0: pages[0], 1: pages[1], 2: pages[2], 3: pages[3]})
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
		if _, err := assemble(make([]subtitles.SubtitleCue, 1), map[int]page{0: p}); !errors.Is(err, ErrUnreadable) {
			t.Errorf("%s: error = %v, want ErrUnreadable", name, err)
		}
	}
}
