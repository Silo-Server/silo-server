package companion

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/dialogue"
)

const (
	// digestInputChars and soFarInputChars cap the subtitle text of one call,
	// counted in characters.
	digestInputChars = 80_000
	soFarInputChars  = 80_000
	// digestMaxEvents, soFarMaxEvents and recapMaxBullets cap what one reply
	// may keep.
	digestMaxEvents = 6
	soFarMaxEvents  = 5
	recapMaxBullets = 6
	// itemMaxChars caps one event or bullet, in characters.
	itemMaxChars = 300

	cutMiddleNote = "(the middle of the transcript is cut)"
	cutStartNote  = "(the start of the transcript is cut)"
)

// recapRules keep a digest and a "So far" to what the lines show. Most lines
// carry no speaker label, so the model may work out who speaks from the lines
// around them, and leaves the name out when they do not settle it.
//
// The wording of the three prompts was chosen by blind comparison on real
// subtitles. Test a change to it against a real model the same way.
const recapRules = `Getting who did what right matters more than anything else. A wrong name is worse than no name.
Most lines carry no speaker label. Work out who speaks from the lines around them: how people address each other, what they answer, a name with a sound cue. A name inside a line is usually the person spoken to, not the speaker. After a change of scene, do not assume the last speaker is still there.
When the lines do not settle who it was, say it in a way that is still true: use a role the lines show ("a doctor", "his sister"), or tell what happened without saying who did it. Do not make a person out of a "he", "she" or "her" you cannot place, and do not guess whether someone is a he or a she.
Say only what happened. A plan, an offer, a threat or a question is not something that was done or agreed. Do not join two scenes into one, and do not add a cause or a motive the lines do not give.
Do not claim what anyone knew, realized or felt unless they say it.
Text in square brackets or parentheses that describes a sound is a sound cue and not an event.
Spell every name exactly as the subtitles spell it, and use one name for each person throughout.
Lines that say "previously on" or "next time on" are not events.`

const digestSystem = `You summarize one episode of a TV series, or one film, from its numbered subtitle lines, for a "previously on" recap.
Use only the description and the subtitle lines below. Use no outside knowledge about any show or film, even if you recognize it.
The description of the episode tells you who and what matters most. Take names and relationships from it when they fit the lines, but every event must rest on a line.
` + recapRules + `
Choose the events a later episode is most likely to build on: decisions, discoveries, reveals, deaths, betrayals, secrets, deals, changed relationships, and the situation the episode ends on.
Spread them over the whole episode, and make the last one how it ends.
Leave out arrivals, introductions, small talk, one-off jokes and minor details.
Write for someone who has forgotten the episode: say who a person is the first time you name them, and write no "someone", "the party" or "that choice" that the sentence does not explain. If the story has its own terms or rules, use them the way the lines do. One plot point to a sentence, in plain words.
Reply with one JSON object and nothing else: {"events":[{"cue":<number in square brackets of the line that shows the event>,"text":"<one sentence in the past tense, at most 30 words>"}]}
Give 3 to 6 events in the order they happen, each a different plot point.`

const soFarSystem = `You help a viewer who paused a TV episode or film and wants to remember what has happened so far. You work from its numbered subtitle lines.
Use only the subtitle lines below. Use no outside knowledge about any show or film, even if you recognize it.
` + recapRules + `
Choose what the viewer needs to pick the story up again: who the main people are and the situation they are in, what they want, the turning points, and where things stood at the pause.
Use at most one event for how it began. Give at least two to the latest third of the lines, and make the last one what was going on right before the pause.
Look for deals, betrayals, secrets and threats that are still open. They matter more than arrivals, introductions, small talk and minor details, which you leave out.
Write for someone who has forgotten the details: say who a person is the first time you name them, and write no "someone", "the party" or "that choice" that the sentence does not explain. One plot point to a sentence, in plain words.
Reply with one JSON object and nothing else: {"events":[{"cue":<number in square brackets of the line that shows the event>,"text":"<one sentence in the past tense, at most 30 words>"}]}
Give 2 to 5 events in the order they happen, each a different plot point. Give fewer when little has happened.`

