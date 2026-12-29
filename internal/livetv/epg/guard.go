package epg

import (
	"io"
	"strings"
)

// guard bounds every token the XML decoder will buffer whole: a run of
// text, a tag with its attributes, a comment, a CDATA section, a processing
// instruction or a document type. The decoder holds each of these in memory
// before it hands it over and has no bound of its own, so a document of one
// endless text node or attribute would otherwise be read into memory
// whole. guard follows the markup byte by byte, just far enough to know
// where each token ends, and refuses the document when one runs past max.
//
// It does not judge the document: what it lets through the decoder still
// parses strictly.
type guard struct {
	r   io.Reader
	max int
	err error

	state guardState
	run   int
	quote byte
	// recent holds the last bytes of the current token, to see where a
	// comment, CDATA section or processing instruction ends.
	recent [3]byte
	seen   int
	// prefix holds the bytes after "<!" while they could still begin a
	// comment or a CDATA section.
	prefix []byte
}

type guardState uint8

const (
	inText guardState = iota
	inOpen
	inBang
	inTag
	inComment
	inCDATA
	inInstruction
	inDirective
)

func newGuard(r io.Reader, limit int) *guard {
	return &guard{r: r, max: limit, prefix: make([]byte, 0, 8)}
}

func (g *guard) Read(b []byte) (int, error) {
	if g.err != nil {
		return 0, g.err
	}
	n, err := g.r.Read(b)
	for _, c := range b[:n] {
		if reason := g.step(c); reason != "" {
			g.err = refused(reason)
			return 0, g.err
		}
	}
	return n, err
}

func (g *guard) remember(c byte) {
	copy(g.recent[:], g.recent[1:])
	g.recent[len(g.recent)-1] = c
	g.seen++
}

func (g *guard) endsWith(suffix string) bool {
	if g.seen < len(suffix) {
		return false
	}
	return string(g.recent[len(g.recent)-len(suffix):]) == suffix
}

// start begins a token at c, which is its first byte.
func (g *guard) start(state guardState) {
	g.state, g.run, g.seen, g.quote = state, 0, 0, 0
}

// step takes one byte, and answers why the document is refused at it: a
// token longer than max, or markup inside a document type; "" otherwise.
func (g *guard) step(c byte) string {
	g.run++
	switch g.state {
	case inText:
		if c == '<' {
			g.start(inOpen)
			g.run = 1
		}
	case inOpen:
		switch c {
		case '!':
			g.state, g.prefix = inBang, g.prefix[:0]
		case '?':
			g.state = inInstruction
			g.seen = 0
		default:
			g.state = inTag
			g.tag(c)
		}
	case inBang:
		if !g.bang(c) {
			return ReasonDTD
		}
	case inTag:
		g.tag(c)
	case inComment:
		g.remember(c)
		if g.endsWith("-->") {
			g.start(inText)
		}
	case inCDATA:
		g.remember(c)
		if g.endsWith("]]>") {
			g.start(inText)
		}
	case inInstruction:
		g.remember(c)
		if g.endsWith("?>") {
			g.start(inText)
		}
	case inDirective:
		if !g.directive(c) {
			return ReasonDTD
		}
	}
	if g.run > g.max {
		return ReasonToken
	}
	return ""
}

// bang takes a byte after "<!", until it is known whether a comment, a
// CDATA section or a document type follows, and reports false for a
// document type the guard refuses (directive).
func (g *guard) bang(c byte) bool {
	const comment, cdata = "--", "[CDATA["
	g.prefix = append(g.prefix, c)
	switch p := string(g.prefix); {
	case p == comment:
		g.state, g.seen = inComment, 0
	case p == cdata:
		g.state, g.seen = inCDATA, 0
	case strings.HasPrefix(comment, p), strings.HasPrefix(cdata, p):
		// Still either.
	default:
		g.state = inDirective
		for _, b := range g.prefix {
			if !g.directive(b) {
				return false
			}
		}
	}
	return true
}

func (g *guard) tag(c byte) {
	switch {
	case g.quote != 0:
		if c == g.quote {
			g.quote = 0
		}
	case c == '"' || c == '\'':
		g.quote = c
	case c == '>':
		g.start(inText)
	}
}

// directive takes a byte of a document type, and reports false for a "<"
// or "[" outside quotes. The decoder nests a document type's markup by its
// angle brackets and holds it whole until the outermost one closes; the
// guard refuses any nesting instead of following it, so the two can never
// disagree about where a document type ends. That refuses nothing a guide
// may have: a document type with declarations of its own is refused anyway
// (directive), and one that names an external definition has neither.
func (g *guard) directive(c byte) bool {
	switch {
	case g.quote != 0:
		if c == g.quote {
			g.quote = 0
		}
	case c == '"' || c == '\'':
		g.quote = c
	case c == '<' || c == '[':
		return false
	case c == '>':
		g.start(inText)
	}
	return true
}
