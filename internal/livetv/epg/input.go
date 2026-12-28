package epg

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding/charmap"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// The readers between a document's bytes and the XML decoder, in the order
// a parse stacks them: pumpReader, gzipMembers and boundedReader (parser.go)
// for a compressed body, then decodeText, the guard, and streamError.

// pumpReader reads its source on a goroutine of its own, so a read that
// never returns (a file on a mount that hangs) cannot keep the parse past
// its time: Read answers ctx's end at once. The goroutine stops when ctx
// ends, or, if it is inside a read then, when that read returns, which
// closing the source makes happen.
type pumpReader struct {
	ctx    context.Context //nolint:containedctx // bounds one parse's reads
	chunks chan chunk
	cur    []byte
	err    error
}

type chunk struct {
	data []byte
	err  error
}

const pumpChunk = 64 << 10

func newPumpReader(ctx context.Context, r io.Reader) *pumpReader {
	p := &pumpReader{ctx: ctx, chunks: make(chan chunk, 1)}
	go func() {
		for {
			buf := make([]byte, pumpChunk)
			n, err := r.Read(buf)
			select {
			case p.chunks <- chunk{data: buf[:n], err: err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	return p
}

func (p *pumpReader) Read(b []byte) (int, error) {
	for len(p.cur) == 0 {
		if p.err != nil {
			return 0, p.err
		}
		select {
		case c := <-p.chunks:
			p.cur, p.err = c.data, c.err
		case <-p.ctx.Done():
			return 0, p.ctx.Err()
		}
	}
	n := copy(b, p.cur)
	p.cur = p.cur[n:]
	return n, nil
}

// gzipMembers reads a gzip body member by member: another member is read
// on, and zero bytes after the last one, which some servers pad a body
// with, end it; anything else after a member is refused.
type gzipMembers struct {
	gz   *gzip.Reader
	wire *bufio.Reader
}

func newGzipMembers(wire *bufio.Reader) (*gzipMembers, error) {
	gz, err := gzip.NewReader(wire)
	if err != nil {
		return nil, gzipError(err)
	}
	gz.Multistream(false)
	return &gzipMembers{gz: gz, wire: wire}, nil
}

func (g *gzipMembers) Read(b []byte) (int, error) {
	for {
		n, err := g.gz.Read(b)
		if !errors.Is(err, io.EOF) {
			if err != nil {
				err = gzipError(err)
			}
			return n, err
		}
		next, peekErr := g.wire.Peek(2)
		switch {
		case peekErr != nil && !errors.Is(peekErr, io.EOF):
			// Peek consumes the error. A second read could hide a failure
			// from the enclosing gzip stream or the HTTP transfer.
			return n, gzipError(peekErr)
		case len(next) == 0 && errors.Is(peekErr, io.EOF):
			return n, io.EOF
		case len(next) == 2 && next[0] == 0x1f && next[1] == 0x8b:
			if err := g.gz.Reset(g.wire); err != nil {
				return n, gzipError(err)
			}
			g.gz.Multistream(false)
		default:
			if err := zerosToTheEnd(g.wire); err != nil {
				return n, err
			}
			return n, io.EOF
		}
		if n > 0 {
			return n, nil
		}
	}
}

// zerosToTheEnd reads what is left of r and refuses it unless every byte is
// zero.
func zerosToTheEnd(r io.Reader) error {
	buf := make([]byte, 32<<10)
	for {
		n, err := r.Read(buf)
		if bytes.ContainsFunc(buf[:n], func(r rune) bool { return r != 0 }) {
			return refused(ReasonCompression)
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return gzipError(err)
		}
	}
}

// gzipError turns a corrupt compressed stream into a refusal. What the
// stream under it failed with stays as it is: a refusal from the wire's
// bound, the end of the parse, and a transfer that stalled, dropped or was
// refused (the opener's errors), which is no fault of the format.
func gzipError(err error) error {
	if _, ok := errors.AsType[*RefusedError](err); ok || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, livetv.ErrUpstreamUnavailable) || errors.Is(err, livetv.ErrUpstreamDenied) {
		return err
	}
	return refused(ReasonCompression)
}

// declaration finds the encoding a document's XML declaration names.
var declaration = regexp.MustCompile(`^(?:\x{FEFF})?\s*<\?xml\s[^>]*?\bencoding\s*=\s*["']([^"']*)["']`)

// singleByte are the single-byte encodings guide documents are written in
// beside UTF-8, by the labels a declaration gives them.
var singleByte = map[string]*charmap.Charmap{
	"iso-8859-1": charmap.ISO8859_1, "iso8859-1": charmap.ISO8859_1, "latin1": charmap.ISO8859_1, "latin-1": charmap.ISO8859_1,
	"iso-8859-15": charmap.ISO8859_15, "latin9": charmap.ISO8859_15,
	"windows-1252": charmap.Windows1252, "cp1252": charmap.Windows1252,
}

// encodingLabel is a declaration's encoding as both readers compare it:
// the one reading of a label, for decodeText's first look and for the
// decoder's own.
func encodingLabel(label string) string { return strings.ToLower(strings.TrimSpace(label)) }

// sameEncoding reports whether two labels, read by encodingLabel, name one
// encoding.
func sameEncoding(a, b string) bool {
	if isUTF8Label(a) || isUTF8Label(b) {
		return isUTF8Label(a) && isUTF8Label(b)
	}
	return singleByte[a] != nil && singleByte[a] == singleByte[b]
}

func isUTF8Label(label string) bool {
	switch label {
	case "", "utf-8", "utf8", "us-ascii", "ascii":
		return true
	}
	return false
}

// decodeText makes a document's text UTF-8 before anything counts it, by
// the encoding its declaration names: a single-byte text is decoded, so the
// guard bounds what the decoder will hold and not the fewer bytes it came
// in. Every byte that is not UTF-8, and every character XML does not allow, is
// dropped (validUTF8), so one stray byte costs its own character and not the
// document. Any other encoding,
// and a document that starts with a UTF-16 byte order mark, is refused.
//
// It answers the encoding it decoded by, for decodedCharset: the decoder
// reads the declaration itself, and refuses a document whose declaration
// it reads as another encoding than this first look did.
func decodeText(r io.Reader) (io.Reader, string, error) {
	buffered := bufio.NewReaderSize(r, 4<<10)
	head, err := buffered.Peek(1 << 10)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, bufio.ErrBufferFull) {
		return nil, "", err
	}
	if bytes.HasPrefix(head, []byte{0xfe, 0xff}) || bytes.HasPrefix(head, []byte{0xff, 0xfe}) {
		return nil, "", refused(ReasonCharset)
	}
	label := ""
	if m := declaration.FindSubmatch(head); m != nil {
		label = encodingLabel(string(m[1]))
	}
	switch {
	case isUTF8Label(label):
		return &validUTF8{r: buffered}, label, nil
	case singleByte[label] != nil:
		return &validUTF8{r: singleByte[label].NewDecoder().Reader(buffered)}, label, nil
	}
	return nil, "", refused(ReasonCharset)
}

// decodedCharset is the decoder's CharsetReader for a text decodeText
// decoded by the encoding decoded: the text is UTF-8 already when the
// decoder reads the same encoding in the declaration, and is refused when
// it reads another, which decodeText's first look missed (a declaration
// past the first kibibyte) and whose characters it would have dropped.
func decodedCharset(decoded string) func(label string, input io.Reader) (io.Reader, error) {
	return func(label string, input io.Reader) (io.Reader, error) {
		if sameEncoding(encodingLabel(label), decoded) {
			return input, nil
		}
		return nil, refused(ReasonCharset)
	}
}

// validUTF8 passes UTF-8 through and drops every byte that is not part of
// a valid sequence, and every character XML 1.0 does not allow, for which the
// decoder would refuse the document.
type validUTF8 struct {
	r   io.Reader
	in  []byte
	out []byte
	err error
}

func (v *validUTF8) Read(b []byte) (int, error) {
	for len(v.out) == 0 {
		if v.err != nil {
			return 0, v.err
		}
		buf := make([]byte, 32<<10)
		n, err := v.r.Read(buf)
		v.in = append(v.in, buf[:n]...)
		v.err = err
		v.out = v.keepValid(err != nil)
	}
	n := copy(b, v.out)
	v.out = v.out[n:]
	return n, nil
}

// keepValid moves the valid part of in to a new slice, leaving in only an
// incomplete sequence at its end that the next read may complete; at the
// end of the stream that goes too.
func (v *validUTF8) keepValid(ended bool) []byte {
	out := make([]byte, 0, len(v.in))
	i := 0
	for i < len(v.in) {
		if c := v.in[i]; c < utf8.RuneSelf {
			if c >= ' ' || c == '\t' || c == '\n' || c == '\r' {
				out = append(out, c)
			}
			i++
			continue
		}
		r, size := utf8.DecodeRune(v.in[i:])
		if r == utf8.RuneError && size <= 1 {
			if !ended && !utf8.FullRune(v.in[i:]) {
				break
			}
			i++
			continue
		}
		if r != 0xFFFE && r != 0xFFFF {
			out = append(out, v.in[i:i+size]...)
		}
		i += size
	}
	v.in = append(v.in[:0], v.in[i:]...)
	return out
}

// streamError marks an error of the stream under the decoder, which the
// decoder hands back as it got it, apart from the decoder's own.
type streamError struct{ err error }

func (e *streamError) Error() string { return e.err.Error() }
func (e *streamError) Unwrap() error { return e.err }

// streamErrors marks every error its reader returns but the end.
type streamErrors struct{ r io.Reader }

func (s streamErrors) Read(b []byte) (int, error) {
	n, err := s.r.Read(b)
	if err != nil && !errors.Is(err, io.EOF) {
		err = &streamError{err: err}
	}
	return n, err
}