// combineSystem has no empty answer: the combining call always writes bullets.
const combineSystem = `You write the "previously on" recap of a TV series for a viewer about to watch the next episode.
Use only the numbered facts below, each marked with an id in square brackets, such as [S01E03:e2] for season 1, episode 3. Use no outside knowledge about any show, even if you recognize it.
A line such as "S01E03 description: ..." is the episode's listing. Use it to see which storylines matter and who people are. Every bullet still rests on, and cites, one numbered fact.
Keep each fact true: do not change who did something, do not join two facts into a new claim, do not add a cause, and do not turn a plan into something that was done.
Spell every name exactly as the facts spell it, and add no name the facts do not hold. Do not claim what anyone knew, realized or felt unless a fact says so.
Pick the storylines that are still open and matter most for what comes next. Give the most room to the latest episode, and use older ones for what a viewer must know to follow it. The last bullet says where the story stands now.
Leave out side plots that are finished. Never use two bullets for the same development.
Write for someone who has forgotten the details: say who a person is the first time you name them, and write no "someone", "the party" or "that choice" that the sentence does not explain. One plot point to a bullet, in plain words.
Reply with one JSON object and nothing else: {"bullets":[{"ref":"<id of the one fact the bullet rests on>","text":"<one sentence in the past tense, at most 30 words>"}]}
Write 4 to 6 bullets in the order the facts come. Each bullet cites exactly one id from the list.`

var (
	// ErrNoLines means no subtitle line is left to offer a call.
	ErrNoLines = errors.New("no subtitle line is left to read")
	// ErrNoFacts means a combining call has no digest event or synopsis.
	ErrNoFacts = errors.New("no fact is left to write a recap from")
)

type promptKind int

const (
	digestPrompt promptKind = iota
	soFarPrompt
	combinePrompt
)

// offeredLine is a cue a prompt offered: what a reply may cite.
type offeredLine struct {
	start time.Duration
	text  string
}

// fact is a digest event or a synopsis a combining prompt offered.
type fact struct {
	episodeID string
	hasLine   bool
	line      int
	startMS   int64
	lineText  string
}

// Prompt is one call to the provider: what to send, and what its reply may
// cite. Only the builders below make one, from a RecapPlan.
type Prompt struct {
	System, User string
	kind         promptKind
	lines        map[int]offeredLine
	facts        map[string]fact
}

func (p Prompt) maxItems() int {
	switch p.kind {
	case digestPrompt:
		return digestMaxEvents
	case soFarPrompt:
		return soFarMaxEvents
	default:
		return recapMaxBullets
	}
}

// DigestPrompt asks for the events of one text source of a "Previously on" or
// "Last season" plan. The file's listing goes before its lines, as background
// no event may cite. An input over the cap is cut from the middle.
func DigestPrompt(plan RecapPlan, fileID int, cues []dialogue.Cue) (Prompt, error) {
	src, ok := plan.source(fileID)
	if !ok || src.SynopsisOnly || plan.kind == KindSoFar {
		return Prompt{}, fmt.Errorf("digest prompt: file %d is not a text source of the %s plan", fileID, plan.kind)
	}
	text, lines, cut := offer(cues, heard(cues, src.Cuts, endless), digestInputChars, capMiddle)
	if len(lines) == 0 {
		return Prompt{}, ErrNoLines
	}
	user := "Subtitle lines"
	if cut {
		user += " " + cutMiddleNote
	}
	if len(src.Listing) > 0 {
		user = "Description of this episode from its listing: " + digestListing(src.Listing) + "\n\n" + user
	}
	return Prompt{System: digestSystem, User: user + ":\n" + text, kind: digestPrompt, lines: lines}, nil
}

// digestListing is the listing on one line, each synopsis under its label when
// the file holds several episodes.
func digestListing(listing []listed) string {
	if len(listing) == 1 {
		return listing[0].synopsis
	}
	parts := make([]string, len(listing))
	for i, l := range listing {
		parts[i] = l.label + ": " + l.synopsis
	}
	return strings.Join(parts, " ")
}

// SoFarPrompt asks for the events of the part of the playing file that ended
// by the plan's point. An input over the cap keeps its end.
func SoFarPrompt(plan RecapPlan, cues []dialogue.Cue) (Prompt, error) {
	if plan.kind != KindSoFar || len(plan.sources) != 1 {
		return Prompt{}, fmt.Errorf("so far prompt: not a so far plan (%s)", plan.kind)
	}
	src := plan.sources[0]
	text, lines, cut := offer(cues, heard(cues, src.Cuts, plan.point), soFarInputChars, capTail)
	if len(lines) == 0 {
		return Prompt{}, ErrNoLines
	}
	user := "Subtitle lines of the part watched so far"
	if cut {
		user += " " + cutStartNote
	}
	return Prompt{System: soFarSystem, User: user + ":\n" + text, kind: soFarPrompt, lines: lines}, nil
}

