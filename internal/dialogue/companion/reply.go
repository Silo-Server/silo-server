package companion

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

// maxReplyBytes bounds the reply a parser reads.
const maxReplyBytes = 64 << 10

// ErrNoUsableItem means a reply held no event or bullet that cites what its
// prompt offered.
var ErrNoUsableItem = errors.New("the reply holds no usable item")

// DigestEvent is one event of a digest as stored: the cue it rests on, that
// cue's start and text, and the event in the model's words.
type DigestEvent struct {
	Line     int    `json:"line"`
	StartMS  int64  `json:"start_ms"`
	Text     string `json:"text"`
	LineText string `json:"line_text"`
}

// Bullet is one bullet of a recap, or one event of "So far", as stored. A
// bullet that rests on a synopsis has no line.
type Bullet struct {
	Text      string  `json:"text"`
	EpisodeID *string `json:"episode_id"`
	Line      *int    `json:"line"`
	StartMS   *int64  `json:"start_ms"`
	LineText  *string `json:"line_text"`
}

func (f fact) bullet(text string) Bullet {
	b := Bullet{Text: text, EpisodeID: &f.episodeID}
	if f.hasLine {
		b.Line, b.StartMS, b.LineText = &f.line, &f.startMS, &f.lineText
	}
	return b
}

// replyItem is one event or bullet of a reply: what it cites and what it
// says. The reply supplies nothing else; a cited line's text and time come
// from the prompt.
type replyItem struct {
	cite string
	text string
}

// decodeReply reads the JSON object a reply holds into doc. The reply is read
// from its first '{' to its last '}', so a code fence around it does not
// matter, and a reply over maxReplyBytes is not read at all.
func decodeReply(raw string, doc any) error {
	if len(raw) > maxReplyBytes {
		return fmt.Errorf("parse reply: %d bytes, over %d", len(raw), maxReplyBytes)
	}
	start, end := strings.IndexByte(raw, '{'), strings.LastIndexByte(raw, '}')
	if start < 0 || end < start {
		return errors.New("parse reply: no JSON object")
	}
	if err := json.Unmarshal([]byte(raw[start:end+1]), doc); err != nil {
		return fmt.Errorf("parse reply: %w", err)
	}
	return nil
}

// itemText is an item's text on one line, or false when it has none or has over
// itemMaxChars.
func itemText(raw string) (string, bool) {
	text := oneLine(raw)
	return text, text != "" && utf8.RuneCountInString(text) <= itemMaxChars
}

// trimCite drops what a model may write around a citation: it may write a cue
// as 7, "7" or "[7]".
func trimCite(s string) string { return strings.Trim(s, "\"[]# \t\r\n") }

// readItems decodes the list a reply holds, its "bullets" when bullets is set
// and its "events" otherwise. It drops an item with no text or with text over
// itemMaxChars.
func readItems(raw string, bullets bool) ([]replyItem, error) {
	type rawItem struct {
		Cue  json.RawMessage `json:"cue"`
		Ref  json.RawMessage `json:"ref"`
		Text string          `json:"text"`
	}
	var doc struct {
		Events  []rawItem `json:"events"`
		Bullets []rawItem `json:"bullets"`
	}
	if err := decodeReply(raw, &doc); err != nil {
		return nil, err
	}
	list, citeOf := doc.Events, func(it rawItem) json.RawMessage { return it.Cue }
	if bullets {
		list, citeOf = doc.Bullets, func(it rawItem) json.RawMessage { return it.Ref }
	}
	out := make([]replyItem, 0, len(list))
	for _, it := range list {
		text, ok := itemText(it.Text)
		if !ok {
			continue
		}
		out = append(out, replyItem{cite: trimCite(string(citeOf(it))), text: text})
	}
	return out, nil
}

// offeredCue finds the cue a reply cites among the lines the prompt offered.
func (p Prompt) offeredCue(cite string) (int, offeredLine, bool) {
	n, err := strconv.Atoi(cite)
	if err != nil {
		return 0, offeredLine{}, false
	}
	line, ok := p.lines[n]
	return n, line, ok
}

// ParseDigest reads the reply to a DigestPrompt: it keeps, in order, the
// events that cite a line the prompt offered, up to the most a digest holds.
// Each event's start and line text come from the offered cue, not the reply.
// A reply with no usable event is an error.
func (p Prompt) ParseDigest(raw string) ([]DigestEvent, error) {
	items, err := readItems(raw, false)
	if err != nil {
		return nil, err
	}
	var out []DigestEvent
	for _, it := range items {
		n, line, ok := p.offeredCue(it.cite)
		if !ok {
			continue
		}
		out = append(out, DigestEvent{Line: n, StartMS: line.start.Milliseconds(), Text: it.text, LineText: line.text})
		if len(out) == p.maxItems() {
			break
		}
	}
	if len(out) == 0 {
		return nil, ErrNoUsableItem
	}
	return out, nil
}

// ParseBullets reads the reply to a SoFarPrompt or a CombinePrompt: it keeps,
// in order, the items that cite a line (So far) or a fact (a combining call)
// the prompt offered, up to the most the kind holds. Each bullet's episode,
// line, start and line text come from what the prompt offered, not the reply.
// A reply with no usable item is an error.
func (p Prompt) ParseBullets(raw string) ([]Bullet, error) {
	items, err := readItems(raw, p.kind != soFarPrompt)
	if err != nil {
		return nil, err
	}
	var out []Bullet
	for _, it := range items {
		b, ok := p.cited(it.cite, it.text)
		if !ok {
			continue
		}
		out = append(out, b)
		if len(out) == p.maxItems() {
			break
		}
	}
	if len(out) == 0 {
		return nil, ErrNoUsableItem
	}
	return out, nil
}

// cited builds the bullet for an item that cites cite, or reports that the
// prompt did not offer it.
func (p Prompt) cited(cite, text string) (Bullet, bool) {
	if p.kind == combinePrompt {
		f, ok := p.facts[cite]
		if !ok {
			return Bullet{}, false
		}
		return f.bullet(text), true
	}
	n, line, ok := p.offeredCue(cite)
	if !ok {
		return Bullet{}, false
	}
	startMS, shown := line.start.Milliseconds(), line.text
	return Bullet{Text: text, Line: &n, StartMS: &startMS, LineText: &shown}, true
}
