//go:build !silo_node

package imageutil

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

const (
	svgNamespace      = "http://www.w3.org/2000/svg"
	svgStyleName      = "style"
	xincludeNamespace = "http://www.w3.org/2001/XInclude"
	cssWhitespace     = " \t\n\r\f"
)

// checkSVG ensures an SVG is self-contained vector XML before libvips/librsvg
// touches it. rasterizeSVG charges the decode budget only for the SVG's own
// rendered canvas, so any feature that lets librsvg load an embedded raster,
// nested SVG, external resource, stylesheet, or compressed stream would bypass
// that budget (for example, a 1x1 SVG embedding a 30000x30000 PNG data URI).
func checkSVG(data []byte) error {
	if len(data) == 0 {
		return fmt.Errorf("%w: SVG is empty", ErrInvalidImage)
	}
	// libvips' svgload transparently gunzips .svgz buffers starting with the
	// gzip magic. Refuse them before XML inspection or libvips decompression.
	if len(data) >= 2 && data[0] == 0x1f && data[1] == 0x8b {
		return fmt.Errorf("%w: compressed SVG is not accepted", ErrInvalidImage)
	}

	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.CharsetReader = svgCharsetReader

	var (
		depth    int
		rootSeen bool
		inStyle  bool
		styleBuf strings.Builder
	)
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("%w: invalid SVG XML: %w", ErrInvalidImage, err)
		}
		switch t := tok.(type) {
		case xml.Directive:
			if inStyle {
				return fmt.Errorf("%w: SVG <style> must not contain XML directives", ErrInvalidImage)
			}
			if err := checkSVGDirective(t); err != nil {
				return err
			}
		case xml.ProcInst:
			if inStyle {
				return fmt.Errorf("%w: SVG <style> must not contain processing instructions", ErrInvalidImage)
			}
			if strings.EqualFold(t.Target, "xml-stylesheet") {
				return fmt.Errorf("%w: SVG xml-stylesheet is not accepted", ErrInvalidImage)
			}
		case xml.StartElement:
			if inStyle {
				return fmt.Errorf("%w: SVG <style> must not contain child elements", ErrInvalidImage)
			}
			if err := checkSVGRoot(depth, rootSeen, t.Name.Local); err != nil {
				return err
			}
			if depth == 0 {
				rootSeen = true
			}
			depth++
			if err := checkSVGElement(t); err != nil {
				return err
			}
			if strings.EqualFold(t.Name.Local, svgStyleName) {
				inStyle = true
			}
		case xml.EndElement:
			depth--
			if !inStyle {
				continue
			}
			inStyle = false
			if err := checkSVGCSS(styleBuf.String(), true); err != nil {
				return err
			}
			styleBuf.Reset()
		case xml.CharData:
			if inStyle {
				styleBuf.Write(t)
			}
		}
	}
	if !rootSeen {
		return fmt.Errorf("%w: SVG has no root element", ErrInvalidImage)
	}
	return nil
}

func checkSVGRoot(depth int, rootSeen bool, local string) error {
	if depth != 0 {
		return nil
	}
	if rootSeen || !strings.EqualFold(local, "svg") {
		return fmt.Errorf("%w: SVG root element must be <svg>", ErrInvalidImage)
	}
	return nil
}

// checkSVGDirective permits a plain external DOCTYPE declaration such as the
// standard SVG 1.1 header, while rejecting internal DTD subsets ([...]) and
// entity declarations that could smuggle elements or expand in libxml2.
func checkSVGDirective(d xml.Directive) error {
	trimmed := bytes.TrimSpace(d)
	const doctype = "doctype"
	if len(trimmed) < len(doctype)+1 || !bytes.EqualFold(trimmed[:len(doctype)], []byte(doctype)) || !isCSSWhitespace(trimmed[len(doctype)]) {
		return fmt.Errorf("%w: SVG XML directive is not accepted", ErrInvalidImage)
	}
	if bytes.IndexByte(trimmed, '[') >= 0 {
		return fmt.Errorf("%w: SVG DTD internal subset is not accepted", ErrInvalidImage)
	}
	lower := bytes.ToLower(trimmed)
	if bytes.Contains(lower, []byte("entity")) || bytes.Contains(lower, []byte("data:")) {
		return fmt.Errorf("%w: SVG DTD directive is not accepted", ErrInvalidImage)
	}
	return nil
}

