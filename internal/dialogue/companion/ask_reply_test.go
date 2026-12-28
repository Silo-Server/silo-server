package companion

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/dialogue"
)

// askReplyCase is one reply and what reading it must give.
type askReplyCase struct {
	name, reply string
	// text is the answer, and refs the lines its pins stand for, in pin order.
	text string
	refs []string
	bad  bool
}

var (
	askPinGroups = regexp.MustCompile(`(\[\d+\])+`)
	askPinNumber = regexp.MustCompile(`\d+`)
	askEndsInPin = regexp.MustCompile(`\[\d+\][.!?…。．！？؟।]*$`)
)

// claimsReply writes a reply with one claim for each text and its refs, which
// are JSON strings or nothing.
func claimsReply(claims ...[]string) string {
	out := make([]string, len(claims))
	for i, c := range claims {
		refs := make([]string, len(c)-1)
		for j, ref := range c[1:] {
			refs[j] = strconv.Quote(ref)
		}
		out[i] = fmt.Sprintf(`{"text":%q,"refs":[%s]}`, c[0], strings.Join(refs, ","))
	}
	return `{"claims":[` + strings.Join(out, ",") + `]}`
}

// askPrompts holds an answer call and a Call 1 over a split movie, and the
// lines each offered, as the test knows them.
type askPrompts struct {
	answer, route AskPrompt
	offered, tail map[string]AskCitation
}

func newAskPrompts(t testing.TB) askPrompts {
	t.Helper()
	plan := askSplitPlan(t, time.Hour)
	line := func(start int, text string) dialogue.Cue {
		return askCue(time.Duration(start)*time.Second, time.Duration(start+2)*time.Second, text)
	}
	first := []dialogue.Cue{line(0, "<i>TOMAS:</i> I moved the ledger."), line(3, "ELI: The boathouse is locked.")}
	second := []dialogue.Cue{line(10, "MARA: Tomas has the key."), line(13, "[door slams]"), line(16, "MARA: Where is it?")}
	answer, err := AskAnswerPrompt(plan, map[int][]dialogue.Cue{1: first, 2: second},
		[]AskPick{{FileID: 1, Cues: []int{0, 1}}}, "Where is the ledger?")
	if err != nil {
		t.Fatalf("AskAnswerPrompt: %v", err)
	}
	route, err := AskRoutePrompt(plan, second, nil, "Where is the ledger?")
	if err != nil {
		t.Fatalf("AskRoutePrompt: %v", err)
	}
	p := askPrompts{answer: answer, route: route, offered: map[string]AskCitation{}, tail: map[string]AskCitation{}}
	for n, cues := range [][]dialogue.Cue{first, second} {
		part := n + 1
		for i, c := range cues {
			ref := fmt.Sprintf("PART%d#%d", part, i)
			p.offered[ref] = AskCitation{FileID: part, ContentID: "movie", Part: part, Start: c.Start, Text: c.Text}
			// Call 1 offers the playing part only.
			if part == 2 {
				p.tail[ref] = p.offered[ref]
			}
		}
	}
	return p
}

// check compares what reading c.reply gave with what c says it must give.
func (c askReplyCase) check(t testing.TB, what string, offered map[string]AskCitation, got AskAnswer, err error) {
	t.Helper()
	if c.bad {
		if !errors.Is(err, ErrBadReply) {
			t.Errorf("%s, %s: a reply that is not the object asked for was read", what, c.name)
		}
		return
	}
	want := make([]AskCitation, len(c.refs))
	for i, ref := range c.refs {
		want[i] = offered[ref]
		want[i].N = i + 1
	}
	if err != nil || got.Text != c.text || !slices.Equal(got.Sources, want) {
		t.Errorf("%s, %s: wrong answer", what, c.name)
		t.Logf("error %v, text %q, want %q, sources %+v, want %+v", err, got.Text, c.text, got.Sources, want)
	}
}

