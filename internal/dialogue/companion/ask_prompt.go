package companion

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	aitranslate "github.com/Silo-Server/silo-server/internal/ai/translate"
	"github.com/Silo-Server/silo-server/internal/dialogue"
)

const (
	// askInputChars caps the subtitle lines one Ask call offers, counted in
	// characters.
	askInputChars = 80_000
	// askRecentTailChars is how much of the playing file, ending at the
	// playhead, every call keeps room for.
	askRecentTailChars = 20_000
	// askMapChars caps the map of earlier summaries Call 1 reads.
	askMapChars = 45_000
)

// speakerRules keep an Ask answer to what the lines show: an explicit speaker
// label is the only way to name a speaker, nothing says what anyone knew or
// felt, sound cues and "previously on" lines are not events, and names keep the
// subtitles' spelling.
const speakerRules = `A line may start with an explicit speaker label such as "MARLOW:". Name a person as the one who spoke or did something only when a line carries their label. A name inside a line may be the person spoken to, so never take a speaker from it. When unsure, describe the event without a person.
Never say what anyone knew, realized or felt.
Text in square brackets or parentheses inside a line that describes a sound, like [door slams] or (pills rattle), is a sound cue and not an event.
Spell every name exactly as the subtitles spell it.
Lines that say "previously on" or "next time on" are not events.`

// askRouteSystem is Call 1: answer from the recent lines, or say what to look up.
const askRouteSystem = `You answer a viewer's question about the story so far of a TV series or film they are watching.
You may be given short summaries of earlier episodes or parts, oldest first, each under its label. Then come the latest numbered subtitle lines of what is playing, each written as [id] text.
Use only what you are given. Use no outside knowledge about any show or film.
` + speakerRules + `
Reply with one JSON object and nothing else, in one of these three forms:
{"claims":[{"text":"<one sentence>","refs":["<line id>"]}]} when the numbered lines answer the question. Write at most 4 claims of at most 300 characters each, in the language of the question. Each claim cites the ids of the lines it rests on, copied exactly from their square brackets. Only numbered lines can be cited; summaries cannot.
{"lookup":{"episodes":["<label>"],"terms":["<word or short phrase>"]}} when the answer needs lines you were not given. Name at most 3 labels of earlier episodes or parts, and at most 4 words or short phrases to search the subtitles for, in the language of the subtitles.
{"claims":[]} when the story so far does not answer the question.`

// askAnswerSystem is Call 2: answer from the offered lines.
const askAnswerSystem = `You answer a viewer's question about the story so far of a TV series or film they are watching, from numbered subtitle lines, each written as [id] text.
Use only the subtitle lines you are given. Use no outside knowledge about any show or film.
` + speakerRules + `
Reply with one JSON object and nothing else: {"claims":[{"text":"<one sentence>","refs":["<line id>"]}]}
Write at most 4 claims of at most 300 characters each, in the language of the question. Each claim cites the ids of the lines it rests on, copied exactly from their square brackets. When the lines do not answer the question, reply {"claims":[]}.`

// askReplyLanguage ends the user text of both calls. It repeats the system
// texts' language rule after the question: with the rule only above the
// subtitle lines, some English questions were answered in Spanish. Change the
// wording only with a new test against a real model. A shorter sentence without
// the example, and this one beginning "Write the claims in", both failed.
const askReplyLanguage = "Reply in the language the question is written in: an English question gets English claims, a Spanish question gets Spanish claims."

// AskPrompt is one call of an Ask: what to send, and what its reply may cite.
// Only AskRoutePrompt and AskAnswerPrompt make one, from an AskPlan.
type AskPrompt struct {
	System, User string
	// lines holds every line the call offered, by its ref, such as S01E03#412.
	lines map[string]AskCitation
	// labels are the earlier sources a Call 1 reply may ask to read.
	labels map[string]bool
	// read holds the earlier files whose lines or summary the call offered.
	read map[int]bool
}