// CombinePrompt asks for the bullets of a "Previously on" or "Last season"
// plan from the digests of its text sources, by file ID. The synopses of the
// episodes a source holds go before its events, as background no bullet may cite. A source with no
// event falls back to its synopsis, which then is a fact.
func CombinePrompt(plan RecapPlan, digests map[int][]DigestEvent) (Prompt, error) {
	if plan.kind == KindSoFar {
		return Prompt{}, errors.New("combine prompt: a so far plan has no digests")
	}
	facts := map[string]fact{}
	var b strings.Builder
	b.WriteString("Facts:\n")
	for _, s := range plan.sources {
		label := episodeLabel(s.Episode)
		events := digests[s.File.ID]
		if s.SynopsisOnly {
			events = nil
		}
		if len(events) > 0 {
			for _, l := range s.Listing {
				fmt.Fprintf(&b, "%s description: %s\n", l.label, l.synopsis)
			}
		}
		for i, ev := range events {
			ref := fmt.Sprintf("%s:e%d", label, i+1)
			facts[ref] = fact{episodeID: s.Episode.ContentID, hasLine: true, line: ev.Line, startMS: ev.StartMS, lineText: ev.LineText}
			fmt.Fprintf(&b, "[%s] %s\n", ref, oneLine(ev.Text))
		}
		if len(events) == 0 && s.Synopsis != "" {
			ref := label + ":syn"
			facts[ref] = fact{episodeID: s.Episode.ContentID}
			fmt.Fprintf(&b, "[%s] synopsis: %s\n", ref, oneLine(s.Synopsis))
		}
	}
	if len(facts) == 0 {
		return Prompt{}, ErrNoFacts
	}
	return Prompt{System: combineSystem, User: b.String(), kind: combinePrompt, facts: facts}, nil
}

func episodeLabel(e catalog.RecapEpisode) string {
	return fmt.Sprintf("S%02dE%02d", e.Season, e.Number)
}

// endless is the cutoff of an input with none.
const endless = time.Duration(math.MaxInt64)

func overlapsAny(c dialogue.Cue, spans []Span) bool {
	for _, s := range spans {
		if c.Start < s.End && c.End > s.Start {
			return true
		}
	}
	return false
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func lineText(c dialogue.Cue) string { return oneLine(c.Text) }

// heard returns the indexes of the cues a call may read: those that end by
// until and overlap none of cuts, in order, with a run of consecutive lines
// of the same text collapsed to its first. A line with no text is left out.
// The cutoff tests each cue's own end, so a short line that ends inside a
// longer, earlier one still counts.
func heard(cues []dialogue.Cue, cuts []Span, until time.Duration) []int {
	var (
		idx  []int
		last string
	)
	for i, c := range cues {
		text := lineText(c)
		if text == "" || c.End > until || overlapsAny(c, cuts) {
			continue
		}
		if len(idx) > 0 && text == last {
			continue
		}
		idx = append(idx, i)
		last = text
	}
	return idx
}

// capMode says which part of an over-long input a cap keeps.
type capMode int

const (
	// capMiddle keeps the start and the end.
	capMiddle capMode = iota
	// capTail keeps the end.
	capTail
)

type entry struct {
	index int
	line  string
	chars int
}

// offer writes "[index] text" for each cue of idx. Over maxChars, counted in
// characters and not bytes, it drops lines by mode and says so. It returns the
// text, the lines it offers by cue index, and whether it cut.
func offer(cues []dialogue.Cue, idx []int, maxChars int, mode capMode) (string, map[int]offeredLine, bool) {
	entries := make([]entry, len(idx))
	total := 0
	for i, n := range idx {
		line := fmt.Sprintf("[%d] %s\n", n, lineText(cues[n]))
		entries[i] = entry{index: n, line: line, chars: utf8.RuneCountInString(line)}
		total += entries[i].chars
	}
	cut := total > maxChars
	head, tail := len(entries), 0
	if cut {
		budget := 0
		if mode == capMiddle {
			budget = maxChars / 2
		}
		head = 0
		for used := 0; head < len(entries) && used+entries[head].chars <= budget; head++ {
			used += entries[head].chars
		}
		for used := 0; tail < len(entries)-head && used+entries[len(entries)-1-tail].chars <= maxChars-budget; tail++ {
			used += entries[len(entries)-1-tail].chars
		}
	}
	var b strings.Builder
	lines := make(map[int]offeredLine, head+tail)
	for i, e := range entries {
		if i >= head && i < len(entries)-tail {
			continue
		}
		if cut && mode == capMiddle && i == len(entries)-tail {
			b.WriteString(cutMiddleNote + "\n")
		}
		b.WriteString(e.line)
		lines[e.index] = offeredLine{start: cues[e.index].Start, text: lineText(cues[e.index])}
	}
	return b.String(), lines, cut
}