// answerCases are replies to the answer call.
func answerCases() []askReplyCase {
	return []askReplyCase{
		{name: "cited", reply: claimsReply([]string{"Tomas moved the ledger.", "PART1#0"}),
			text: "Tomas moved the ledger [1].", refs: []string{"PART1#0"}},
		{name: "fenced, bracketed ref, HTML", reply: "```json\n" + claimsReply([]string{"<b>Tomas</b> has the key!", "[PART2#0]"}) + "\n```",
			text: "<b>Tomas</b> has the key [1]!", refs: []string{"PART2#0"}},
		{name: "cited and uncited claims", reply: claimsReply(
			[]string{"Mara asked where it is.", "PART2#2"},
			[]string{"Nothing backs this."},
			[]string{"Neither does this.", "PART2#99", "S01E01#0"},
			[]string{"Eli spoke?", "PART1#1", "PART2#2", "PART1#1"}),
			text: "Mara asked where it is [1]. Eli spoke [2][1]?", refs: []string{"PART2#2", "PART1#1"}},
		{name: "unoffered refs", reply: claimsReply([]string{"Made up.", "PART3#0", "PART1#9"})},
		{name: "ranges", reply: claimsReply(
			[]string{"A range.", "PART2#0-2"}, []string{"Another.", "PART1#0..PART1#1"}, []string{"A list.", "PART1#0,1"})},
		{name: "digest-style refs", reply: claimsReply([]string{"From a summary.", "PART1", "PART1:e1"})},
		{name: "five claims", reply: claimsReply(
			[]string{"One.", "PART1#0"}, []string{"Two.", "PART1#0"}, []string{"Three.", "PART1#0"},
			[]string{"Four.", "PART1#0"}, []string{"Five.", "PART1#1"}),
			text: "One [1]. Two [1]. Three [1]. Four [1].", refs: []string{"PART1#0"}},
		{name: "claim too long", reply: claimsReply([]string{strings.Repeat("é", 301), "PART1#1"}, []string{"Short.", "PART1#0"}),
			text: "Short [1].", refs: []string{"PART1#0"}},
		{name: "pins the model wrote", reply: claimsReply([]string{"Tomas [7] moved it [[PART2#0]1].", "PART1#0"}),
			text: "Tomas moved it [1].", refs: []string{"PART1#0"}},
		{name: "no claim", reply: `{"claims":[]}`},
		{name: "prose", reply: "I think Tomas did it.", bad: true},
		{name: "broken JSON", reply: `{"claims":[}`, bad: true},
		{name: "no claims member", reply: `{}`, bad: true},
		{name: "refs not a list", reply: `{"claims":[{"text":"A.","refs":"PART1#0"}]}`, bad: true},
	}
}

// routeCases are replies to Call 1 that ask for no look-up.
func routeCases() []askReplyCase {
	return []askReplyCase{
		{name: "claims", reply: claimsReply([]string{"Tomas has the key.", "PART2#0"}),
			text: "Tomas has the key [1].", refs: []string{"PART2#0"}},
		{name: "claims citing a line it did not offer", reply: claimsReply([]string{"Tomas moved it.", "PART1#0"})},
		{name: "no claim", reply: `{"claims":[]}`},
		{name: "nothing asked for", reply: `{}`, bad: true},
	}
}

// askLookUps are replies to Call 1 that ask for a look-up, and what is kept of
// each.
var askLookUps = []struct {
	reply           string
	episodes, terms []string
}{
	{`{"lookup":{"episodes":["PART2","S01E01","[PART1]","PART1"],"terms":["  Ledger! ","!!","Boat House","ledger","key","ELI","door"]}}`,
		[]string{"PART1"}, []string{"ledger", "boat house", "key", "eli"}},
	{`{"claims":[],"lookup":{"terms":["ledger"]}}`, nil, []string{"ledger"}},
}

