package epg

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// sink records what a parse sent.
type sink struct {
	channels []livetv.GuideChannel
	programs []livetv.GuideProgram
}

func (s *sink) Channel(c livetv.GuideChannel) error { s.channels = append(s.channels, c); return nil }
func (s *sink) Program(p livetv.GuideProgram) error { s.programs = append(s.programs, p); return nil }

func (s *sink) program(t *testing.T, title string) livetv.GuideProgram {
	t.Helper()
	for _, p := range s.programs {
		if p.Title == title {
			return p
		}
	}
	t.Fatalf("no program %q in %+v", title, s.programs)
	return livetv.GuideProgram{}
}

func parseString(t *testing.T, p *Parser, doc string) (*sink, livetv.GuideStats, map[SkipReason]int, error) {
	t.Helper()
	out := &sink{}
	stats, skips, err := p.ParseCounted(t.Context(), strings.NewReader(doc), out)
	return out, stats, skips, err
}

func utc(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t.UTC()
}

// TestParserReadsAGuide pins what a document gives: channels with every
// display name of their id, each key bounded, programs with their fields and
// times in UTC whatever offset they were written in, a program without a stop
// ending at its channel's next start, and the programs a guide cannot place
// counted by reason and left out.
//
//nolint:misspell // the format names a program's element "programme"
func TestParserReadsAGuide(t *testing.T) {
	long := strings.Repeat("k", livetv.MaxKeyBytes+40)
	doc := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE tv SYSTEM "xmltv.dtd">
<tv generator-info-name="synthetic">
  <channel id="news.example"><display-name>News One</display-name><display-name lang="fr">Nouvelles</display-name><icon src="http://logo.example.test/n.png"/></channel>
  <channel id="news.example"><display-name>News 1 HD</display-name></channel>
  <channel id="` + long + `"><display-name>Long</display-name></channel>
  <channel id=""><display-name>No id</display-name></channel>
  <!-- a comment > with a bracket -->
  <programme start="20261207200000 +0100" stop="20261207213000 +0100" channel="news.example">
    <title lang="en">Evening &amp; News</title><title lang="fr">Soir</title>
    <sub-title>Part 2</sub-title><desc>  Two
      lines  </desc>
    <category>News</category><category>News</category><category>Current affairs</category>
    <episode-num system="xmltv_ns">1.4.0/1</episode-num>
    <rating system="VCHIP"><value>TV-PG</value></rating><new/>
  </programme>
  <programme start="20261207233000 -0530" stop="20261208003000-0530" channel="news.example"><title>Late &nbsp;show</title><episode-num system="onscreen">S03E07</episode-num></programme>
  <programme start="202612081200" channel="news.example"><title>Open ended</title></programme>
  <programme start="20261208140000 +0000" stop="20261208150000 +0000" channel="news.example"><title>After open</title></programme>
  <programme start="20261208160000" channel="news.example"><title>Last open</title></programme>
  <programme start="20261208000000 Z" stop="20261208010000" channel="` + long + `"><title>Long channel</title></programme>
  <programme start="20261208000000" stop="20261208010000" channel=""><title>No channel</title></programme>
  <programme start="2026120800" stop="20261208010000" channel="news.example"><title>Short start</title></programme>
  <programme start="20261299000000" stop="20261208010000" channel="news.example"><title>Bad start</title></programme>
  <programme start="20261208000000" stop="tomorrow" channel="news.example"><title>Bad stop</title></programme>
  <programme start="20261208020000" stop="20261208020000" channel="news.example"><title>Empty</title></programme>
  <programme start="20261208030000 +0000" stop="20261208040000 +0000" channel="unknown.example"><title>Unknown channel</title></programme>
</tv>`
	out, stats, skips, err := parseString(t, &Parser{}, doc)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if stats.Channels != 2 || len(out.channels) != 3 {
		t.Fatalf("channels %d, sent %d: %+v; want two ids, the first sent again with its second element's name", stats.Channels, len(out.channels), out.channels)
	}
	if last := out.channels[1]; last.Key != "news.example" || strings.Join(last.DisplayNames, "|") != "News One|Nouvelles|News 1 HD" {
		t.Errorf("merged channel = %+v", last)
	}
	bounded := livetv.BoundKey(long)
	if len(bounded) > livetv.MaxKeyBytes || out.channels[2].Key != bounded {
		t.Errorf("long channel key = %d bytes; want BoundKey's", len(out.channels[2].Key))
	}
	if p := out.program(t, "Long channel"); p.ChannelKey != bounded {
		t.Errorf("a program naming the long channel has key %q; want the bounded one", p.ChannelKey)
	}

	evening := out.program(t, "Evening & News")
	if !evening.StartAt.Equal(utc("2026-12-07T19:00:00Z")) || !evening.EndAt.Equal(utc("2026-12-07T20:30:00Z")) {
		t.Errorf("evening times %v–%v; want the +0100 offset taken off", evening.StartAt, evening.EndAt)
	}
	if evening.Subtitle != "Part 2" || evening.Description != "Two lines" || strings.Join(evening.Categories, "|") != "News|Current affairs" ||
		evening.Rating != "TV-PG" || !evening.IsNew || evening.SeasonNumber == nil || *evening.SeasonNumber != 2 || *evening.EpisodeNumber != 5 {
		t.Errorf("evening fields = %+v", evening)
	}
	late := out.program(t, "Late show")
	if !late.StartAt.Equal(utc("2026-12-08T05:00:00Z")) || !late.EndAt.Equal(utc("2026-12-08T06:00:00Z")) || *late.SeasonNumber != 3 || *late.EpisodeNumber != 7 {
		t.Errorf("late show = %v–%v s%v e%v; want past midnight at -0530 read as the next UTC morning", late.StartAt, late.EndAt, late.SeasonNumber, late.EpisodeNumber)
	}
	if open := out.program(t, "Open ended"); !open.StartAt.Equal(utc("2026-12-08T12:00:00Z")) || !open.EndAt.Equal(utc("2026-12-08T14:00:00Z")) {
		t.Errorf("open-ended program %v–%v; want it to end at the channel's next start", open.StartAt, open.EndAt)
	}
	if short := out.program(t, "Short start"); !short.StartAt.Equal(utc("2026-12-08T00:00:00Z")) {
		t.Errorf("a start of date and hour = %v", short.StartAt)
	}
	out.program(t, "Unknown channel")
	want := map[SkipReason]int{SkipNoChannel: 1, SkipBadStart: 1, SkipBadStop: 1, SkipNotAfterStart: 1, SkipNoEnd: 1}
	if fmt.Sprint(skips) != fmt.Sprint(want) || stats.Skipped != 5 || stats.Programs != 7 || len(out.programs) != 7 {
		t.Errorf("stats %+v, skipped %v, sent %d; want seven sent and one skipped for each reason", stats, skips, len(out.programs))
	}
}

func gzipped(t *testing.T, doc string) string {
	t.Helper()
	var b bytes.Buffer
	w, _ := gzip.NewWriterLevel(&b, gzip.BestCompression)
	_, _ = w.Write([]byte(doc))
	_ = w.Close()
	return b.String()
}

// TestParserRefusesAtEveryBound feeds one document over each bound and one
// that is not a guide, and checks each stops with its reason and the
// failure code an administrator is shown.
//
//nolint:misspell // the format names a program's element "programme"
func TestParserRefusesAtEveryBound(t *testing.T) {
	small := Limits{CompressedBytes: 4 << 10, ExpandedBytes: 64 << 10, MaxRatio: 20, TokenBytes: 512, Depth: 6, Channels: 3, Programs: 4}
	program := `<programme start="20261208000000" stop="20261208010000" channel="a"><title>t</title></programme>`
	channel := func(id string) string { return `<channel id="` + id + `"><display-name>n</display-name></channel>` }
	tv := func(body string) string { return `<?xml version="1.0"?><tv>` + body + `</tv>` }
	// The repeated members expand less than twentyfold by themselves.
	// Only the XML compared with the HTTP body crosses the ratio limit.
	comment := gzipped(t, "<!--"+strings.Repeat("x", 400)+"-->")
	members := gzipped(t, "<tv>") + strings.Repeat(comment, 2700) + gzipped(t, "</tv>")
	cases := []struct {
		name, doc, reason, code string
	}{
		{"a text run over the token bound", tv(`<channel id="a"><display-name>` + strings.Repeat("x", 600) + `</display-name></channel>`), ReasonToken, livetv.FailureTooLarge},
		{"a field of several runs over it", tv(`<channel id="a"><display-name>` + strings.Repeat(strings.Repeat("x", 100)+"<!---->", 8) + `</display-name></channel>`), ReasonToken, livetv.FailureTooLarge},
		{"an attribute over it", tv(`<channel id="` + strings.Repeat("a", 600) + `"/>`), ReasonToken, livetv.FailureTooLarge},
		{"a comment with brackets over it", tv(`<!--` + strings.Repeat("a>", 300) + `-->`), ReasonToken, livetv.FailureTooLarge},
		{"a CDATA section over it", tv(`<channel id="a"><display-name><![CDATA[` + strings.Repeat("a]>", 200) + `]]></display-name></channel>`), ReasonToken, livetv.FailureTooLarge},
		{"nesting over the depth", tv(strings.Repeat("<x>", 7) + strings.Repeat("</x>", 7)), ReasonDepth, livetv.FailureTooLarge},
		{"more channels than allowed", tv(channel("a") + channel("b") + channel("c") + channel("d")), ReasonChannels, livetv.FailureTooLarge},
		{"more programs than allowed", tv(strings.Repeat(program, 5)), ReasonPrograms, livetv.FailureTooLarge},
		{"a document larger than allowed", tv(strings.Repeat(`<x>`+strings.Repeat("a", 400)+`</x>`, 200)), ReasonExpandedSize, livetv.FailureTooLarge},
		{"compressed bytes over the bound", gzipped(t, tv(chunked(randomText(12<<10), 100))), ReasonCompressedSize, livetv.FailureTooLarge},
		{"compressed file over the bound after HTTP gzip", gzipped(t, gzipped(t, tv(channel("a")))+strings.Repeat("\x00", 5<<10)), ReasonCompressedSize, livetv.FailureTooLarge},
		{"more than two gzip layers", gzipped(t, gzipped(t, gzipped(t, tv(channel("a"))))), ReasonCompression, livetv.FailureUnsupportedFormat},
		{"trailing data after HTTP gzip", gzipped(t, gzipped(t, tv(channel("a")))) + "trailing", ReasonCompression, livetv.FailureUnsupportedFormat},
		{"a compression bomb", gzipped(t, tv(strings.Repeat("<x/>", 1<<20))), ReasonRatio, livetv.FailureTooLarge},
		{"combined gzip expansion", gzipped(t, members), ReasonRatio, livetv.FailureTooLarge},
		{"a corrupt compressed body", "\x1f\x8b" + strings.Repeat("\x00", 40), ReasonCompression, livetv.FailureUnsupportedFormat},
		{"a document type with declarations", `<?xml version="1.0"?><!DOCTYPE tv [<!ENTITY a "aaaaaaaaaa"><!ENTITY b "&a;&a;&a;&a;">]><tv><channel id="&b;"/></tv>`, ReasonDTD, livetv.FailureUnsupportedFormat},
		{"an entity it does not declare", tv(`<channel id="&unknown;"/>`), ReasonSyntax, livetv.FailureUnsupportedFormat},
		{"a document type that nests markup", `<?xml version="1.0"?><!DOCTYPE tv <` + strings.Repeat("<x>", 300) + `><tv/>`, ReasonDTD, livetv.FailureUnsupportedFormat},
		{"an external entity", `<?xml version="1.0"?><!DOCTYPE tv [<!ENTITY x SYSTEM "http://guide.example.test/x">]><tv>&x;</tv>`, ReasonDTD, livetv.FailureUnsupportedFormat},
		{"a web page", `<!doctype html><html><body>Sign in</body></html>`, ReasonNotGuide, livetv.FailureUnsupportedFormat},
		{"another root", `<?xml version="1.0"?><playlist/>`, ReasonNotGuide, livetv.FailureUnsupportedFormat},
		{"an empty body", ``, ReasonNotGuide, livetv.FailureUnsupportedFormat},
		{"broken markup", tv(`<channel id="a">`), ReasonSyntax, livetv.FailureUnsupportedFormat},
		{"an unknown character set", `<?xml version="1.0" encoding="EBCDIC-XYZ"?><tv/>`, ReasonCharset, livetv.FailureUnsupportedFormat},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			limits := small
			if tc.reason == ReasonRatio {
				// Allow both layers to reach the ratio check.
				limits.CompressedBytes = 1 << 20
				limits.ExpandedBytes = 64 << 20
			}
			_, _, _, err := parseString(t, &Parser{Limits: limits}, tc.doc)
			refusal, ok := errors.AsType[*RefusedError](err)
			if !ok || refusal.Reason != tc.reason || refusal.Code() != tc.code || FailureCode(err) != tc.code || !errors.Is(err, livetv.ErrInvalid) {
				t.Fatalf("err = %v; want a refusal for %s with code %s", err, tc.reason, tc.code)
			}
		})
	}
	// The same documents inside the bounds parse.
	for name, doc := range map[string]string{
		"a long comment":         tv(`<!--` + strings.Repeat("a>", 200) + `-->` + channel("a")),
		"a gzip document":        gzipped(t, tv(channel("a")+program)),
		"latin-1 text":           "<?xml version=\"1.0\" encoding=\"ISO-8859-1\"?><tv><channel id=\"a\"><display-name>Caf\xe9</display-name></channel></tv>",
		"an external definition": `<?xml version="1.0"?><!DOCTYPE tv SYSTEM "http://guide.example.test/xmltv.dtd"><tv>` + channel("a") + `</tv>`,
	} {
		out, _, _, err := parseString(t, &Parser{Limits: small}, doc)
		if err != nil || len(out.channels) != 1 {
			t.Errorf("%s: %v, %+v", name, err, out.channels)
		}
		if name == "latin-1 text" && err == nil && out.channels[0].DisplayNames[0] != "Café" {
			t.Errorf("latin-1 name = %q", out.channels[0].DisplayNames[0])
		}
	}
}

// randomText is text that does not compress, so a gzip of it is as large as
// the text.
func randomText(n int) string {
	var b strings.Builder
	x := uint32(2463534242)
	for b.Len() < n {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		b.WriteByte(byte('a' + x%26))
	}
	return b.String()
}

// chunked puts text into elements of n bytes each, so no run of it is long.
func chunked(text string, n int) string {
	var b strings.Builder
	for len(text) > 0 {
		k := min(n, len(text))
		b.WriteString("<x>" + text[:k] + "</x>")
		text = text[k:]
	}
	return b.String()
}

// slowReader sends its document a byte at a time with a pause between.
type slowReader struct {
	r     io.Reader
	pause time.Duration
}

func (s slowReader) Read(b []byte) (int, error) {
	time.Sleep(s.pause) //nolint:forbidigo // a body that sends slowly is what the test is about

	return s.r.Read(b[:1])
}

// TestParserStopsASlowDocument bounds the whole parse in time: a body that
// keeps sending, slowly, stops at ParseTime with its own reason.
func TestParserStopsASlowDocument(t *testing.T) {
	doc := `<?xml version="1.0"?><tv>` + strings.Repeat(`<channel id="a"/>`, 1000) + `</tv>`
	p := &Parser{Limits: Limits{ParseTime: 50 * time.Millisecond}}
	_, _, err := p.ParseCounted(context.Background(), slowReader{r: strings.NewReader(doc), pause: time.Millisecond}, &sink{})
	if refusal, ok := errors.AsType[*RefusedError](err); !ok || refusal.Reason != ReasonParseTime || FailureCode(err) != livetv.FailureUnreachable {
		t.Fatalf("err = %v; want the parse time refusal", err)
	}
}

func TestParseTime(t *testing.T) {
	for in, want := range map[string]string{
		"20261207200000 +0100":  "2026-12-07T19:00:00Z",
		"20261207200000+0100":   "2026-12-07T19:00:00Z",
		"20261207200000 -05:30": "2026-12-08T01:30:00Z",
		"20261207200000":        "2026-12-07T20:00:00Z",
		"202612072000 GMT":      "2026-12-07T20:00:00Z",
		"20261207":              "2026-12-07T00:00:00Z",
		"20261231233000 -0100":  "2027-01-01T00:30:00Z",
	} {
		got, ok := ParseTime(in)
		if !ok || !got.Equal(utc(want)) {
			t.Errorf("ParseTime(%q) = %v, %t; want %s", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "2026", "20261307000000", "20260230000000", "20261207250000", "20261207200000 EST", "20261207200000 +2500", "x20261207"} {
		if _, ok := ParseTime(in); ok {
			t.Errorf("ParseTime(%q) read; want refused", in)
		}
	}
}

// blockedReader sends nothing until the test ends, like a file on a mount
// that hangs.
type blockedReader struct{ until <-chan struct{} }

func (b blockedReader) Read([]byte) (int, error) {
	<-b.until
	return 0, io.EOF
}

// TestParserReadsWhatRealDocumentsSend pins the input the parser repairs
// or refuses beyond the bounds: one invalid UTF-8 byte is dropped and the
// document read; a single-byte text is held to the token bound as the
// decoder holds it, decoded; gzip padded with zeros reads and gzip followed
// by anything else does not; an XML version the decoder does not read is a
// format refusal; and the parse time ends a read that never returns.
//
//nolint:misspell // the format names a program's element "programme"
func TestParserReadsWhatRealDocumentsSend(t *testing.T) {
	doc := `<?xml version="1.0" encoding="UTF-8"?><tv><channel id="a"><display-name>Caf` + "\xff" + `e</display-name></channel>` +
		`<programme start="20261208000000" stop="20261208010000" channel="a"><title>Bad ` + "\xc3" + ` byte</title></programme></tv>`
	out, _, _, err := parseString(t, &Parser{}, doc)
	if err != nil || len(out.channels) != 1 || out.channels[0].DisplayNames[0] != "Cafe" || len(out.programs) != 1 || out.programs[0].Title != "Bad byte" {
		t.Errorf("a document with stray bytes: %v, %+v, %+v; want it read with the bytes dropped", err, out.channels, out.programs)
	}
	for _, encoding := range []string{"UTF-8", "windows-1252"} {
		stray := `<?xml version="1.0" encoding="` + encoding + `"?><tv><channel id="a"/>` +
			"<programme start=\"20261208000000\" stop=\"20261208010000\" channel=\"a\"><title>Bad\x08 \x1f\x00control\n</title></programme></tv>"
		if out, _, _, err := parseString(t, &Parser{}, stray); err != nil || len(out.programs) != 1 || out.programs[0].Title != "Bad control" {
			t.Errorf("a %s document with control characters: %v, %+v; want it read without them", encoding, err, out.programs)
		}
	}

	small := Limits{TokenBytes: 512}
	euros := `<?xml version="1.0" encoding="windows-1252"?><tv>` + strings.Repeat("\x80", 200) + `<channel id="a"/></tv>`
	if _, _, _, err := parseString(t, &Parser{Limits: small}, euros); FailureCode(err) != livetv.FailureTooLarge {
		t.Errorf("200 single-byte euro signs (600 bytes decoded) past a 512-byte bound: %v; want too_large", err)
	}

	guide := `<?xml version="1.0"?><tv><channel id="a"/></tv>`
	if out, _, _, err := parseString(t, &Parser{}, gzipped(t, guide)+strings.Repeat("\x00", 512)); err != nil || len(out.channels) != 1 {
		t.Errorf("gzip padded with zeros: %v", err)
	}
	if out, _, _, err := parseString(t, &Parser{}, gzipped(t, `<?xml version="1.0"?><tv><channel id="a"/>`)+gzipped(t, `<channel id="b"/></tv>`)); err != nil || len(out.channels) != 2 {
		t.Errorf("two gzip members: %v, %d channels", err, len(out.channels))
	}
	if _, _, _, err := parseString(t, &Parser{}, gzipped(t, guide)+"trailing"); FailureCode(err) != livetv.FailureUnsupportedFormat {
		t.Errorf("gzip followed by other bytes: %v; want unsupported_format", err)
	}
	if _, _, _, err := parseString(t, &Parser{}, `<?xml version="1.1"?><tv/>`); FailureCode(err) != livetv.FailureUnsupportedFormat {
		t.Errorf("XML 1.1: %v; want unsupported_format", err)
	}

	until := make(chan struct{})
	t.Cleanup(func() { close(until) })
	p := &Parser{Limits: Limits{ParseTime: 50 * time.Millisecond}}
	if _, _, err := p.ParseCounted(t.Context(), blockedReader{until: until}, &sink{}); FailureCode(err) != livetv.FailureUnreachable {
		t.Errorf("a read that never returns: %v; want the parse time to end it", err)
	}
}

// brokenBody sends some bytes and then fails the way a fetch that stalled
// or dropped does.
type brokenBody struct {
	data []byte
	err  error
}

func (b *brokenBody) Read(p []byte) (int, error) {
	if len(b.data) == 0 {
		return 0, b.err
	}
	n := copy(p, b.data)
	b.data = b.data[n:]
	return n, nil
}

// TestABrokenCompressedTransferIsUnreachable stops a compressed document
// part way, as a stalled or dropped fetch does: the failure is the
// transfer's, unreachable, not the document's format.
func TestABrokenCompressedTransferIsUnreachable(t *testing.T) {
	doc := gzipped(t, `<?xml version="1.0"?><tv>`+chunked(randomText(64<<10), 100)+`</tv>`)
	for _, failure := range []error{livetv.ErrUpstreamUnavailable, livetv.ErrUpstreamDenied} {
		body := &brokenBody{data: []byte(doc[:len(doc)/2]), err: failure}
		_, _, err := (&Parser{}).ParseCounted(t.Context(), body, &sink{})
		if want := FailureCode(failure); FailureCode(err) != want {
			t.Errorf("a compressed transfer that ends with %v: %v; want %s", failure, err, want)
		}
	}
}

// TestOneReadingOfTheDeclaredEncoding pins that the text is decoded by the
// encoding the decoder reads in the declaration, or refused: spaces inside
// the quotes are the same encoding, and a declaration the first look could
// not find is refused rather than read as UTF-8 with its other characters
// dropped.
func TestOneReadingOfTheDeclaredEncoding(t *testing.T) {
	spaced := `<?xml version="1.0" encoding=" windows-1252 "?><tv><channel id="a"><display-name>` + "\x80" + `uro</display-name></channel></tv>`
	out, _, _, err := parseString(t, &Parser{}, spaced)
	if err != nil || len(out.channels) != 1 || out.channels[0].DisplayNames[0] != "€uro" {
		t.Errorf("spaces inside the quotes: %v, %+v; want the euro sign decoded", err, out.channels)
	}
	late := strings.Repeat(" ", 2<<10) + `<?xml version="1.0" encoding="windows-1252"?><tv><channel id="a"><display-name>` + "\x80" + `</display-name></channel></tv>`
	if out, _, _, err := parseString(t, &Parser{}, late); FailureCode(err) != livetv.FailureUnsupportedFormat {
		t.Errorf("a declaration past the first look: %v, %+v; want it refused, not read with its characters dropped", err, out.channels)
	}
}

// The fields a guide gives beyond titles: the year, the first airing and
// repeat flags, a star rating, the credits (the first ten), the language,
// the ids other systems give the program, and the icon. Each is bounded
// and shown text only.
//
//nolint:misspell // the format names a program's element "programme"
func TestParserReadsAProgramsOtherFields(t *testing.T) {
	endless := randomText(2 * livetv.MaxGuideDescriptionRunes)
	var credits strings.Builder
	for i := range 14 {
		fmt.Fprintf(&credits, `<actor role="Part &#x200b;%d">Actor %d<image type="person">http://img.example.test/face.jpg</image></actor>`, i, i)
	}
	long := strings.Repeat("é", 200)
	doc := `<?xml version="1.0" encoding="UTF-8"?>
<tv>
  <channel id="film.example"><display-name>Film</display-name></channel>
  <programme start="20261207200000 +0000" stop="20261207220000 +0000" channel="film.example">
    <title>A Film</title>
    <credits><director>Dee Rector</director><director>Dee Rector</director>` + credits.String() + `<presenter>` + long + `</presenter></credits>
    <date>1995-06-01</date>
    <language>  en </language>
    <episode-num system="dd_progid">MV001234560000</episode-num>
    <episode-num system="imdb.com">tt0000001</episode-num>
    <episode-num system="xmltv_ns">0.2.</episode-num>
    <episode-num system="thetvdb.com">series/1/episode/2</episode-num>
    <premiere/><previously-shown start="20200101000000"/>
    <sub-title>` + endless + `</sub-title><desc>` + endless + `</desc><category>` + endless + `</category><rating><value>` + endless + `</value></rating>
    <star-rating system="imdb"><value>7.5/10</value></star-rating><star-rating><value>3/5</value></star-rating>
    <icon src=" http://img.example.test/film.jpg "/>
    <image type="poster" size="3" orient="L">http://img.example.test/sideways.jpg</image>
    <image type="poster" size="1" orient="P">http://img.example.test/poster-small.jpg</image>
    <image type="poster" size="2" orient="P">http://img.example.test/poster.jpg</image>
    <image type="Backdrop" size="3" orient="L"> http://img.example.test/backdrop.jpg </image>
    <image type="backdrop" size="3" orient="L">http://img.example.test/second.jpg</image>
    <image type="still" size="3">ftp://img.example.test/unfetchable.jpg</image><image type="still">http://img.example.test/still.jpg</image>
    <image>http://img.example.test/unknown.jpg</image>
  </programme>
  <programme start="20261207220000 +0000" stop="20261207230000 +0000" channel="film.example">
    <title>Bare</title><date>19</date><episode-num system="SxxExx">S02E03</episode-num>
  </programme>
  <programme start="20261207230000 +0000" stop="20261208000000 +0000" channel="film.example">
    <title>Odd</title><date>3020</date><language>` + "a\u200bb\u202ec" + `</language>
  </programme>
  <programme start="20261208000000 +0000" stop="20261208010000 +0000" channel="film.example">
    <title>Written Out</title><desc>S04 E06 A storm reaches the harbor.</desc>
  </programme>
</tv>`
	out, _, _, err := parseString(t, &Parser{}, doc)
	if err != nil {
		t.Fatal(err)
	}
	film := out.program(t, "A Film")
	if film.Year != 1995 || !film.IsPremiere || !film.PreviouslyShown || film.StarRating != "7.5/10" || film.Language != "en" ||
		film.Icon.Reveal() != "http://img.example.test/film.jpg" {
		t.Errorf("film = %+v", film)
	}
	if len(film.Credits) != livetv.MaxGuideCredits || film.Credits[0] != (livetv.GuideCredit{Role: "director", Name: "Dee Rector"}) ||
		film.Credits[1] != (livetv.GuideCredit{Role: "actor", Name: "Actor 0", Character: "Part 0"}) {
		t.Errorf("credits = %+v; want the director once, then actors with their parts, ten in all", film.Credits)
	}
	if film.Date != "1995-06-01" {
		t.Errorf("date = %q; want the guide's full date", film.Date)
	}
	// Of each type the picture of its own orientation, then the largest,
	// then the first; one the server could not fetch is passed over.
	if got := []string{film.Images.Still.Reveal(), film.Images.Backdrop.Reveal(), film.Images.Poster.Reveal()}; !slices.Equal(got, []string{
		"http://img.example.test/still.jpg", "http://img.example.test/backdrop.jpg", "http://img.example.test/poster.jpg"}) {
		t.Errorf("still, backdrop and poster = %q", got)
	}
	if film.SeasonNumber == nil || *film.SeasonNumber != 1 || *film.EpisodeNumber != 3 {
		t.Errorf("episode = %v %v; want 1 3 from xmltv_ns", film.SeasonNumber, film.EpisodeNumber)
	}
	wantIDs := []livetv.GuideExternalID{{System: "dd_progid", ID: "MV001234560000"}, {System: "imdb.com", ID: "tt0000001"},
		{System: "thetvdb.com", ID: "series/1/episode/2"}}
	if fmt.Sprint(film.ExternalIDs) != fmt.Sprint(wantIDs) {
		t.Errorf("external ids = %v, want %v", film.ExternalIDs, wantIDs)
	}
	bare := out.program(t, "Bare")
	if bare.Year != 0 || bare.SeasonNumber == nil || *bare.SeasonNumber != 2 || *bare.EpisodeNumber != 3 || len(bare.ExternalIDs) != 0 {
		t.Errorf("bare = %+v; want no year, S02E03 read as on screen, no external id", bare)
	}
	if odd := out.program(t, "Odd"); odd.Year != 0 || odd.Language != "abc" {
		t.Errorf("odd = %+v; want a year out of range left out, and characters that do not show dropped", odd)
	}
	if w := out.program(t, "Written Out"); w.SeasonNumber == nil || *w.SeasonNumber != 4 || *w.EpisodeNumber != 6 ||
		w.Description != "A storm reaches the harbor." {
		t.Errorf("written out = %+v; want the number at the start of the description read as the episode's", w)
	}
	for bound, got := range map[int]string{livetv.MaxGuideTitleRunes: film.Subtitle, livetv.MaxGuideDescriptionRunes: film.Description,
		livetv.MaxGuideCategoryRunes: strings.Join(film.Categories, ""), livetv.MaxGuideRatingRunes: film.Rating} {
		if got != endless[:bound] {
			t.Errorf("%d characters of a field bounded at %d", len(got), bound)
		}
	}
	for _, c := range film.Credits {
		if utf8.RuneCountInString(c.Name) > livetv.MaxGuideCreditRunes {
			t.Errorf("a credit of %d runes", utf8.RuneCountInString(c.Name))
		}
	}
}

