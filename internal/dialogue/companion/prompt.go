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

// The rules below keep a recap to what the lines show: an explicit speaker
// label is the only way to name a speaker, nothing says what anyone knew or
// felt, sound cues and "previously on" lines are not events, and names keep the
// subtitles' spelling.
const speakerRules = `A line may start with an explicit speaker label such as "MARLOW:". Name a person as the one who spoke or did something only when a line carries their label. A name inside a line may be the person spoken to, so never take a speaker from it. When unsure, describe the event without a person.
Never say what anyone knew, realized or felt.
Text in square brackets or parentheses inside a line that describes a sound, like [door slams] or (pills rattle), is a sound cue and not an event.
Spell every name exactly as the subtitles spell it.
Lines that say "previously on" or "next time on" are not events.`

const digestSystem = `You summarize one episode of a TV series, or one film, from its numbered subtitle lines, for a "previously on" recap.
Use only the subtitle lines below. Use no outside knowledge about any show or film.
` + speakerRules + `
Reply with one JSON object and nothing else: {"events":[{"cue":<number in square brackets of the line that shows the event>,"text":"<one sentence in the past tense>"}]}
Give 3 to 6 events in the order they happen. Each event is a different plot point that matters to the story.`

const soFarSystem = `You summarize the part of a TV episode or film that a viewer has watched so far, from its numbered subtitle lines, for a viewer who paused and wants to remember what has happened.
Use only the subtitle lines below. Use no outside knowledge about any show or film.
` + speakerRules + `
Reply with one JSON object and nothing else: {"events":[{"cue":<number in square brackets of the line that shows the event>,"text":"<one sentence in the past tense>"}]}
Give 2 to 5 events in the order they happen. Each event is a different plot point.`

// combineSystem has no empty answer: the combining call always writes bullets.
const combineSystem = `You write the "previously on" recap of a TV series for a viewer about to watch the next episode.
Use only the numbered facts below, each marked with an id in square brackets. Use no outside knowledge about any show.
Spell every name exactly as the facts spell it, and add no name the facts do not hold. Never say what anyone knew, realized or felt.
Reply with one JSON object and nothing else: {"bullets":[{"ref":"<id of the one fact the bullet rests on>","text":"<one sentence in the past tense>"}]}
Write 4 to 6 bullets in the order the facts come, picking the plot points that matter most for what comes next. Each bullet cites exactly one id from the list.`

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
// "Last season" plan. An input over the cap is cut from the middle.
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
	return Prompt{System: digestSystem, User: user + ":\n" + text, kind: digestPrompt, lines: lines}, nil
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
// plan from the digests of its text sources, by file ID. A source with no
// event falls back to its synopsis.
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
