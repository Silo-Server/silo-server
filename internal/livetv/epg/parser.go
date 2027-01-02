package epg

import (
	"bufio"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"io"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/tv/programkind"
)

// Limits bound one parse. The zero value of a member means its default
// from internal/livetv; tests set small ones.
type Limits struct {
	// CompressedBytes bounds a gzip document as read; ExpandedBytes bounds
	// the XML text, compressed or not.
	CompressedBytes, ExpandedBytes int64
	// MaxRatio bounds how many times larger the XML text may be than the
	// compressed bytes read so far, once it is past ratioFloor: a document
	// that expands like a bomb stops early instead of at ExpandedBytes.
	MaxRatio int64
	// TokenBytes bounds one piece of markup or text: a tag with its
	// attributes, a run of text, a comment, a field's text.
	TokenBytes int
	Depth      int
	Channels   int
	Programs   int
	// ParseTime bounds the whole parse, slow bodies included.
	ParseTime time.Duration
}

// DefaultMaxRatio is how far a compressed document may expand. Guide
// documents compress about tenfold; a hundredfold is a bomb.
const DefaultMaxRatio = 100

// ratioFloor is how much XML text is read before the ratio is judged: the
// first blocks of a stream say little about the rest.
const ratioFloor = 1 << 20

func (l Limits) withDefaults() Limits {
	if l.CompressedBytes <= 0 {
		l.CompressedBytes = livetv.MaxGuideCompressedBytes
	}
	if l.ExpandedBytes <= 0 {
		l.ExpandedBytes = livetv.MaxGuideExpandedBytes
	}
	if l.MaxRatio <= 0 {
		l.MaxRatio = DefaultMaxRatio
	}
	if l.TokenBytes <= 0 {
		l.TokenBytes = livetv.MaxGuideTokenBytes
	}
	if l.Depth <= 0 {
		l.Depth = livetv.MaxGuideDepth
	}
	if l.Channels <= 0 {
		l.Channels = livetv.MaxGuideChannels
	}
	if l.Programs <= 0 {
		l.Programs = livetv.MaxGuidePrograms
	}
	if l.ParseTime <= 0 {
		l.ParseTime = livetv.MaxGuideParseTime
	}
	return l
}

// Why a document is refused. Each is logged with the refusal and maps to
// one of the refresh failure codes (RefusedError.Code).
const (
	ReasonCompressedSize = "compressed_size"
	ReasonExpandedSize   = "expanded_size"
	ReasonRatio          = "compression_ratio"
	ReasonToken          = "token_size"
	ReasonDepth          = "nesting_depth"
	ReasonChannels       = "channel_count"
	ReasonPrograms       = "program_count"
	ReasonDTD            = "dtd"
	ReasonSyntax         = "syntax"
	ReasonNotGuide       = "not_a_guide"
	ReasonCharset        = "charset"
	ReasonCompression    = "compression"
	ReasonParseTime      = "parse_time"
)

// RefusedError is a document the parser stopped reading at a bound or
// could not read as a guide. It is livetv.ErrInvalid, and carries nothing
// of the document.
type RefusedError struct{ Reason string }

func (e *RefusedError) Error() string { return "epg: guide document refused: " + e.Reason }
func (e *RefusedError) Unwrap() error { return livetv.ErrInvalid }

// Code is the refresh failure code an administrator is shown.
func (e *RefusedError) Code() string {
	switch e.Reason {
	case ReasonCompressedSize, ReasonExpandedSize, ReasonRatio, ReasonToken, ReasonDepth, ReasonChannels, ReasonPrograms:
		return livetv.FailureTooLarge
	case ReasonParseTime:
		return livetv.FailureUnreachable
	}
	return livetv.FailureUnsupportedFormat
}

func refused(reason string) error { return &RefusedError{Reason: reason} }

// SkipReason says why one program was left out of a document that was
// read.
type SkipReason string

const (
	SkipNoChannel     SkipReason = "no_channel"
	SkipBadStart      SkipReason = "bad_start"
	SkipBadStop       SkipReason = "bad_stop"
	SkipNotAfterStart SkipReason = "not_after_start"
	// SkipNoEnd is a program with no stop time and no later program on its
	// channel to end at.
	SkipNoEnd SkipReason = "no_end"
)