// A full date is kept only when the guide gives a real one: a year, a month
// or a day that does not exist is never made up into a date.
func TestAGuideDateIsARealDay(t *testing.T) {
	for date, want := range map[string]string{
		"19950601": "1995-06-01", "1995-06-01": "1995-06-01", "19950601203000 +0100": "1995-06-01", "1995-06-01T20:30:00Z": "1995-06-01",
		"20240229": "2024-02-29", "20230229": "", "1995": "", "199506": "", "1995-06": "", "19950600": "", "1995-13-01": "",
		"30200101": "", "1995-06-011": "", "19950601x": "", "": "",
	} {
		if got := guideDate(date); got != want {
			t.Errorf("guideDate(%q) = %q, want %q", date, got, want)
		}
	}
}

// One id declared again: the names add up (to the bound), and the icon of
// the first declaration that names one stays the channel's, so a guide that
// stamps one id onto many channels does not lend the last of them its logo.
func TestARedeclaredChannelKeepsItsFirstIcon(t *testing.T) {
	doc := `<?xml version="1.0" encoding="UTF-8"?>
<tv>
  <channel id="stamped.example"><display-name>Toon Town</display-name><icon src="http://img.example.test/toon.png"/></channel>
  <channel id="stamped.example"><display-name>Valley Sports</display-name><icon src="http://img.example.test/valley.png"/></channel>
  <channel id="stamped.example"><display-name>Cine Norte</display-name></channel>
</tv>`
	out, _, _, err := parseString(t, &Parser{}, doc)
	if err != nil {
		t.Fatal(err)
	}
	last := out.channels[len(out.channels)-1]
	if strings.Join(last.DisplayNames, "|") != "Toon Town|Valley Sports|Cine Norte" || last.Icon.Reveal() != "http://img.example.test/toon.png" {
		t.Errorf("last sent: names %v, icon %q; want every name and the first icon", last.DisplayNames, last.Icon.Reveal())
	}
}

