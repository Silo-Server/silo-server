package companion

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/dialogue"
	"github.com/Silo-Server/silo-server/internal/models"
)

func fixtureCues(n int) []dialogue.Cue {
	cues := make([]dialogue.Cue, n)
	for i := range cues {
		cues[i] = dialogue.Cue{
			Start: time.Duration(i*5) * time.Second, End: time.Duration(i*5+4) * time.Second,
			Text: fmt.Sprintf("Line %d of the file.", i),
		}
	}
	return cues
}

// fixturePrompts builds one prompt of each kind from real plans: a digest of
// episode 2 over ten cues, "So far" over the same ten, and the combining call
// over digests of episodes 1, 2 and 4 and the synopsis of episode 3.
func fixturePrompts(t testing.TB) (digest, soFar, combine Prompt) {
	t.Helper()
	plan := fixturePlan(t)
	digest, err := DigestPrompt(plan, 12, fixtureCues(10))
	if err != nil {
		t.Fatalf("DigestPrompt: %v", err)
	}
	soPlan, err := BuildPlan(PlanInput{
		Kind:      KindSoFar,
		Playing:   catalog.DialogueFile{File: &models.MediaFile{ID: 21, Duration: 3000}, EpisodeID: "e1", Season: 1, Episode: 1},
		At:        600 * time.Second,
		Languages: map[int][]string{21: {"en"}},
	})
	if err != nil {
		t.Fatalf("BuildPlan: %v", err)
	}
	soFar, err = SoFarPrompt(soPlan, fixtureCues(10))
	if err != nil {
		t.Fatalf("SoFarPrompt: %v", err)
	}
	event := func(line int) DigestEvent {
		return DigestEvent{Line: line, StartMS: int64(line) * 5000, Text: fmt.Sprintf("Event on line %d.", line), LineText: fmt.Sprintf("Line %d of the file.", line)}
	}
	combine, err = CombinePrompt(plan, map[int][]DigestEvent{11: {event(2)}, 12: {event(1), event(6)}, 14: {event(3)}})
	if err != nil {
		t.Fatalf("CombinePrompt: %v", err)
	}
	return digest, soFar, combine
}

func eventsReply(cue int, text string) string {
	return fmt.Sprintf(`{"events":[{"cue":%d,"text":%q}]}`, cue, text)
}

func checkItemText(t *testing.T, what, text string) {
	t.Helper()
	if n := utf8.RuneCountInString(text); n == 0 || n > itemMaxChars {
		t.Errorf("%s: an item has %d characters of text, want 1 to %d", what, n, itemMaxChars)
	}
}

func checkDigest(t *testing.T, p Prompt, events []DigestEvent) {
	t.Helper()
	if len(events) == 0 {
		t.Errorf("digest: a reply with no usable item was accepted")
	}
	if len(events) > digestMaxEvents {
		t.Errorf("digest: %d events, want at most %d", len(events), digestMaxEvents)
	}
	for _, ev := range events {
		line, offered := p.lines[ev.Line]
		switch {
		case !offered:
			t.Errorf("digest: an event cites cue %d, which the prompt did not offer", ev.Line)
		case ev.StartMS != line.start.Milliseconds() || ev.LineText != line.text:
			t.Errorf("digest: an event's line text or time came from the reply: %+v, offered %+v", ev, line)
		}
		checkItemText(t, "digest", ev.Text)
	}
}

func checkSoFar(t *testing.T, p Prompt, bullets []Bullet) {
	t.Helper()
	if len(bullets) == 0 {
		t.Errorf("so far: a reply with no usable item was accepted")
	}
	if len(bullets) > soFarMaxEvents {
		t.Errorf("so far: %d events, want at most %d", len(bullets), soFarMaxEvents)
	}
	for _, b := range bullets {
		if b.Line == nil || b.StartMS == nil || b.LineText == nil {
			t.Errorf("so far: an event has no line: %+v", b)
			continue
		}
		line, offered := p.lines[*b.Line]
		switch {
		case !offered:
			t.Errorf("so far: an event cites cue %d, which the prompt did not offer", *b.Line)
		case *b.StartMS != line.start.Milliseconds() || *b.LineText != line.text:
			t.Errorf("so far: an event's line text or time came from the reply: %+v, offered %+v", b, line)
		}
		checkItemText(t, "so far", b.Text)
	}
}