func isSVGNamespace(space string) bool {
	return space == "" || space == svgNamespace
}

func checkSVGElement(elem xml.StartElement) error {
	local := elem.Name.Local
	if isSVGNamespace(elem.Name.Space) && strings.EqualFold(local, "image") {
		return fmt.Errorf("%w: SVG <image> elements are not accepted", ErrInvalidImage)
	}
	if elem.Name.Space == xincludeNamespace || strings.EqualFold(local, "include") {
		return fmt.Errorf("%w: SVG XInclude elements are not accepted", ErrInvalidImage)
	}
	for _, attr := range elem.Attr {
		if attr.Name.Space == "xmlns" || (attr.Name.Space == "" && attr.Name.Local == "xmlns") {
			continue
		}
		if strings.EqualFold(attr.Name.Local, "href") {
			if err := checkSVGHref(local, attr.Value); err != nil {
				return err
			}
			continue
		}
		forbidAtImport := strings.EqualFold(attr.Name.Local, svgStyleName)
		if err := checkSVGCSS(attr.Value, forbidAtImport); err != nil {
			return err
		}
	}
	return nil
}

func checkSVGHref(elemLocal, raw string) error {
	val := strings.Trim(raw, cssWhitespace)
	if strings.EqualFold(elemLocal, "a") {
		if len(val) >= len("data:") && strings.EqualFold(val[:len("data:")], "data:") {
			return fmt.Errorf("%w: SVG data: href is not accepted", ErrInvalidImage)
		}
		return nil
	}
	if !strings.HasPrefix(val, "#") {
		return fmt.Errorf("%w: SVG <%s> href must reference an internal fragment", ErrInvalidImage, elemLocal)
	}
	return nil
}

// checkSVGCSS rejects CSS that can load an external or embedded resource: any
// url(...) whose decoded target is not an internal #fragment, and (when
// forbidAtImport is true) any @import rule. Comments and quoted strings are
// NOT skipped at the top level so XML attribute-value normalization differences
// between Go's encoding/xml and libxml2 (such as literal LF/CR or '/*' inside
// strings) cannot hide a url() or @import token behind a parser differential.
// CSS escape sequences are decoded per CSS Syntax Level 3 so obfuscated forms
// cannot slip past.
func checkSVGCSS(s string, forbidAtImport bool) error {
	for i := 0; i < len(s); {
		if s[i] == '@' {
			i++
			if !forbidAtImport || !isCSSIdentStart(s, i) {
				continue
			}
			ident, next := readCSSIdent(s, i)
			if strings.EqualFold(ident, "import") {
				return fmt.Errorf("%w: SVG CSS @import is not accepted", ErrInvalidImage)
			}
			i = next
			continue
		}
		if !isCSSIdentStart(s, i) {
			i++
			continue
		}
		ident, next := readCSSIdent(s, i)
		if next < len(s) && s[next] == '(' && strings.EqualFold(ident, "url") {
			after, ok := scanCSSFragmentURL(s, next+1)
			if !ok {
				return fmt.Errorf("%w: SVG CSS url() must reference an internal fragment", ErrInvalidImage)
			}
			i = after
			continue
		}
		i = next
	}
	return nil
}

func isCSSWhitespace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\f'
}

func isCSSNewline(b byte) bool {
	return b == '\n' || b == '\r' || b == '\f'
}