// Each declaration of an id is counted, and its first name kept: past the
// display names' bound, and past the bound of the names kept, the count goes
// on, so a guide that declares one id seventy times is known to.
func TestEveryDeclarationOfAnIDIsCounted(t *testing.T) {
	var doc strings.Builder
	doc.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n<tv>\n")
	doc.WriteString(`<channel id="station.example"><display-name>WXYZ</display-name><display-name>7</display-name><display-name>Springfield Beta</display-name></channel>` + "\n")
	for i := range 70 {
		fmt.Fprintf(&doc, `<channel id="stamped.example"><display-name>Channel %03d</display-name></channel>`+"\n", i)
	}
	doc.WriteString("</tv>\n")
	out, _, _, err := parseString(t, &Parser{}, doc.String())
	if err != nil {
		t.Fatal(err)
	}
	last := map[string]livetv.GuideChannel{}
	for _, c := range out.channels {
		last[c.Key] = c
	}
	if station := last["station.example"]; station.Declarations != 1 || fmt.Sprint(station.Declared) != "[WXYZ]" {
		t.Errorf("station: %d declarations, %v", station.Declarations, station.Declared)
	}
	stamped := last["stamped.example"]
	if stamped.Declarations != 70 || len(stamped.Declared) != livetv.MaxDeclaredNames || stamped.Declared[1] != "Channel 001" {
		t.Errorf("stamped: %d declarations, %d names kept (%v...)", stamped.Declarations, len(stamped.Declared), stamped.Declared[:2])
	}
}