func checkCombine(t *testing.T, p Prompt, bullets []Bullet) {
	t.Helper()
	if len(bullets) == 0 {
		t.Errorf("combine: a reply with no usable item was accepted")
	}
	if len(bullets) > recapMaxBullets {
		t.Errorf("combine: %d bullets, want at most %d", len(bullets), recapMaxBullets)
	}
	for _, b := range bullets {
		cited := false
		for _, f := range p.facts {
			cited = cited || reflect.DeepEqual(f.bullet(b.Text), b)
		}
		if !cited {
			t.Errorf("combine: a bullet cites no fact the prompt offered: %+v", b)
		}
		checkItemText(t, "combine", b.Text)
	}
}

// FuzzParseReply feeds the three parsers any reply. Whatever comes back, each
// kept item cites a cue or fact its prompt offered, its line text and time are
// the offered ones, its text is short, and a reply with nothing usable is an
// error. Its seeds run in go test.
func FuzzParseReply(f *testing.F) {
	digest, soFar, combine := fixturePrompts(f)
	many := make([]string, 10)
	for i := range many {
		many[i] = fmt.Sprintf(`{"cue":%d,"text":"Event %d."}`, i, i)
	}
	injected := `"line_text":"zz injected zz","start_ms":424242,"line":77,"episode_id":"zz"`
	for _, seed := range []string{
		eventsReply(2, "A thing happened."),
		`{"bullets":[{"ref":"S01E02:e1","text":"First."},{"ref":"S01E03:syn","text":"Third."}]}`,
		"```json\n" + eventsReply(3, "Fenced.") + "\n```",
		`{"events":[{"cue":"[3]","text":"Bracketed."},{"cue":"4","text":"Quoted."},{"cue":5.0,"text":"Float."}]}`,
		`{"events":[{"cue":99,"text":"Unoffered."},{"cue":-1,"text":"Negative."},{"cue":2.5,"text":"Fractional."},{"cue":4294967296,"text":"Huge."},{"cue":"NaN","text":"NaN."}]}`,
		`{"bullets":[{"ref":"S09E09:e1","text":"Unoffered."},{"ref":"","text":"Blank."}]}`,
		`{"events":[{"cue":1,"text":"Injected.",` + injected + `}],"bullets":[{"ref":"S01E01:e1","text":"Injected.",` + injected + `}]}`,
		eventsReply(1, strings.Repeat("x", 300)),
		eventsReply(1, strings.Repeat("x", 301)),
		`{"events":[` + strings.Join(many, ",") + `],"bullets":[{"ref":"S01E01:e1","text":"One."},{"ref":"S01E02:e1","text":"Two."},{"ref":"S01E02:e2","text":"Three."},{"ref":"S01E03:syn","text":"Four."},{"ref":"S01E04:e1","text":"Five."},{"ref":"S01E01:e1","text":"Six."},{"ref":"S01E01:e1","text":"Seven."}]}`,
		"", "{}", "[]", "null", `{"events":null}`, `{"events":"no"}`, `{"events":[{"cue":1}]}`,
		`{"events":[{"cue":1,"text":"  "}]}`, `{"events":[{"cue":1,"text":5}]}`, `{"bullets":[{"ref":7,"text":"Number."}]}`,
		strings.Repeat("{", 1000), `{"events":[{"cue":1,"text":"x"}]} {"events":[]}`,
		strings.Repeat(" ", maxReplyBytes) + `{"events":[{"cue":1,"text":"Late."}],"bullets":[{"ref":"S01E01:e1","text":"Late."}]}`,
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		tooBig := func(what string) {
			if len(raw) > maxReplyBytes {
				t.Errorf("%s: a reply of %d bytes was read, over the %d cap", what, len(raw), maxReplyBytes)
			}
		}
		if events, err := digest.ParseDigest(raw); err == nil {
			tooBig("digest")
			checkDigest(t, digest, events)
		} else if events != nil {
			t.Errorf("digest: a failed parse returned %d events", len(events))
		}
		if bullets, err := soFar.ParseBullets(raw); err == nil {
			tooBig("so far")
			checkSoFar(t, soFar, bullets)
		} else if bullets != nil {
			t.Errorf("so far: a failed parse returned %d events", len(bullets))
		}
		if bullets, err := combine.ParseBullets(raw); err == nil {
			tooBig("combine")
			checkCombine(t, combine, bullets)
		} else if bullets != nil {
			t.Errorf("combine: a failed parse returned %d bullets", len(bullets))
		}
	})
}