func FuzzParseAsk(f *testing.F) {
	p := newAskPrompts(f)
	for _, c := range answerCases() {
		got, err := p.answer.ParseAsk(c.reply)
		c.check(f, "ParseAsk", p.offered, got, err)
		f.Add(c.reply)
	}
	over := askReplyCase{name: "over the size cap", reply: `{"claims":[],"pad":"` + strings.Repeat("x", maxReplyBytes) + `"}`, bad: true}
	got, err := p.answer.ParseAsk(over.reply)
	over.check(f, "ParseAsk", p.offered, got, err)

	// Call 1's claims pass the same check, against the lines Call 1 offered.
	for _, c := range routeCases() {
		got, err := p.route.ParseRoute(c.reply)
		if got.LookUp {
			f.Errorf("ParseRoute, %s: a reply with no look-up asks for one", c.name)
		}
		c.check(f, "ParseRoute", p.offered, got.Answer, err)
		f.Add(c.reply)
	}
	for _, c := range askLookUps {
		got, err := p.route.ParseRoute(c.reply)
		if err != nil || !got.LookUp || !slices.Equal(got.Episodes, c.episodes) || !slices.Equal(got.Terms, c.terms) {
			f.Errorf("ParseRoute: wrong look-up")
			f.Logf("reply %s, error %v, got %+v", c.reply, err, got)
		}
		f.Add(c.reply)
	}

	f.Fuzz(func(t *testing.T, raw string) {
		got, err := p.answer.ParseAsk(raw)
		checkAskReply(t, p.offered, raw, got, err)
		route, err := p.route.ParseRoute(raw)
		if route.LookUp {
			checkAskLookUp(t, route)
			return
		}
		checkAskReply(t, p.tail, raw, route.Answer, err)
	})
}

// checkAskLookUp holds what must be true of any look-up over the split movie.
func checkAskLookUp(t *testing.T, route AskRoute) {
	t.Helper()
	if len(route.Episodes) > askMaxEpisodes || slices.ContainsFunc(route.Episodes, func(l string) bool { return l != "PART1" }) {
		t.Errorf("a look-up names %q, not at most 3 earlier labels", route.Episodes)
	}
	notNormal := func(s string) bool { return s == "" || s != dialogue.Normalize(s) }
	if len(route.Terms) > askMaxTerms || slices.ContainsFunc(route.Terms, notNormal) {
		t.Errorf("a look-up has terms %q, not at most 4 normalized ones", route.Terms)
	}
}

// checkAskReply holds what must be true of any answer: every source is a line
// that was offered and that the reply names, pins stand for the sources in the
// order they are first cited, and there are at most 4 claims, the last ending
// in its pins.
func checkAskReply(t *testing.T, offered map[string]AskCitation, raw string, got AskAnswer, err error) {
	t.Helper()
	if err != nil {
		if !errors.Is(err, ErrBadReply) {
			t.Errorf("error %v is not ErrBadReply", err)
		}
		return
	}
	if got.Sources == nil || (got.Text == "") != (len(got.Sources) == 0) {
		t.Errorf("answer %q has sources %+v", got.Text, got.Sources)
	}
	for i, source := range got.Sources {
		named := false
		for ref, line := range offered {
			line.N = i + 1
			named = named || (line == source && strings.Contains(raw, ref))
		}
		if !named {
			t.Errorf("source %+v is not an offered line the reply names", source)
		}
	}
	groups := askPinGroups.FindAllString(got.Text, -1)
	if len(groups) > askMaxClaims {
		t.Errorf("answer %q holds %d claims", got.Text, len(groups))
	}
	seen := 0
	for _, pin := range askPinNumber.FindAllString(strings.Join(groups, ""), -1) {
		n, _ := strconv.Atoi(pin)
		if n < 1 || n > seen+1 {
			t.Errorf("answer %q does not number its lines in the order cited", got.Text)
		}
		seen = max(seen, n)
	}
	if seen != len(got.Sources) {
		t.Errorf("answer %q pins %d lines and has %d sources", got.Text, seen, len(got.Sources))
	}
	if got.Text != "" && !askEndsInPin.MatchString(got.Text) {
		t.Errorf("answer %q ends in a claim without a pin", got.Text)
	}
}