// A program's image is the first of its icons whose address the server
// could fetch: an http or https URL with a host and no credentials, of a
// bounded length. Anything else (an inline image, a relative or
// protocol-relative path, another scheme, a blank) is passed over.
//
//nolint:misspell // the format names a program's element "programme"
func TestAProgramsImageIsTheFirstFetchableIcon(t *testing.T) {
	long := "http://img.example.test/" + strings.Repeat("a", livetv.MaxGuideIconBytes)
	cases := map[string]struct{ icons, want string }{
		"blank, then one":       {`<icon src="   "/><icon src=" https://img.example.test/a.jpg "/>`, "https://img.example.test/a.jpg"},
		"inline image":          {`<icon src="data:image/png;base64,iVBORw0KGgo="/>`, ""},
		"relative":              {`<icon src="/images/show.jpg"/>`, ""},
		"protocol-relative":     {`<icon src="//cdn.example.test/show.jpg"/><icon src="http://img.example.test/b.jpg"/>`, "http://img.example.test/b.jpg"},
		"another scheme":        {`<icon src="ftp://img.example.test/c.jpg"/>`, ""},
		"credentials":           {`<icon src="http://user:pass@img.example.test/d.jpg"/>`, ""},
		"too long, then a good": {`<icon src="` + long + `"/><icon src="http://img.example.test/e.jpg"/>`, "http://img.example.test/e.jpg"},
	}
	for name, c := range cases {
		doc := `<?xml version="1.0" encoding="UTF-8"?>
<tv>
  <channel id="film.example"><display-name>Film</display-name></channel>
  <programme start="20261207200000 +0000" stop="20261207220000 +0000" channel="film.example"><title>Show</title>` + c.icons + `</programme>
</tv>`
		out, _, _, err := parseString(t, &Parser{}, doc)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := out.program(t, "Show").Icon.Reveal(); got != c.want {
			t.Errorf("%s: image %q; want %q", name, got, c.want)
		}
	}
}

