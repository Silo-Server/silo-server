package companion

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/dialogue"
	"github.com/Silo-Server/silo-server/internal/models"
)

// askSplitPlan plans a movie in two parts, file 1 and file 2, watched in the
// second at at. markers are the second part's.
func askSplitPlan(t testing.TB, at time.Duration, markers ...models.MarkerSegment) AskPlan {
	t.Helper()
	part := func(n int) catalog.DialogueFile {
		return catalog.DialogueFile{File: &models.MediaFile{
			ID: n, MediaFolderID: 1, Duration: 7200, PresentationGroupKey: "movie", PresentationPartIndex: n, PresentationPartTotal: 2,
		}}
	}
	first, second := part(1), part(2)
	second.File.MarkerSegments = markers
	plan, err := BuildAskPlan(AskInput{
		Playing: second, Files: []catalog.DialogueFile{first, second},
		Languages: map[int][]string{1: {"en"}, 2: {"en"}}, At: at, MovieID: "movie",
	})
	if err != nil {
		t.Fatalf("BuildAskPlan: %v", err)
	}
	return plan
}

func askCue(start, end time.Duration, text string) dialogue.Cue {
	return dialogue.Cue{Start: start, End: end, Text: text}
}

func TestAskLabels(t *testing.T) {
	// Each line of the playing part from cue 100 on is 100 characters as
	// offered: "[PART2#400] ", 87 of text and the newline. The tail that fits in
	// 20,000 characters is then its last 200 cues.
	const cueCount, tailFrom = 600, 400
	playing := make([]dialogue.Cue, cueCount)
	for i := range playing {
		start := time.Duration(i*5) * time.Second
		playing[i] = askCue(start, start+4*time.Second, fmt.Sprintf("Line %04d %s", i, strings.Repeat("x", 77)))
	}
	earlier := []dialogue.Cue{askCue(0, 2*time.Second, "The ledger is in the boathouse.")}
	plan := askSplitPlan(t, cueCount*5*time.Second)

	answer, err := AskAnswerPrompt(plan, map[int][]dialogue.Cue{1: earlier, 2: playing},
		[]AskPick{{FileID: 1, Cues: []int{0}}}, "Where is the ledger?")
	if err != nil {
		t.Fatalf("AskAnswerPrompt: %v", err)
	}
	got, err := answer.ParseAsk(`{"claims":[{"text":"It is there.","refs":["PART1#0","PART2#599"]}]}`)
	if err != nil {
		t.Fatalf("ParseAsk: %v", err)
	}
	want := []AskCitation{
		{N: 1, FileID: 1, ContentID: "movie", Part: 1, Text: earlier[0].Text},
		{N: 2, FileID: 2, ContentID: "movie", Part: 2, Start: playing[599].Start, Text: playing[599].Text},
	}
	if !slices.Equal(got.Sources, want) {
		t.Errorf("the two parts of a split movie are not cited as PART1 and PART2")
		t.Logf("sources %+v, want %+v", got.Sources, want)
	}

	route, err := AskRoutePrompt(plan, playing, nil, "Where is the ledger?")
	if err != nil {
		t.Fatalf("AskRoutePrompt: %v", err)
	}
	citable := func(ref string) bool {
		got, err := route.ParseRoute(fmt.Sprintf(`{"claims":[{"text":"It happened.","refs":[%q]}]}`, ref))
		if err != nil {
			t.Fatalf("ParseRoute: %v", err)
		}
		return got.Answer.Text != ""
	}
	if citable("PART1#0") {
		t.Errorf("Call 1 can cite a line of the earlier part")
	}
	for i := range playing {
		if ref := fmt.Sprintf("PART2#%d", i); citable(ref) != (i >= tailFrom) {
			t.Errorf("Call 1's citable lines are not exactly the recent tail")
			t.Logf("first wrong line: %s", ref)
			break
		}
	}
}

func TestAskPromptCutoff(t *testing.T) {
	const at = 14*time.Minute + 22*time.Second
	plan := askSplitPlan(t, at, models.MarkerSegment{Kind: models.MarkerSegmentPreview, StartSeconds: 600, EndSeconds: 660})
	playing := []dialogue.Cue{
		askCue(10*time.Minute+30*time.Second, 10*time.Minute+32*time.Second, "inside the preview"),
		askCue(13*time.Minute+50*time.Second, 13*time.Minute+55*time.Second, "well before the playhead"),
		askCue(14*time.Minute, 15*time.Minute, "across the playhead"),
		askCue(14*time.Minute+20*time.Second, at, "ends at the playhead"),
		askCue(at+time.Second, at+3*time.Second, "after the playhead"),
	}
	earlier := []dialogue.Cue{askCue(20*time.Minute, 21*time.Minute, "late in the earlier part")}

	answer, err := AskAnswerPrompt(plan, map[int][]dialogue.Cue{1: earlier, 2: playing},
		[]AskPick{{FileID: 1, Cues: []int{0}}, {FileID: 2, Cues: []int{0, 1, 2, 3, 4}}}, "What happened?")
	if err != nil {
		t.Fatalf("AskAnswerPrompt: %v", err)
	}
	route, err := AskRoutePrompt(plan, playing, nil, "What happened?")
	if err != nil {
		t.Fatalf("AskRoutePrompt: %v", err)
	}
	for call, user := range map[string]string{"the answer call": answer.User, "Call 1": route.User} {
		for _, i := range []int{1, 3} {
			if !strings.Contains(user, playing[i].Text) {
				t.Errorf("%s leaves out a line that ends by the playhead: %s", call, playing[i].Text)
			}
		}
		for _, i := range []int{0, 2, 4} {
			if strings.Contains(user, playing[i].Text) {
				t.Errorf("%s offers a line it must not: %s", call, playing[i].Text)
			}
		}
	}
	if !strings.Contains(answer.User, earlier[0].Text) {
		t.Errorf("the answer call cuts an earlier file at the playhead")
	}
}