// Trims of what one entry keeps. Beyond them the rest is dropped and the
// entry kept: they bound memory, not the document.
const (
	maxDisplayNames = 16
	maxCategories   = 32
)

// Parser streams an XMLTV document into a sink under its bounds: it never
// holds the document, refuses a DTD, and stops with ErrInvalid at any bound.
// It expands gzip itself and counts the expanded bytes.
type Parser struct {
	Limits Limits
}

// ParseCounted reads a document into sink and counts the programs it left
// out, by reason.
//
// A channel is sent to the sink on its first element, and again with the
// names of both when a later element of the same id adds a display name: a
// sink keeps the last it got of each key. Programs are sent as they are
// read, except those with no stop time, which are sent at the end of the
// document once the next start on their channel is known.
func (p *Parser) ParseCounted(ctx context.Context, r io.Reader, sink livetv.GuideSink) (livetv.GuideStats, map[SkipReason]int, error) {
	limits := p.Limits.withDefaults()
	parseCtx, cancel := context.WithTimeout(ctx, limits.ParseTime)
	defer cancel()
	run := &parse{limits: limits, sink: sink, skips: map[SkipReason]int{}, channels: map[string]*channelEntry{}, starts: map[string][]int64{}}
	err := run.read(parseCtx, r)
	if err == nil {
		err = run.finish()
	}
	if err != nil {
		switch {
		case ctx.Err() != nil:
			// The caller ended the parse (a server shutting down): that is
			// its answer, not the document's fault.
			err = ctx.Err()
		case parseCtx.Err() != nil && !errors.As(err, new(*RefusedError)):
			err = refused(ReasonParseTime)
		}
		return livetv.GuideStats{}, nil, err
	}
	return run.stats, run.skips, nil
}

type channelEntry struct {
	names []string
	// icon is the first declaration's icon that names one: a later
	// declaration of the id adds names, never its own icon.
	icon string
	// declarations counts the elements that declared the id; declared
	// holds each one's first name, at most livetv.MaxDeclaredNames.
	declarations int
	declared     []string
}

// declare counts one more element of the id, with its first name.
func (e *channelEntry) declare(c *channelBuild) {
	if len(c.names) == 0 {
		// It says nothing of which channel it is.
		return
	}
	e.declarations++
	if len(e.declared) < livetv.MaxDeclaredNames {
		e.declared = append(e.declared, c.names[0])
	}
}

func (e *channelEntry) channel(key string) livetv.GuideChannel {
	return livetv.GuideChannel{Key: key, DisplayNames: slices.Clone(e.names), Icon: livetv.NewSecret(e.icon),
		Declarations: e.declarations, Declared: slices.Clone(e.declared)}
}

type parse struct {
	limits Limits
	sink   livetv.GuideSink
	stats  livetv.GuideStats
	skips  map[SkipReason]int
	// channels are the ids seen, for the bound and to send each once.
	channels map[string]*channelEntry
	// starts are each channel's program starts, in Unix seconds, so a
	// program without a stop can end at the next one.
	starts map[string][]int64
	// open are programs without a stop time, sent at the end.
	open     []livetv.GuideProgram
	elements int

	// Where the decoder is: the open elements, and the entry and field
	// being collected.
	stack    []string
	channel  *channelBuild
	program  *programBuild
	field    *fieldBuild
	rootSeen bool
}

// elementProgram is the format's name for a program's element.
const elementProgram = "programme" //nolint:misspell // the element's name in the format

// read decodes the document into the sink.
func (p *parse) read(ctx context.Context, r io.Reader) error {
	expanded, err := p.expand(ctx, r)
	if err != nil {
		return err
	}
	text, decoded, err := decodeText(expanded)
	if err != nil {
		return err
	}
	decoder := xml.NewDecoder(streamErrors{r: newGuard(text, p.limits.TokenBytes)})
	decoder.Strict = true
	// The named entities of HTML, which some documents use, as fixed text:
	// no entity a document declares is ever expanded, since a document type
	// with declarations is refused (directive).
	decoder.Entity = xml.HTMLEntity
	decoder.CharsetReader = decodedCharset(decoded)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			if !p.rootSeen {
				return refused(ReasonNotGuide)
			}
			return nil
		}
		if err != nil {
			return decodeError(ctx, err)
		}
		switch t := token.(type) {
		case xml.Directive:
			err = directive(t)
		case xml.StartElement:
			err = p.start(t)
		case xml.CharData:
			err = p.text(t)
		case xml.EndElement:
			err = p.end()
		}
		if err != nil {
			return err
		}
	}
}