// AskPick is a run of cues Call 2 would like to offer from one of the plan's
// files, by their indexes in its transcript.
type AskPick struct {
	FileID int
	Cues   []int
}

// AskRoutePrompt is Call 1 of an Ask whose lines do not fit one call: the
// summaries of the earlier sources, the recent tail of the playing file and the
// question. Only the tail can be cited. digests are the stored summaries by
// file ID; one of a file that is not an earlier source is not read.
func AskRoutePrompt(plan AskPlan, playing []dialogue.Cue, digests map[int][]DigestEvent, question string) (AskPrompt, error) {
	lines := newAskOffer(plan, map[int][]dialogue.Cue{plan.playing.file.ID: playing})
	lines.add(plan.playing.file.ID, plan.recentTail(playing))
	if lines.used == 0 && len(plan.earlier) == 0 {
		return AskPrompt{}, ErrNoLines
	}
	prompt := newAskPrompt(askRouteSystem)

	var b strings.Builder
	language := aitranslate.LanguageDisplayName(plan.language)
	if language == "" {
		language = plan.language
	}
	fmt.Fprintf(&b, "The subtitles are in %s.\n", language)
	if len(plan.earlier) > 0 {
		summaries, read := plan.storyMap(digests)
		b.WriteString("\nEarlier, oldest first:\n" + summaries)
		prompt.read = read
		for _, src := range plan.earlier {
			prompt.labels[src.label] = true
		}
	}
	if lines.used > 0 {
		b.WriteString("\nThe latest subtitle lines of what is playing:\n")
		lines.write(&b, &prompt)
	}
	fmt.Fprintf(&b, "\nQuestion: %s\n\n%s", oneLine(question), askReplyLanguage)
	prompt.User = b.String()
	return prompt, nil
}

// AskAnswerPrompt is the call that answers from subtitle lines. cues holds the
// transcripts by file ID. It offers the recent tail of the playing file and
// then the picks in order, while they fit in askInputChars, and writes them in
// story order. A picked cue the plan bars is left out.
func AskAnswerPrompt(plan AskPlan, cues map[int][]dialogue.Cue, picks []AskPick, question string) (AskPrompt, error) {
	lines := newAskOffer(plan, cues)
	lines.add(plan.playing.file.ID, plan.recentTail(cues[plan.playing.file.ID]))
	for _, pick := range picks {
		lines.add(pick.FileID, pick.Cues)
	}
	if lines.used == 0 {
		return AskPrompt{}, ErrNoLines
	}
	prompt := newAskPrompt(askAnswerSystem)

	var b strings.Builder
	b.WriteString("Subtitle lines, in story order:\n")
	lines.write(&b, &prompt)
	fmt.Fprintf(&b, "\nQuestion: %s\n\n%s", oneLine(question), askReplyLanguage)
	prompt.User = b.String()
	return prompt, nil
}

func newAskPrompt(system string) AskPrompt {
	return AskPrompt{System: system, lines: map[string]AskCitation{}, labels: map[string]bool{}, read: map[int]bool{}}
}

// source returns the plan's source of fileID and how far into it a call may
// read: to the playhead for the playing file, and to the end for an earlier one.
func (p *AskPlan) source(fileID int) (askSource, time.Duration, bool) {
	if p.playing.file.ID == fileID {
		return p.playing, p.at, true
	}
	for _, src := range p.earlier {
		if src.file.ID == fileID {
			return src, endless, true
		}
	}
	return askSource{}, 0, false
}

// readable returns the indexes of the cues of one of the plan's files that a
// call may offer, in order. A file that is not one of the plan's has none.
func (p *AskPlan) readable(fileID int, cues []dialogue.Cue) []int {
	src, until, ok := p.source(fileID)
	if !ok {
		return nil
	}
	return heard(cues, src.cuts, until)
}

