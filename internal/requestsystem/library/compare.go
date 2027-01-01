package library

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

// copies is a set of copies of one title. Two files alike in what Facts
// reports are one copy, so swapping one for the other changes nothing.
type copies map[copyOf]bool

// copyOf is one copy of a movie or an episode.
type copyOf struct {
	at        place
	height    int32
	languages string
}

// whole is the place of a movie, and of a series file without an episode.
var whole = place{-1, -1}

// something stands for whatever a title had that was delivered before anyone
// looked.
var something = copyOf{at: whole, height: -1}

func (c copyOf) String() string {
	return strconv.Itoa(int(c.at.season)) + " " + strconv.Itoa(int(c.at.episode)) + " " + strconv.Itoa(int(c.height)) + " " + c.languages
}

func parseCopy(s string) (copyOf, error) {
	parts := strings.SplitN(s, " ", 4)
	if len(parts) != 4 {
		return copyOf{}, fmt.Errorf("stored copy %q has %d parts", s, len(parts))
	}
	var numbers [3]int32
	for i := range numbers {
		n, err := strconv.ParseInt(parts[i], 10, 32)
		if err != nil {
			return copyOf{}, fmt.Errorf("stored copy %q: %w", s, err)
		}
		numbers[i] = int32(n)
	}
	return copyOf{place{numbers[0], numbers[1]}, numbers[2], parts[3]}, nil
}

func (f file) copyOf() copyOf {
	c := copyOf{at: whole, height: f.height, languages: strings.Join(f.languages, ",")}
	if f.episode != nil {
		c.at = *f.episode
	}
	return c
}

// standsInFor reports whether c is a replacement for old rather than another
// version: a copy of the same thing at the same height or better. A file no
// episode was known for is replaced by any episode.
func (c copyOf) standsInFor(old copyOf) bool {
	return (c.at == old.at || old.at == whole) && c.height >= old.height
}

// knowledge is what a plugin has been told of one title, and what has
// happened since that it has not been told.
type knowledge struct {
	reported copies
	arrived  map[copyOf]time.Time // for Grace after it was seen to appear
	missed   map[copyOf]time.Time // reported and not there
}

// inDisabledLibrary is the time in missed of a copy that is on record in a
// disabled library. Its Grace starts when it is not there either.
var inDisabledLibrary = time.Unix(0, 0)

// compare brings the plugin's knowledge up to date with what is there now and
// reports whether it has to be told. hidden are copies in disabled libraries.
// since is when the unbroken series of comparisons began: a copy counts as
// missed only from then on, so neither a server that was off nor a restored
// backup turns an old timestamp into a deletion.
//
// A copy that arrives is told at once. One that is missed may come back, or a
// replacement for it arrive, whichever of the two the scanner saw first; after
// Grace it is lost. On the first comparison nobody saw anything arrive, so
// nothing counts as a replacement.
//
// A plugin that looks meanwhile reads that the title is settling and leaves
// its delivered requests alone. So nothing is told as lost while another copy
// of the title may still come back, and the plugin hears of it whenever a
// title has settled, even if nothing was lost.
func (k knowledge) compare(first bool, now, since time.Time, present, hidden copies) (knowledge, bool) {
	next := knowledge{reported: maps.Clone(k.reported), arrived: map[copyOf]time.Time{}, missed: map[copyOf]time.Time{}}
	tell := false
	for c, at := range k.arrived {
		if now.Sub(at) < Grace {
			next.arrived[c] = at
		}
	}
	for c := range present {
		if !k.reported[c] {
			next.reported[c] = true
			if !first {
				next.arrived[c] = now
			}
			tell = true
		}
	}
	settled := true
	for old := range k.reported {
		if present[old] {
			continue
		}
		if hidden[old] {
			next.missed[old], settled = inDisabledLibrary, false
			continue
		}
		if replaced(old, present, next.arrived) {
			delete(next.reported, old)
			continue
		}
		at, known := k.missed[old]
		if !known || at.Equal(inDisabledLibrary) {
			at = now
		}
		if at.Before(since) {
			at = since
		}
		next.missed[old] = at
		if now.Sub(at) < Grace {
			settled = false
		}
	}
	if !settled {
		return next, tell
	}
	for lost := range next.missed {
		delete(next.reported, lost)
	}
	clear(next.missed)
	return next, tell || len(k.missed) > 0
}

func replaced(old copyOf, present copies, arrived map[copyOf]time.Time) bool {
	if old == something && len(present) > 0 {
		return true
	}
	for c := range arrived {
		if c != old && present[c] && c.standsInFor(old) {
			return true
		}
	}
	return false
}

func (k knowledge) equal(other knowledge) bool {
	same := func(a, b time.Time) bool { return a.Unix() == b.Unix() }
	return maps.Equal(k.reported, other.reported) && maps.EqualFunc(k.arrived, other.arrived, same) && maps.EqualFunc(k.missed, other.missed, same)
}

func (c copies) strings() []string {
	out := make([]string, 0, len(c))
	for one := range c {
		out = append(out, one.String())
	}
	slices.Sort(out)
	return out
}

func parseCopies(list []string) (copies, error) {
	out := make(copies, len(list))
	for _, s := range list {
		c, err := parseCopy(s)
		if err != nil {
			return nil, err
		}
		out[c] = true
	}
	return out, nil
}