func isCSSValidEscape(s string, i int) bool {
	return i < len(s) && s[i] == '\\' && i+1 < len(s) && !isCSSNewline(s[i+1])
}

func isCSSIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_' || b >= 0x80
}

func isCSSIdentContinueByte(b byte) bool {
	return isCSSIdentByte(b) || (b >= '0' && b <= '9') || b == '-'
}

// isCSSIdentStart reports whether s[i:] starts a CSS identifier sequence
// (CSS Syntax Level 3 §4.3.10).
func isCSSIdentStart(s string, i int) bool {
	if i >= len(s) {
		return false
	}
	if isCSSIdentByte(s[i]) {
		return true
	}
	if s[i] == '\\' {
		return isCSSValidEscape(s, i)
	}
	if s[i] == '-' && i+1 < len(s) {
		return isCSSIdentByte(s[i+1]) || s[i+1] == '-' || isCSSValidEscape(s, i+1)
	}
	return false
}

func hexVal(b byte) (rune, bool) {
	switch {
	case b >= '0' && b <= '9':
		return rune(b - '0'), true
	case b >= 'a' && b <= 'f':
		return rune(b-'a') + 10, true
	case b >= 'A' && b <= 'F':
		return rune(b-'A') + 10, true
	default:
		return 0, false
	}
}

// decodeCSSEscape decodes a valid CSS escape starting at s[i] == '\\'
// (CSS Syntax Level 3 §4.3.7).
func decodeCSSEscape(s string, i int) (rune, int) {
	j := i + 1
	val, ok := hexVal(s[j])
	if !ok {
		r, size := utf8.DecodeRuneInString(s[j:])
		return r, j + size
	}
	j++
	for digits := 1; digits < 6 && j < len(s); digits++ {
		d, ok := hexVal(s[j])
		if !ok {
			break
		}
		val = val*16 + d
		j++
	}
	j = skipCSSEscapeSpace(s, j)
	if val == 0 || val > utf8.MaxRune || (val >= 0xd800 && val <= 0xdfff) {
		return utf8.RuneError, j
	}
	return val, j
}

func skipCSSEscapeSpace(s string, j int) int {
	if j >= len(s) || !isCSSWhitespace(s[j]) {
		return j
	}
	if s[j] == '\r' && j+1 < len(s) && s[j+1] == '\n' {
		return j + 2
	}
	return j + 1
}

func readCSSIdent(s string, i int) (string, int) {
	var b strings.Builder
	for i < len(s) {
		if isCSSIdentContinueByte(s[i]) {
			r, size := utf8.DecodeRuneInString(s[i:])
			b.WriteRune(r)
			i += size
			continue
		}
		if isCSSValidEscape(s, i) {
			r, next := decodeCSSEscape(s, i)
			b.WriteRune(r)
			i = next
			continue
		}
		break
	}
	return b.String(), i
}

// readCSSString reads a CSS quoted string starting at s[i] (CSS Syntax Level 3
// §4.3.5). Unescaped newlines terminate the string without consuming the
// newline; closed reports whether a matching closing quote was found.
func readCSSString(s string, i int) (string, int, bool) {
	quote := s[i]
	var b strings.Builder
	for j := i + 1; j < len(s); {
		c := s[j]
		if c == quote {
			return b.String(), j + 1, true
		}
		if isCSSNewline(c) {
			return b.String(), j, false
		}
		if c != '\\' {
			b.WriteByte(c)
			j++
			continue
		}
		if j+1 >= len(s) {
			return b.String(), len(s), false
		}
		if isCSSNewline(s[j+1]) {
			if s[j+1] == '\r' && j+2 < len(s) && s[j+2] == '\n' {
				j += 3
			} else {
				j += 2
			}
			continue
		}
		r, next := decodeCSSEscape(s, j)
		b.WriteRune(r)
		j = next
	}
	return b.String(), len(s), false
}