// recentTail returns the last readable cues of the playing file that fit in
// askRecentTailChars.
func (p *AskPlan) recentTail(playing []dialogue.Cue) []int {
	idx := p.readable(p.playing.file.ID, playing)
	from := len(idx)
	for used := 0; from > 0; from-- {
		used += askCost(p.playing.label, idx[from-1], playing[idx[from-1]])
		if used > askRecentTailChars {
			break
		}
	}
	return idx[from:]
}

// askRef names one cue of a source, as a call offers it and a reply cites it.
func askRef(label string, index int) string { return fmt.Sprintf("%s#%d", label, index) }

// askLine is a cue as a call offers it.
func askLine(ref string, c dialogue.Cue) string { return "[" + ref + "] " + lineText(c) + "\n" }

// askCost counts what offering a cue takes from a cap, in characters.
func askCost(label string, index int, c dialogue.Cue) int {
	return utf8.RuneCountInString(askLine(askRef(label, index), c))
}

// storyMap writes the earlier sources, oldest first, each as its label and the
// events of its summary, within askMapChars. The newest summaries are kept;
// older sources keep their label only. It also returns the files whose summary
// it wrote.
func (p *AskPlan) storyMap(digests map[int][]DigestEvent) (string, map[int]bool) {
	blocks := make([]string, len(p.earlier))
	used, first := 0, len(p.earlier)
	for ; first > 0; first-- {
		label := p.earlier[first-1].label + "\n"
		if used+utf8.RuneCountInString(label) > askMapChars {
			break
		}
		used += utf8.RuneCountInString(label)
		blocks[first-1] = label
	}
	read := map[int]bool{}
	for i := len(blocks) - 1; i >= first; i-- {
		id := p.earlier[i].file.ID
		var events strings.Builder
		for _, ev := range digests[id] {
			fmt.Fprintf(&events, "- %s\n", oneLine(ev.Text))
		}
		n := utf8.RuneCountInString(events.String())
		if n == 0 {
			continue
		}
		if used+n > askMapChars {
			break
		}
		used += n
		blocks[i] += events.String()
		read[id] = true
	}
	return strings.Join(blocks, ""), read
}

// askOffer gathers the lines of one call within askInputChars.
type askOffer struct {
	plan AskPlan
	cues map[int][]dialogue.Cue
	// readable and taken hold cue indexes by file ID.
	readable, taken map[int]map[int]bool
	used            int
}

func newAskOffer(plan AskPlan, cues map[int][]dialogue.Cue) *askOffer {
	return &askOffer{plan: plan, cues: cues, readable: map[int]map[int]bool{}, taken: map[int]map[int]bool{}}
}

// add takes, in order, the picked cues of one file that the plan allows and
// that still fit.
func (o *askOffer) add(fileID int, picked []int) {
	src, _, ok := o.plan.source(fileID)
	if !ok {
		return
	}
	if o.readable[fileID] == nil {
		o.readable[fileID], o.taken[fileID] = map[int]bool{}, map[int]bool{}
		for _, i := range o.plan.readable(fileID, o.cues[fileID]) {
			o.readable[fileID][i] = true
		}
	}
	for _, i := range picked {
		if !o.readable[fileID][i] || o.taken[fileID][i] {
			continue
		}
		if n := askCost(src.label, i, o.cues[fileID][i]); o.used+n <= askInputChars {
			o.used += n
			o.taken[fileID][i] = true
		}
	}
}

// write appends the taken lines to b in story order and records them in p.
func (o *askOffer) write(b *strings.Builder, p *AskPrompt) {
	for _, src := range append(slices.Clone(o.plan.earlier), o.plan.playing) {
		id := src.file.ID
		for _, i := range slices.Sorted(maps.Keys(o.taken[id])) {
			c := o.cues[id][i]
			ref := askRef(src.label, i)
			b.WriteString(askLine(ref, c))
			p.lines[ref] = AskCitation{
				FileID: id, ContentID: src.contentID, Season: src.season, Episode: src.episode, Part: src.part,
				Start: c.Start, Text: lineText(c),
			}
			if id != o.plan.playing.file.ID {
				p.read[id] = true
			}
		}
	}
}