// A star rating is kept only as a number out of a scale, or a bare number
// up to 10, normalized ("3.5 / 5" is "3.5/5"); anything else is dropped,
// and a program's next rating is read instead.
//
//nolint:misspell // the format names a program's element "programme"
func TestAStarRatingIsANumberOutOfAScale(t *testing.T) {
	cases := map[string]struct {
		values []string
		want   string
	}{
		"plain":           {[]string{"7/10"}, "7/10"},
		"spaced, decimal": {[]string{" 3.5 / 5 "}, "3.5/5"},
		"decimal comma":   {[]string{"3,5/5"}, "3.5/5"},
		"trailing zeros":  {[]string{"7.50/10.0"}, "7.5/10"},
		"bare number":     {[]string{"8.2"}, "8.2"},
		"zero scale":      {[]string{"0/0"}, ""},
		"over the scale":  {[]string{"12/10"}, ""},
		"bare, too high":  {[]string{"42"}, ""},
		"not a number":    {[]string{"N/A"}, ""},
		"text":            {[]string{"PROMO CODE!"}, ""},
		"then a good one": {[]string{"N/A", "4/5"}, "4/5"},
	}
	for name, c := range cases {
		var ratings strings.Builder
		for _, v := range c.values {
			fmt.Fprintf(&ratings, "<star-rating><value>%s</value></star-rating>", v)
		}
		doc := `<?xml version="1.0" encoding="UTF-8"?>
<tv>
  <channel id="film.example"><display-name>Film</display-name></channel>
  <programme start="20261207200000 +0000" stop="20261207220000 +0000" channel="film.example"><title>Show</title>` + ratings.String() + `</programme>
</tv>`
		out, _, _, err := parseString(t, &Parser{}, doc)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := out.program(t, "Show").StarRating; got != c.want {
			t.Errorf("%s: %q; want %q", name, got, c.want)
		}
	}
}