func skipCSSSpace(s string, i int) int {
	for i < len(s) && isCSSWhitespace(s[i]) {
		i++
	}
	return i
}

// isSafeSVGFragment reports whether val is a clean internal "#id" reference
// containing only SVG/XML fragment identifier characters (no whitespace,
// quotes, parens, semicolons, or slashes that could span across CSS tokens).
func isSafeSVGFragment(val string) bool {
	if len(val) < 2 || val[0] != '#' {
		return false
	}
	for _, r := range val[1:] {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9'):
		case r == '-' || r == '_' || r == '.' || r == ':':
		case r >= 0x80 && r != utf8.RuneError:
		default:
			return false
		}
	}
	return true
}

// scanCSSFragmentURL consumes the body and closing ')' of a CSS url(...)
// function starting right after '('. It reports true only when the decoded URL
// is a clean internal #fragment reference and the url(...) closes cleanly.
func scanCSSFragmentURL(s string, i int) (int, bool) {
	i = skipCSSSpace(s, i)
	if i >= len(s) {
		return 0, false
	}
	if s[i] == '"' || s[i] == '\'' {
		val, next, closed := readCSSString(s, i)
		if !closed || !isSafeSVGFragment(strings.Trim(val, cssWhitespace)) {
			return 0, false
		}
		next = skipCSSSpace(s, next)
		if next >= len(s) || s[next] != ')' {
			return 0, false
		}
		return next + 1, true
	}

	var b strings.Builder
	for i < len(s) {
		c := s[i]
		if c == ')' {
			return i + 1, isSafeSVGFragment(strings.Trim(b.String(), cssWhitespace))
		}
		if c == '"' || c == '\'' || c == '(' {
			return 0, false
		}
		if c == '\\' {
			if !isCSSValidEscape(s, i) {
				return 0, false
			}
			r, next := decodeCSSEscape(s, i)
			b.WriteRune(r)
			i = next
			continue
		}
		b.WriteByte(c)
		i++
	}
	return 0, false
}

// svgCharsetReader accepts UTF-8, US-ASCII, and ISO-8859-1 so real SVG exports
// declaring those encodings still parse, while rejecting encodings that could
// hide markup behind an encoding differential.
func svgCharsetReader(charset string, input io.Reader) (io.Reader, error) {
	switch strings.ToLower(strings.TrimSpace(charset)) {
	case "utf-8", "utf8":
		return input, nil
	case "us-ascii", "ascii":
		return &asciiReader{r: input}, nil
	case "iso-8859-1", "latin1", "latin-1":
		return &latin1Reader{r: input}, nil
	default:
		return nil, fmt.Errorf("unsupported SVG character encoding %q", charset)
	}
}

type asciiReader struct {
	r io.Reader
}

func (a *asciiReader) Read(p []byte) (int, error) {
	n, err := a.r.Read(p)
	for _, b := range p[:n] {
		if b >= 0x80 {
			return n, errors.New("non-ASCII byte in US-ASCII SVG")
		}
	}
	return n, err
}

type latin1Reader struct {
	r       io.Reader
	src     [512]byte
	pending byte
	hasPend bool
}

func (l *latin1Reader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	n := 0
	if l.hasPend {
		p[0] = l.pending
		l.hasPend = false
		n = 1
		if n == len(p) {
			return n, nil
		}
	}
	want := min(max((len(p)-n)/2, 1), len(l.src))
	nr, err := l.r.Read(l.src[:want])
	for _, b := range l.src[:nr] {
		if b < 0x80 {
			p[n] = b
			n++
			continue
		}
		p[n] = 0xc0 | (b >> 6)
		n++
		second := 0x80 | (b & 0x3f)
		if n < len(p) {
			p[n] = second
			n++
		} else {
			l.pending = second
			l.hasPend = true
		}
	}
	if l.hasPend && errors.Is(err, io.EOF) {
		err = nil
	}
	return n, err
}
