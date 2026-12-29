package companion

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/dialogue"
)

const (
	// askMaxClaims, askMaxEpisodes and askMaxTerms cap what one reply may keep.
	askMaxClaims   = 4
	askMaxEpisodes = 3
	askMaxTerms    = 4
	// sentenceEnds are the marks a claim's pins go before.
	sentenceEnds = ".!?…。．！？؟।"
)

// ErrBadReply means a reply to an Ask is not the JSON object it was asked for.
var ErrBadReply = errors.New("the reply is not the object asked for")

// modelPin is a pin or a line id in square brackets that a model wrote into a
// claim.
var modelPin = regexp.MustCompile(`\[\s*(?:[A-Z0-9]*#)?\d+(?:\s*,\s*(?:[A-Z0-9]*#)?\d+)*\s*\]`)

// AskCitation is one line an answer cites, copied from what the call offered.
type AskCitation struct {
	// N is the pin that stands for the line in the answer, from 1.
	N         int
	FileID    int
	ContentID string
	// Season and Episode are 0 for a movie, and Part unless the movie is split.
	Season, Episode, Part int
	Start                 time.Duration
	Text                  string
}

// AskAnswer is what a reply supports.
type AskAnswer struct {
	// Text joins the claims, each with its pins; "" when no claim survived.
	Text string
	// Sources holds one line for each pin, in pin order, and is never nil.
	Sources []AskCitation
}

// AskRoute is what Call 1 decided: an answer from the lines it was given, or
// what to read before Call 2.
type AskRoute struct {
	LookUp bool
	// Answer is the reply's answer when LookUp is false.
	Answer AskAnswer
	// Episodes are labels of the plan's earlier sources, and Terms are
	// normalized words and phrases to search for.
	Episodes, Terms []string
}

type askClaim struct {
	Text string            `json:"text"`
	Refs []json.RawMessage `json:"refs"`
}

type askReply struct {
	// Claims is nil when the reply has no list of them.
	Claims []askClaim `json:"claims"`
	Lookup *struct {
		Episodes []string `json:"episodes"`
		Terms    []string `json:"terms"`
	} `json:"lookup"`
}

func readAsk(raw string) (askReply, error) {
	var reply askReply
	if err := decodeReply(raw, &reply); err != nil {
		return askReply{}, fmt.Errorf("%w: %w", ErrBadReply, err)
	}
	return reply, nil
}

// ParseAsk reads the reply to a call that answers. It keeps the claims that
// cite a line the call offered, and copies each cited line from the offer,
// never from the reply.
func (p AskPrompt) ParseAsk(raw string) (AskAnswer, error) {
	reply, err := readAsk(raw)
	if err != nil {
		return AskAnswer{}, err
	}
	if reply.Claims == nil {
		return AskAnswer{}, fmt.Errorf("%w: it has no claims", ErrBadReply)
	}
	return p.answer(reply.Claims), nil
}

// ParseRoute reads the reply to Call 1. Claims pass the same check as
// ParseAsk's. A look-up is taken when no claim survived.
func (p AskPrompt) ParseRoute(raw string) (AskRoute, error) {
	reply, err := readAsk(raw)
	if err != nil {
		return AskRoute{}, err
	}
	route := AskRoute{Answer: p.answer(reply.Claims)}
	switch {
	case reply.Lookup != nil && route.Answer.Text == "":
		route.LookUp = true
		route.Episodes = keep(reply.Lookup.Episodes, askMaxEpisodes, func(s string) (string, bool) {
			label := trimCite(s)
			return label, p.labels[label]
		})
		route.Terms = keep(reply.Lookup.Terms, askMaxTerms, func(s string) (string, bool) {
			term := dialogue.Normalize(s)
			return term, term != ""
		})
	case reply.Claims == nil:
		return AskRoute{}, fmt.Errorf("%w: it has no claims and no look-up", ErrBadReply)
	}
	return route, nil
}

// keep returns, in order and without repeats, the first limit entries of list
// that as accepts, as it returns them.
func keep(list []string, limit int, as func(string) (string, bool)) []string {
	var out []string
	for _, s := range list {
		v, ok := as(s)
		if ok && len(out) < limit && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// answer joins the claims that cite an offered line. A claim with no such line,
// or with no text or too much of it, is dropped. Lines are numbered in the
// order they are first cited.
func (p AskPrompt) answer(claims []askClaim) AskAnswer {
	out := AskAnswer{Sources: []AskCitation{}}
	pins := map[string]int{}
	var sentences []string
	for _, claim := range claims {
		if len(sentences) == askMaxClaims {
			break
		}
		text, ok := itemText(claim.Text)
		if !ok {
			continue
		}
		if text = withoutPins(text); text == "" {
			continue
		}
		var cited []int
		for _, raw := range claim.Refs {
			ref := trimCite(string(raw))
			line, ok := p.lines[ref]
			if !ok {
				continue
			}
			if pins[ref] == 0 {
				line.N = len(out.Sources) + 1
				pins[ref] = line.N
				out.Sources = append(out.Sources, line)
			}
			if !slices.Contains(cited, pins[ref]) {
				cited = append(cited, pins[ref])
			}
		}
		if len(cited) == 0 {
			continue
		}
		sentences = append(sentences, pinned(text, cited))
	}
	out.Text = strings.Join(sentences, " ")
	return out
}

// withoutPins removes what a model wrote that would read as a pin, so every pin
// of an answer stands for one of its sources.
func withoutPins(text string) string {
	for {
		next := modelPin.ReplaceAllString(text, "")
		if next == text {
			return oneLine(text)
		}
		text = next
	}
}

// pinned writes a claim's pins before its closing punctuation.
func pinned(text string, pins []int) string {
	body := strings.TrimRight(text, sentenceEnds)
	end := text[len(body):]
	var b strings.Builder
	b.WriteString(strings.TrimRight(body, " "))
	b.WriteByte(' ')
	for _, n := range pins {
		fmt.Fprintf(&b, "[%d]", n)
	}
	b.WriteString(end)
	return b.String()
}