// TestReplyShapes pins the reply shapes the parsers accept and the items they
// drop, which the fuzz target's safety properties cannot tell from a parser
// that reads less: a cue number in the forms models write, a reply inside a
// code fence or text, and an item that cites nothing offered.
func TestReplyShapes(t *testing.T) {
	digest, _, combine := fixturePrompts(t)
	one := eventsReply(3, "A.")
	long := strings.Repeat("x", itemMaxChars+1)
	for _, tc := range []struct {
		name string
		raws []string
		want []string
	}{
		{"a plain reply", []string{one}, []string{"3:A."}},
		{"a code fence or text around the reply", []string{"```json\n" + one + "\n```", "Here it is: " + one + " Hope that helps."}, []string{"3:A."}},
		{"a cue written as a string or in brackets or with a hash", []string{
			`{"events":[{"cue":"3","text":"A."}]}`, `{"events":[{"cue":"[3]","text":"A."}]}`,
			`{"events":[{"cue":"#3","text":"A."}]}`, `{"events":[{"cue":[3],"text":"A."}]}`,
		}, []string{"3:A."}},
		{"an item that cites nothing offered or has no usable text is dropped", []string{
			`{"events":[{"cue":99,"text":"Not offered."},{"cue":"NaN","text":"Not a number."},{"cue":4,"text":"  "},` +
				`{"cue":5,"text":"` + long + `"},{"cue":6,"text":"Kept."}]}`,
		}, []string{"6:Kept."}},
		{"items keep the reply's order", []string{`{"events":[{"cue":7,"text":"C."},{"cue":2,"text":"A."},{"cue":5,"text":"B."}]}`}, []string{"7:C.", "2:A.", "5:B."}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, raw := range tc.raws {
				events, err := digest.ParseDigest(raw)
				var got []string
				for _, ev := range events {
					got = append(got, fmt.Sprintf("%d:%s", ev.Line, ev.Text))
				}
				if !reflect.DeepEqual(got, tc.want) {
					t.Errorf("reply %.60q: got %v, err %v; want %v", raw, got, err, tc.want)
				}
			}
		})
	}

	t.Run("a combining reply cites facts and a synopsis has no line", func(t *testing.T) {
		raw := `{"bullets":[{"ref":"[S01E01:e1]","text":"A."},{"ref":"S01E03:syn","text":"B."},{"ref":"S01E01:zz","text":"C."}]}`
		got, err := combine.ParseBullets(raw)
		if err != nil || len(got) != 2 {
			t.Fatalf("got %d bullets, err %v; want 2", len(got), err)
		}
		first, second := got[0], got[1]
		switch {
		case first.EpisodeID == nil || *first.EpisodeID != "e1" || first.Line == nil || *first.Line != 2:
			t.Errorf("first bullet = %+v; want episode e1 and line 2", first)
		case second.EpisodeID == nil || *second.EpisodeID != "e3" || second.Line != nil || second.LineText != nil:
			t.Errorf("second bullet = %+v; want episode e3 and no line", second)
		}
	})
}