// A program's year is a date's first four digits only when a date follows
// them; text a viewer sees never ends in, nor is only, an invisible joiner.
func TestGuideYearsAndTextHoldOnlyWhatShows(t *testing.T) {
	for date, want := range map[string]int{"1995": 1995, "19950601": 1995, "1995-06-01": 1995, "1995xyz": 0, "1995 June": 0} {
		if got := guideYear(date); got != want {
			t.Errorf("guideYear(%q) = %d; want %d", date, got, want)
		}
	}
	for in, want := range map[string]string{
		"\u200d\u200c":         "",
		" \u200d ":             "",
		"ab\u200dcd":           "ab\u200dcd",
		"abcd\u200d\u200cefgh": "abcd",
	} {
		if got := shownText(in, 5); got != want {
			t.Errorf("shownText(%q, 5) = %q; want %q", in, got, want)
		}
	}
}

// A title's trailing raised "Live" or "New" is taken off it and says what it
// says; every other word stays, whatever it is written in.
func TestRaisedMarksAreTakenOffATitle(t *testing.T) {
	for title, want := range map[string]struct {
		rest        string
		live, isNew bool
	}{
		"Winter Showcase ᴸᶦᵛᵉ": {"Winter Showcase", true, false},
		"La mesa ᴺᵉʷ":          {"La mesa", false, true},
		"Late News ʟɪᴠᴇ":       {"Late News", true, false},
		"The Hour ᴺᴱᵂ ᴸᴵⱽᴱ":    {"The Hour", true, true},
		"Saturday Night Live":  {"Saturday Night Live", false, false},
		"Brand New":            {"Brand New", false, false},
		"Live ᴸᶦᵛᵉ":            {"Live", true, false},
		"ᴸᶦᵛᵉ":                 {"ᴸᶦᵛᵉ", false, false},
		"ᴸᶦᵛᵉ Show":            {"ᴸᶦᵛᵉ Show", false, false},
		"Area 10ⁿ":             {"Area 10ⁿ", false, false},
		"Chasing E ᴹᶜ²":        {"Chasing E ᴹᶜ²", false, false},
		"Half ᴸᶦᵛe":            {"Half ᴸᶦᵛe", false, false},
	} {
		rest, live, isNew := withoutRaisedMarks(title)
		if rest != want.rest || live != want.live || isNew != want.isNew {
			t.Errorf("%q: %q, live %t, new %t; want %+v", title, rest, live, isNew, want)
		}
	}
}
