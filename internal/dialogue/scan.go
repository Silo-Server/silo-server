package dialogue

import (
	"bytes"
	"sort"
	"strings"
)

// scanner finds one normalized query in stored transcripts. It keeps the
// buffer a scan reuses, so one scanner serves one request and no more than
// one goroutine.
type scanner struct {
	query []byte
	// anywhere is a query of only Han, Hiragana and Katakana (and spaces): it
	// matches anywhere, and spaces do not separate its characters.
	anywhere bool
	stripped []byte // a run text without its spaces, for an anywhere query
}

// newScanner returns a scanner for query, which Normalize has already
// normalized. An empty query matches nothing.
func newScanner(query string) *scanner {
	anywhere := true
	for _, r := range query {
		if r != ' ' && !isKanaOrHan(r) {
			anywhere = false
			break
		}
	}
	if anywhere {
		query = strings.ReplaceAll(query, " ", "")
	}
	return &scanner{query: []byte(query), anywhere: anywhere}
}

// find returns the text the query is matched in, which is runText, or runText
// without its spaces for an anywhere query, and the first match in it, or -1.
func (sc *scanner) find(runText []byte) (hay []byte, first int) {
	hay = runText
	if sc.anywhere {
		hay = sc.strip(hay)
	}
	return hay, sc.next(hay, 0)
}

// cuesFrom returns, in order and once each, the cues of f where a match starts.
// hay and first are what find returned for f's run text.
func (sc *scanner) cuesFrom(f frame, hay []byte, first int) []int {
	var found []int
	for p := first; p >= 0; p = sc.next(hay, p+1) {
		found = append(found, p)
	}
	if sc.anywhere {
		found = originalOffsets(f.runText, found)
	}
	var cues []int
	for _, at := range found {
		// The cue that holds at is the last one whose text starts at or
		// before it. The first offset is 0, so there is one.
		cue := f.cueIdx[sort.SearchInts(f.offsets, at+1)-1]
		if len(cues) == 0 || cues[len(cues)-1] != cue {
			cues = append(cues, cue)
		}
	}
	return cues
}

// next returns the first match of the query in hay at or after from, or -1.
func (sc *scanner) next(hay []byte, from int) int {
	for from < len(hay) {
		i := bytes.Index(hay[from:], sc.query)
		if i < 0 {
			return -1
		}
		at := from + i
		if sc.anywhere {
			return at
		}
		end := at + len(sc.query)
		if (at == 0 || isWordEdge(hay[at-1])) && (end == len(hay) || isWordEdge(hay[end])) {
			return at
		}
		from = at + 1
	}
	return -1
}

// isWordEdge reports the bytes that separate words in a run text: a space
// inside a run and the newline between runs.
func isWordEdge(b byte) bool { return b == ' ' || b == '\n' }

// strip returns text without its spaces, keeping the newlines between runs.
func (sc *scanner) strip(text []byte) []byte {
	out := sc.stripped[:0]
	for _, b := range text {
		if b != ' ' {
			out = append(out, b)
		}
	}
	sc.stripped = out
	return out
}

// originalOffsets converts positions in text with its spaces removed, rising,
// to positions in text.
func originalOffsets(text []byte, stripped []int) []int {
	out := make([]int, 0, len(stripped))
	var kept int // bytes of text before i that are not spaces
	for i := 0; i < len(text) && len(out) < len(stripped); i++ {
		if text[i] == ' ' {
			continue
		}
		if stripped[len(out)] == kept {
			out = append(out, i)
		}
		kept++
	}
	return out
}