// decodeError is the error a decoder's failure stops the parse with: the
// stream's own (a bound, the parse's end, or a failure the opener has
// already made one of the contract's errors) as it is, and every failure
// of the decoder's own a refusal of the document.
func decodeError(ctx context.Context, err error) error {
	if stream, ok := errors.AsType[*streamError](err); ok {
		return stream.err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if strings.Contains(err.Error(), "charset") {
		// The decoder reports a refused character set in text.
		return refused(ReasonCharset)
	}
	// Malformed markup, and what the decoder will not read: another XML
	// version, a document type it cannot follow.
	return refused(ReasonSyntax)
}

// directive allows a document type that names an external definition,
// which is never fetched and changes nothing, and refuses one with
// declarations of its own, so no entity it declares can expand.
func directive(t xml.Directive) error {
	if !bytes.HasPrefix(bytes.ToUpper(bytes.TrimSpace(t)), []byte("DOCTYPE")) || bytes.ContainsRune(t, '[') {
		return refused(ReasonDTD)
	}
	return nil
}

func (p *parse) start(t xml.StartElement) error {
	p.stack = append(p.stack, t.Name.Local)
	depth := len(p.stack)
	if depth > p.limits.Depth {
		return refused(ReasonDepth)
	}
	switch {
	case depth == 1:
		if t.Name.Local != "tv" || p.rootSeen {
			return refused(ReasonNotGuide)
		}
		p.rootSeen = true
	case depth == 2 && t.Name.Local == "channel":
		p.channel = &channelBuild{id: attr(t, "id")}
	case depth == 2 && t.Name.Local == elementProgram:
		p.elements++
		if p.elements > p.limits.Programs {
			return refused(ReasonPrograms)
		}
		p.program = &programBuild{start: attr(t, "start"), stop: attr(t, "stop"), channel: attr(t, "channel")}
	case depth == 3 && p.channel != nil:
		p.field = p.channel.field(t, depth)
	case depth == 3 && p.program != nil:
		p.field = p.program.field(t, depth)
	case depth == 4 && p.program != nil && p.stack[2] == "rating" && t.Name.Local == "value":
		program := p.program
		p.field = &fieldBuild{depth: depth, done: func(s string) {
			if program.rating == "" {
				program.rating = s
			}
		}}
	case depth == 4 && p.program != nil && p.stack[2] == "star-rating" && t.Name.Local == "value":
		program := p.program
		p.field = &fieldBuild{depth: depth, done: func(s string) {
			if program.starRating == "" {
				program.starRating = starRating(s)
			}
		}}
	case depth == 4 && p.program != nil && p.stack[2] == "credits" && creditRoles[t.Name.Local] &&
		len(p.program.credits) < livetv.MaxGuideCredits:
		// Credits past the bound are not read at all.
		program, role, character := p.program, t.Name.Local, ""
		if role == "actor" {
			character = attr(t, "role")
		}
		p.field = &fieldBuild{depth: depth, done: func(s string) { program.credit(role, s, character) }}
	}
	return nil
}

func (p *parse) text(t xml.CharData) error {
	if p.field == nil || len(p.stack) != p.field.depth {
		return nil
	}
	if p.field.text.Len()+len(t) > p.limits.TokenBytes {
		return refused(ReasonToken)
	}
	p.field.text.Write(t)
	return nil
}

func (p *parse) end() error {
	depth := len(p.stack)
	p.stack = p.stack[:depth-1]
	switch {
	case p.field != nil && depth == p.field.depth:
		p.field.done(cleanText(p.field.text.String()))
		p.field = nil
	case depth == 2 && p.channel != nil:
		channel := p.channel
		p.channel = nil
		return p.addChannel(channel)
	case depth == 2 && p.program != nil:
		program := p.program
		p.program = nil
		return p.addProgram(program)
	}
	return nil
}

// A server may gzip an HTTP response containing an already compressed
// .xml.gz file. Detect both by their bytes, just as for a mounted guide.
func (p *parse) expand(ctx context.Context, r io.Reader) (io.Reader, error) {
	buffered := bufio.NewReaderSize(newPumpReader(ctx, r), 64<<10)
	var wire *boundedReader
	for layers := 0; ; layers++ {
		head, err := buffered.Peek(2)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		if len(head) < 2 || head[0] != 0x1f || head[1] != 0x8b {
			return &boundedReader{r: buffered, limit: p.limits.ExpandedBytes, reason: ReasonExpandedSize, wire: wire, maxRatio: p.limits.MaxRatio}, nil
		}
		if layers == 2 {
			return nil, refused(ReasonCompression)
		}
		wire = &boundedReader{r: buffered, limit: p.limits.CompressedBytes, reason: ReasonCompressedSize, wire: wire, maxRatio: p.limits.MaxRatio}
		// Through a buffered reader the gzip reader takes each member's
		// bytes and no more, so what follows a member can be looked at.
		members, err := newGzipMembers(bufio.NewReader(wire))
		if err != nil {
			return nil, err
		}
		buffered = bufio.NewReader(members)
	}
}

func (p *parse) addChannel(c *channelBuild) error {
	key := livetv.BoundKey(strings.TrimSpace(c.id))
	if key == "" {
		return nil
	}
	if entry, ok := p.channels[key]; ok {
		// A second element of one id adds its names to the first and is
		// counted, and the channel is sent again: a sink keeps the last.
		for _, name := range c.names {
			if len(entry.names) < maxDisplayNames && !slices.Contains(entry.names, name) {
				entry.names = append(entry.names, name)
			}
		}
		if entry.icon == "" {
			entry.icon = strings.TrimSpace(c.icon)
		}
		entry.declare(c)
		return p.sink.Channel(entry.channel(key))
	}
	if len(p.channels) >= p.limits.Channels {
		return refused(ReasonChannels)
	}
	entry := &channelEntry{names: c.names, icon: strings.TrimSpace(c.icon)}
	entry.declare(c)
	p.channels[key] = entry
	p.stats.Channels++
	return p.sink.Channel(entry.channel(key))
}

func (p *parse) addProgram(b *programBuild) error {
	key := livetv.BoundKey(strings.TrimSpace(b.channel))
	if key == "" {
		p.skip(SkipNoChannel)
		return nil
	}
	start, ok := ParseTime(b.start)
	if !ok {
		p.skip(SkipBadStart)
		return nil
	}
	program := b.program(key, start)
	p.starts[key] = append(p.starts[key], start.Unix())
	if strings.TrimSpace(b.stop) == "" {
		p.open = append(p.open, program)
		return nil
	}
	end, ok := ParseTime(b.stop)
	switch {
	case !ok:
		p.skip(SkipBadStop)
		return nil
	case !end.After(start):
		p.skip(SkipNotAfterStart)
		return nil
	}
	program.EndAt = end
	p.stats.Programs++
	return p.sink.Program(program)
}

// finish ends each program without a stop time at the next start on its
// channel, and sends it.
func (p *parse) finish() error {
	for key := range p.starts {
		slices.Sort(p.starts[key])
	}
	for _, program := range p.open {
		starts := p.starts[program.ChannelKey]
		at := program.StartAt.Unix()
		i, _ := slices.BinarySearch(starts, at+1)
		if i == len(starts) {
			p.skip(SkipNoEnd)
			continue
		}
		program.EndAt = time.Unix(starts[i], 0).UTC()
		p.stats.Programs++
		if err := p.sink.Program(program); err != nil {
			return err
		}
	}
	p.open = nil
	return nil
}

func (p *parse) skip(reason SkipReason) {
	p.stats.Skipped++
	p.skips[reason]++
}

type channelBuild struct {
	id, icon string
	names    []string
}

// field starts collecting a child of a channel element.
func (c *channelBuild) field(t xml.StartElement, depth int) *fieldBuild {
	switch t.Name.Local {
	case "display-name":
		return &fieldBuild{depth: depth, done: c.addName}
	case "icon":
		if c.icon == "" {
			c.icon = attr(t, "src")
		}
	}
	return nil
}

func (c *channelBuild) addName(name string) {
	if name != "" && len(c.names) < maxDisplayNames && !slices.Contains(c.names, name) {
		c.names = append(c.names, name)
	}
}

type programBuild struct {
	start, stop, channel         string
	title, subtitle, description string
	categories                   []string
	rating, icon                 string
	nsEpisode, onscreenEpisode   string
	isNew, isLive                bool
	date, language, starRating   string
	premiere, previouslyShown    bool
	credits                      []livetv.GuideCredit
	externalIDs                  []livetv.GuideExternalID
	still, backdrop, poster      imageBuild
}

// imageBuild is the best picture of one type read so far.
type imageBuild struct {
	address string
	rank    int
}

// offer keeps address when it ranks above what is kept: the first of equals
// stays.
func (i *imageBuild) offer(address string, rank int) {
	if address != "" && (i.address == "" || rank > i.rank) {
		i.address, i.rank = address, rank
	}
}

// image starts reading an <image>, whose text is its address. Of several
// pictures of a type, one of the type's own orientation is kept before one
// turned the other way, then the largest (size 1 to 3). A picture of
// another type, or of none, is not read: nothing says what it shows.
func (b *programBuild) image(t xml.StartElement, depth int) *fieldBuild {
	var target *imageBuild
	sideways := "P"
	switch strings.ToLower(strings.TrimSpace(attr(t, "type"))) {
	case "still":
		target = &b.still
	case "backdrop":
		target = &b.backdrop
	case "poster":
		target, sideways = &b.poster, "L"
	default:
		return nil
	}
	rank := 0
	if size := strings.TrimSpace(attr(t, "size")); size == "1" || size == "2" || size == "3" {
		rank = int(size[0] - '0')
	}
	if !strings.EqualFold(strings.TrimSpace(attr(t, "orient")), sideways) {
		rank += 10
	}
	return &fieldBuild{depth: depth, done: func(s string) { target.offer(imageAddress(s), rank) }}
}

// creditRoles are the people a guide's <credits> names, by element.
var creditRoles = map[string]bool{
	"director": true, "actor": true, "writer": true, "adapter": true, "producer": true, "composer": true,
	"editor": true, "presenter": true, "commentator": true, "guest": true,
}

// credit keeps one credit, the first MaxGuideCredits, each person in a
// role once.
func (b *programBuild) credit(role, name, character string) {
	name = shownText(name, livetv.MaxGuideCreditRunes)
	if name == "" || len(b.credits) >= livetv.MaxGuideCredits ||
		slices.ContainsFunc(b.credits, func(c livetv.GuideCredit) bool { return c.Role == role && c.Name == name }) {
		return
	}
	b.credits = append(b.credits, livetv.GuideCredit{Role: role, Name: name, Character: shownText(character, livetv.MaxGuideCreditRunes)})
}

// externalID keeps the first id of each system, MaxGuideExternalIDs in
// all.
func (b *programBuild) externalID(system, id string) {
	system, id = strings.TrimSpace(system), strings.TrimSpace(id)
	if system == "" || id == "" || len(system) > livetv.MaxGuideIDSystemBytes || len(id) > livetv.MaxGuideIDBytes ||
		strings.ContainsFunc(system+id, func(r rune) bool { return !visible(r) && r != ' ' }) ||
		len(b.externalIDs) >= livetv.MaxGuideExternalIDs ||
		slices.ContainsFunc(b.externalIDs, func(e livetv.GuideExternalID) bool { return e.System == system }) {
		return
	}
	b.externalIDs = append(b.externalIDs, livetv.GuideExternalID{System: system, ID: id})
}

// field starts collecting a child of a program's element.
func (b *programBuild) field(t xml.StartElement, depth int) *fieldBuild {
	set := func(target *string) *fieldBuild {
		return &fieldBuild{depth: depth, done: func(s string) {
			if *target == "" {
				*target = s
			}
		}}
	}
	switch t.Name.Local {
	case "title":
		return set(&b.title)
	case "sub-title":
		return set(&b.subtitle)
	case "desc":
		return set(&b.description)
	case "category":
		return &fieldBuild{depth: depth, done: func(s string) {
			s = cutText(s, livetv.MaxGuideCategoryRunes)
			if s != "" && len(b.categories) < maxCategories && !slices.Contains(b.categories, s) {
				b.categories = append(b.categories, s)
			}
		}}
	case "episode-num":
		switch system := strings.TrimSpace(attr(t, "system")); {
		case strings.EqualFold(system, "xmltv_ns"):
			return set(&b.nsEpisode)
		case system == "", strings.EqualFold(system, "onscreen"), strings.EqualFold(system, "SxxExx"):
			return set(&b.onscreenEpisode)
		default:
			// Another system's id for the program, kept for matching.
			return &fieldBuild{depth: depth, done: func(s string) { b.externalID(system, s) }}
		}
	case "date":
		return set(&b.date)
	case "language":
		return set(&b.language)
	case "premiere":
		b.premiere = true
	case "previously-shown":
		b.previouslyShown = true
	case "new":
		b.isNew = true
	case "live":
		b.isLive = true
	case "icon":
		if b.icon == "" {
			b.icon = imageAddress(attr(t, "src"))
		}
	case "image":
		return b.image(t, depth)
	}
	return nil
}

// starRating is a star rating's value when it is a number out of a scale
// ("7.5/10", "3.5 / 5", "3,5/5"), up to 100, or a bare number up to 10,
// written without spaces or trailing zeros; "" for anything else ("N/A",
// "0/0", "12/10", text). Only a number is shown beside a star.
func starRating(s string) string {
	number := func(s string) (float64, bool) {
		s = strings.ReplaceAll(strings.TrimSpace(s), ",", ".")
		if s == "" || strings.IndexFunc(s, func(r rune) bool { return (r < '0' || r > '9') && r != '.' }) >= 0 {
			return 0, false
		}
		v, err := strconv.ParseFloat(s, 64)
		return v, err == nil
	}
	text := func(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }
	score, scale, ratio := strings.Cut(s, "/")
	v, ok := number(score)
	if !ok {
		return ""
	}
	if !ratio {
		if v > 10 {
			return ""
		}
		return text(v)
	}
	of, ok := number(scale)
	if !ok || of <= 0 || of > 100 || v > of {
		return ""
	}
	return text(v) + "/" + text(of)
}

// imageAddress is a program icon's address when the server could fetch it:
// an http or https URL with a host and no credentials, of at most
// livetv.MaxGuideIconBytes. Anything else ("", an inline image, a relative
// path) is "", so the next icon is read instead and nothing is sealed or
// signed for an image that could never be served.
func imageAddress(src string) string {
	src = strings.TrimSpace(src)
	if src == "" || len(src) > livetv.MaxGuideIconBytes {
		return ""
	}
	u, err := url.Parse(src)
	if err != nil || livetv.CheckURL(u) != nil {
		return ""
	}
	return src
}

func (b *programBuild) program(key string, start time.Time) livetv.GuideProgram {
	title, live, isNew := withoutRaisedMarks(b.title)
	program := livetv.GuideProgram{
		ChannelKey:  key,
		StartAt:     start,
		Title:       cutText(title, livetv.MaxGuideTitleRunes),
		Subtitle:    cutText(b.subtitle, livetv.MaxGuideTitleRunes),
		Description: cutText(b.description, livetv.MaxGuideDescriptionRunes),
		Categories:  b.categories,
		Rating:      shownText(b.rating, livetv.MaxGuideRatingRunes),
		IsNew:       b.isNew || isNew,
		IsLive:      b.isLive || live,
		Icon:        livetv.NewSecret(strings.TrimSpace(b.icon)),
		Images: livetv.GuideImages{Still: livetv.NewSecret(b.still.address), Backdrop: livetv.NewSecret(b.backdrop.address),
			Poster: livetv.NewSecret(b.poster.address)},
		Date:            guideDate(b.date),
		Year:            guideYear(b.date),
		IsPremiere:      b.premiere,
		PreviouslyShown: b.previouslyShown,
		StarRating:      shownText(b.starRating, livetv.MaxGuideStarRating),
		Language:        shownText(b.language, livetv.MaxGuideLanguageRunes),
		Credits:         b.credits,
		ExternalIDs:     b.externalIDs,
	}
	// By system: the order a stored row reads back in.
	slices.SortFunc(program.ExternalIDs, func(a, b livetv.GuideExternalID) int { return strings.Compare(a.System, b.System) })
	season, episode, ok := xmltvNSEpisode(b.nsEpisode)
	if !ok {
		season, episode, ok = onscreenEpisode(b.onscreenEpisode)
	}
	if ok {
		program.SeasonNumber, program.EpisodeNumber = season, episode
	} else if s, e, rest, ok := programkind.CutEpisode(program.Description); ok {
		program.SeasonNumber, program.EpisodeNumber, program.Description = &s, &e, rest
	} else if s, e, rest, ok := programkind.CutTitleEpisode(program.Title); ok {
		program.SeasonNumber, program.EpisodeNumber, program.Title = &s, &e, rest
	}
	return program
}

type fieldBuild struct {
	depth int
	text  strings.Builder
	done  func(string)
}

func attr(t xml.StartElement, name string) string {
	for _, a := range t.Attr {
		if a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}

// guideYear is the year a guide's <date> begins with ("1995", "19950601",
// "1995-06-01"), 0 for none or one out of bounds.
func guideYear(date string) int {
	date = strings.TrimSpace(date)
	if len(date) < 4 {
		return 0
	}
	// A date goes on in digits or a dash ("19950601", "1995-06-01"): text
	// after the year ("1995xyz") is no date.
	if rest := date[4:]; rest != "" && (rest[0] < '0' || rest[0] > '9') && rest[0] != '-' {
		return 0
	}
	year, err := strconv.Atoi(date[:4])
	if err != nil || year < livetv.MinGuideYear || year > livetv.MaxGuideYear {
		return 0
	}
	return year
}

// guideDate is the day a guide's <date> names in full ("19950601",
// "1995-06-01", either with a time after it), as YYYY-MM-DD; "" for less
// than a day, a day that does not exist, or a year guideYear refuses.
func guideDate(date string) string {
	date = strings.TrimSpace(date)
	if guideYear(date) == 0 {
		return ""
	}
	for _, layout := range []string{"20060102", time.DateOnly} {
		if len(date) < len(layout) {
			continue
		}
		day, err := time.Parse(layout, date[:len(layout)])
		if err != nil {
			continue
		}
		if rest := date[len(layout):]; rest == "" || rest[0] == ' ' || rest[0] == 'T' || layout == "20060102" && rest[0] >= '0' && rest[0] <= '9' {
			return day.Format(time.DateOnly)
		}
	}
	return ""
}

// shownText is text as a viewer may see it: characters that do not show
// (controls, format characters other than the joiners some scripts need)
// dropped, whitespace folded, in NFC, and cut to at most limit runes, not
// within a character.
func shownText(s string, limit int) string {
	s = strings.Map(func(r rune) rune {
		if visible(r) || unicode.IsSpace(r) || r == zeroWidthJoiner || r == zeroWidthNonJoiner {
			return r
		}
		return -1
	}, s)
	s = norm.NFC.String(strings.Join(strings.Fields(s), " "))
	if strings.Trim(s, joiners+" ") == "" {
		// Joiners alone show nothing.
		return ""
	}
	return cutText(s, limit)
}

// cutText is s cut to at most limit runes, not within a character.
func cutText(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && (unicode.Is(unicode.Mn, runes[cut]) || unicode.Is(unicode.Me, runes[cut]) || runes[cut] == zeroWidthJoiner) {
		cut--
	}
	// A joiner joins nothing at the end of the text.
	return strings.TrimRight(string(runes[:cut]), joiners+" ")
}

const (
	zeroWidthNonJoiner = '\u200c'
	zeroWidthJoiner    = '\u200d'
	joiners            = string(zeroWidthNonJoiner) + string(zeroWidthJoiner)
)

// visible reports a character that shows: not a control or format
// character, nor the replacement for invalid text.
func visible(r rune) bool {
	return r != utf8.RuneError && !unicode.IsControl(r) && !unicode.Is(unicode.Cf, r)
}

// cleanText is a field's text with its whitespace runs folded to one
// space. It is valid UTF-8: decodeText made the document so.
func cleanText(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// xmltvNSEpisode reads the xmltv_ns form "season.episode.part", each part
// zero-based and optionally "n/total".
func xmltvNSEpisode(s string) (season, episode *int, ok bool) {
	parts := strings.Split(strings.ReplaceAll(s, " ", ""), ".")
	if len(parts) < 2 {
		return nil, nil, false
	}
	number := func(part string) *int {
		part, _, _ = strings.Cut(part, "/")
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 || n > 100000 {
			return nil
		}
		n++
		return &n
	}
	season, episode = number(parts[0]), number(parts[1])
	return season, episode, season != nil || episode != nil
}

// onscreenEpisode reads "S01E02" and its spaced and lower-case forms.
func onscreenEpisode(s string) (season, episode *int, ok bool) {
	s = strings.ToUpper(strings.ReplaceAll(s, " ", ""))
	si := strings.IndexByte(s, 'S')
	if si < 0 {
		return nil, nil, false
	}
	rest := s[si+1:]
	ei := strings.IndexByte(rest, 'E')
	if ei <= 0 {
		return nil, nil, false
	}
	sn, err1 := strconv.Atoi(rest[:ei])
	digits := rest[ei+1:]
	end := 0
	for end < len(digits) && digits[end] >= '0' && digits[end] <= '9' {
		end++
	}
	en, err2 := strconv.Atoi(digits[:end])
	if err1 != nil || err2 != nil || sn < 0 || en < 0 || sn > 100000 || en > 100000 {
		return nil, nil, false
	}
	return &sn, &en, true
}

// ParseTime reads an XMLTV time: "YYYYMMDDhhmmss" or a prefix of it down
// to the date, then optionally a zone offset ("+0100", "-05:30", "Z",
// "UTC", "GMT"), with or without a space before it. With no offset the
// time is UTC, as the format says.
func ParseTime(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	digits := 0
	for digits < len(s) && digits < 14 && s[digits] >= '0' && s[digits] <= '9' {
		digits++
	}
	if digits != 8 && digits != 10 && digits != 12 && digits != 14 {
		return time.Time{}, false
	}
	field := func(from, to int) int {
		if to > digits {
			return 0
		}
		n, _ := strconv.Atoi(s[from:to])
		return n
	}
	year, month, day := field(0, 4), field(4, 6), field(6, 8)
	hour, minute, second := field(8, 10), field(10, 12), field(12, 14)
	if month < 1 || month > 12 || day < 1 || day > 31 || hour > 23 || minute > 59 || second > 60 {
		return time.Time{}, false
	}
	offset, ok := zoneOffset(strings.TrimSpace(s[digits:]))
	if !ok {
		return time.Time{}, false
	}
	t := time.Date(year, time.Month(month), day, hour, minute, second, 0, time.UTC)
	if t.Day() != day {
		return time.Time{}, false
	}
	return t.Add(-offset), true
}

func zoneOffset(z string) (time.Duration, bool) {
	switch strings.ToUpper(z) {
	case "", "Z", "UTC", "GMT", "UT":
		return 0, true
	}
	if z[0] != '+' && z[0] != '-' {
		return 0, false
	}
	digits := strings.ReplaceAll(z[1:], ":", "")
	if len(digits) != 4 && len(digits) != 2 {
		return 0, false
	}
	n, err := strconv.Atoi(digits)
	if err != nil {
		return 0, false
	}
	hours, minutes := n, 0
	if len(digits) == 4 {
		hours, minutes = n/100, n%100
	}
	if hours > 14 || minutes > 59 {
		return 0, false
	}
	offset := time.Duration(hours)*time.Hour + time.Duration(minutes)*time.Minute
	if z[0] == '-' {
		offset = -offset
	}
	return offset, true
}

// boundedReader checks size at each layer. Compare with every enclosing
// layer so a second gzip pass cannot multiply the allowed expansion ratio.
type boundedReader struct {
	r        io.Reader
	limit    int64
	n        int64
	reason   string
	wire     *boundedReader
	maxRatio int64
}

func (b *boundedReader) Read(buf []byte) (int, error) {
	if b.n > b.limit {
		return 0, refused(b.reason)
	}
	if int64(len(buf)) > b.limit-b.n+1 {
		buf = buf[:b.limit-b.n+1]
	}
	n, err := b.r.Read(buf)
	b.n += int64(n)
	if b.n > b.limit {
		return 0, refused(b.reason)
	}
	if b.n > ratioFloor {
		for wire := b.wire; wire != nil; wire = wire.wire {
			if b.n > wire.n*b.maxRatio {
				return 0, refused(ReasonRatio)
			}
		}
	}
	return n, err
}
