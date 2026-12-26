package dialogue

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
)

// matchCues is the path a term takes: the cues are matched in their stored
// form against the query as Normalize leaves it. It returns the cues where the
// words of the query start a phrase.
func matchCues(t testing.TB, cues []Cue, query string) []int {
	t.Helper()
	marks, err := MatchTerms(cues, []string{Normalize(query)})
	if err != nil {
		t.Fatal(err)
	}
	var out []int
	for i, mark := range marks {
		if mark != 0 {
			out = append(out, i)
		}
	}
	return out
}

// matchWord is a word as the property test builds it: base is its form after
// normalization, spelled out here and not computed by the code under test; shown
// is how a subtitle or a typed query may spell it.
type matchWord struct {
	base  string
	shown []string
}

// The words nest on purpose ("eta" ends "beta", "zeta" and "theta"), so a
// match that ignores word edges is caught.
var matchWords = []matchWord{
	{"alpha", []string{"alpha", "Alpha", "ALPHA", "álpha"}},
	{"beta", []string{"beta", "Beta", "BETA"}},
	{"eta", []string{"eta", "Eta", "éta"}},
	{"zeta", []string{"zeta", "Zeta", "ZÉTA"}},
	{"theta", []string{"theta", "Théta", "THETA"}},
	{"delta", []string{"delta", "DELTA", "déltà"}},
	{"cafe", []string{"cafe", "café", "CAFÉ"}},
	{"naive", []string{"naive", "naïve", "NAÏVE"}},
	{"dont", []string{"dont", "don't", "Don’t", "DON'T", "donʼt"}},
	{"its", []string{"its", "it's", "It’s"}},
	{"mu", []string{"mu", "Mu"}},
	{"nu", []string{"nu", "NU"}},
	{"pi", []string{"pi", "Pi", "PI"}},
}

var (
	leadingPunctuation  = []string{"", "", "", "\"", "(", "¿", "♪ "}
	trailingPunctuation = []string{"", "", "", ",", ".", "!", "?", "...", ";", ":", ")", "\""}
	querySeparators     = []string{" ", " ", "  ", ", ", " - "}
	gapChoices          = []time.Duration{0, 500 * time.Millisecond, 1900 * time.Millisecond, 2 * time.Second, 2100 * time.Millisecond, 30 * time.Second}
)

type flatWord struct {
	cue  int
	base string
}

// matchCase is one generated transcript with the words its cues hold.
type matchCase struct {
	cues []Cue
	// gaps[i] is the silence between cue i and cue i+1.
	gaps []time.Duration
	flat []flatWord
}

func newMatchCase(rng *rand.Rand) matchCase {
	var mc matchCase
	n := 1 + rng.IntN(40)
	at := time.Second
	for i := range n {
		var shownWords []string
		for range 1 + rng.IntN(6) {
			w := matchWords[rng.IntN(len(matchWords))]
			shown := w.shown[rng.IntN(len(w.shown))]
			shownWords = append(shownWords,
				leadingPunctuation[rng.IntN(len(leadingPunctuation))]+shown+trailingPunctuation[rng.IntN(len(trailingPunctuation))])
			mc.flat = append(mc.flat, flatWord{cue: i, base: w.base})
		}
		mc.cues = append(mc.cues, Cue{Start: at, End: at + time.Second, Text: strings.Join(shownWords, " ")})
		gap := gapChoices[rng.IntN(len(gapChoices))]
		mc.gaps = append(mc.gaps, gap)
		at += time.Second + gap
	}
	return mc
}

// want is the set of cues where the words of query start a phrase, by the
// rule alone: the words follow one another, and every silence the phrase
// crosses is at most 2 seconds.
func (mc matchCase) want(query []string) []int {
	var out []int
	for p := 0; p+len(query) <= len(mc.flat); p++ {
		ok := true
		for i, base := range query {
			if mc.flat[p+i].base != base {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		first, last := mc.flat[p].cue, mc.flat[p+len(query)-1].cue
		for j := first; j < last; j++ {
			if mc.gaps[j] > 2*time.Second {
				ok = false
				break
			}
		}
		if ok && !slices.Contains(out, first) {
			out = append(out, first)
		}
	}
	slices.Sort(out)
	return out
}

// checkRunsOfWordsAreFound searches random runs of words in random cue lists
// and compares the match with the cue the run starts in.
func checkRunsOfWordsAreFound(t *testing.T) {
	for seed := uint64(1); seed <= 8; seed++ {
		rng := rand.New(rand.NewPCG(seed, seed))
		for c := range 500 {
			mc := newMatchCase(rng)
			// A run of 1 to 6 consecutive words, possibly across cues.
			k := 1 + rng.IntN(6)
			start := rng.IntN(len(mc.flat))
			k = min(k, len(mc.flat)-start)
			var bases, shown []string
			for _, fw := range mc.flat[start : start+k] {
				bases = append(bases, fw.base)
				w := matchWords[slices.IndexFunc(matchWords, func(w matchWord) bool { return w.base == fw.base })]
				shown = append(shown, w.shown[rng.IntN(len(w.shown))])
			}
			var query strings.Builder
			for i, s := range shown {
				if i > 0 {
					query.WriteString(querySeparators[rng.IntN(len(querySeparators))])
				}
				query.WriteString(s)
			}
			got := matchCues(t, mc.cues, query.String())
			if want := mc.want(bases); !slices.Equal(got, want) {
				t.Fatalf("seed %d case %d: matching %q = %v, want %v\ncues: %v\ngaps: %v", seed, c, query.String(), got, want, mc.cues, mc.gaps)
			}
		}
	}
}

// TestMatchFindsRunsOfWords pins the matching rules on the stored form: any
// run of words in the cues is found at the cue where it starts, and never
// across a silence over 2 seconds.
func TestMatchFindsRunsOfWords(t *testing.T) {
	t.Run("any run of words is found at the cue where it starts", checkRunsOfWordsAreFound)

	t.Run("a phrase never crosses a silence over 2 seconds", func(t *testing.T) {
		for _, tc := range []struct {
			gap  time.Duration
			want []int
		}{
			{0, []int{0}}, {1900 * time.Millisecond, []int{0}}, {2 * time.Second, []int{0}},
			{2100 * time.Millisecond, nil}, {14 * time.Minute, nil},
		} {
			cues := []Cue{
				{Start: time.Second, End: 2 * time.Second, Text: "get"},
				{Start: 2*time.Second + tc.gap, End: 3*time.Second + tc.gap, Text: "out"},
			}
			if got := matchCues(t, cues, "get out"); !slices.Equal(got, tc.want) {
				t.Errorf("gap %v: matches = %v, want %v", tc.gap, got, tc.want)
			}
		}
	})

	t.Run("Han, Hiragana and Katakana match without word edges", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			cues  []string
			query string
			want  []int
		}{
			{"Han inside a word", []string{"我们是大家的朋友"}, "大家", []int{0}},
			{"Han in the wrong order", []string{"我们是大家的朋友"}, "家大", nil},
			{"Han across two cues", []string{"我们是大", "家的朋友"}, "大家", []int{0}},
			{"Hiragana inside a word", []string{"こんにちは、せかい"}, "にちは", []int{0}},
			{"Hiragana across a space", []string{"こんにちは、せかい"}, "は せ", []int{0}},
			{"Katakana with the long vowel mark", []string{"コンピューターを買う"}, "ピュー", []int{0}},
			{"a voiced kana is not its plain kana", []string{"カメラ"}, "ガメ", nil},
			{"Han inside Latin text", []string{"abc大家def"}, "大家", []int{0}},
		} {
			cues := make([]Cue, len(tc.cues))
			for i, text := range tc.cues {
				cues[i] = Cue{Start: time.Duration(i) * 2 * time.Second, End: time.Duration(i)*2*time.Second + 2*time.Second, Text: text}
			}
			if got := matchCues(t, cues, tc.query); !slices.Equal(got, tc.want) {
				t.Errorf("%s: matching %q = %v, want %v", tc.name, tc.query, got, tc.want)
			}
		}
	})

	t.Run("Latin words match at word edges only", func(t *testing.T) {
		cues := []Cue{{Start: 0, End: time.Second, Text: "Hello there"}}
		for query, want := range map[string][]int{"hello": {0}, "ell": nil, "o th": nil, "HELLO THERE": {0}, "there": {0}, "hel": nil} {
			if got := matchCues(t, cues, query); !slices.Equal(got, want) {
				t.Errorf("matching %q = %v, want %v", query, got, want)
			}
		}
	})

	t.Run("the run rule reads the stored milliseconds over every cue", checkRunRule)
}

// checkRunRule runs the named cases of the run rule and of the Han, Hiragana
// and Katakana match through the stored form. Every cue counts toward a run,
// including one that normalizes to nothing; gaps are measured on whole
// milliseconds, from a cue's start to the previous cue's end in start order.
func checkRunRule(t *testing.T) {
	cue := func(start, end time.Duration, text string) Cue { return Cue{Start: start, End: end, Text: text} }
	kanaCues := []Cue{
		cue(ms(1000), ms(2000), "えお か き く"),
		cue(ms(2500), ms(3000), "けこ"),
	}
	getBridgeOut := []Cue{
		cue(ms(1000), ms(2000), "Get"),
		cue(ms(3500), ms(4000), "..."),
		cue(ms(5000), ms(6000), "out!"),
		cue(ms(20_000), ms(21_000), "Bye"),
	}
	for _, tc := range []struct {
		name  string
		cues  []Cue
		query string
		want  []int
	}{
		{"a cue with nothing but punctuation bridges a run", getBridgeOut, "get out", []int{0}},
		{"a phrase does not cross the break between runs", getBridgeOut, "out bye", nil},
		{"a gap of 2000 ms joins", []Cue{cue(ms(1000), ms(2000), "get"), cue(ms(4000), ms(5000), "out")}, "get out", []int{0}},
		{"a gap of 2001 ms breaks", []Cue{cue(ms(1000), ms(2000), "get"), cue(ms(4001), ms(5000), "out")}, "get out", nil},
		{
			"a gap of 2 s and 1 ns joins, because times are cut to milliseconds first",
			[]Cue{cue(ms(1000), ms(2000), "get"), cue(ms(4000)+1, ms(5000), "out")}, "get out", []int{0},
		},
		{"cues with equal start times join", []Cue{cue(ms(1000), ms(2000), "get"), cue(ms(1000), ms(2000), "out")}, "get out", []int{0}},
		{"overlapping cues join", []Cue{cue(ms(1000), ms(5000), "get"), cue(ms(2000), ms(3000), "out")}, "get out", []int{0}},
		{
			"the gap is measured from the previous cue's end, not the latest end",
			[]Cue{cue(ms(1000), ms(9000), "alpha"), cue(ms(2000), ms(3000), "beta"), cue(ms(6000), ms(7000), "gamma")},
			"beta gamma", nil,
		},
		{"a negative duration keeps the cue in its run", []Cue{cue(ms(1000), ms(500), "get"), cue(ms(1200), ms(2000), "out")}, "get out", []int{0}},
		{
			"kana span two cues",
			[]Cue{cue(ms(1000), ms(2000), "こんに"), cue(ms(2500), ms(3000), "ちは")}, "にち", []int{0},
		},
		{
			"kana do not span a run break",
			[]Cue{cue(ms(1000), ms(2000), "こんに"), cue(ms(9000), ms(10_000), "ちは")}, "にち", nil,
		},
		// The cue map holds offsets in the text with its spaces, and a kana
		// query is found in the text without them.
		{"kana are found after spaces the scan strips", kanaCues, "かき", []int{0}},
		{"kana starting in the last cue", kanaCues, "けこ", []int{1}},
		{"kana across two cues start in the first", kanaCues, "くけ", []int{0}},
	} {
		if got := matchCues(t, tc.cues, tc.query); !slices.Equal(got, tc.want) {
			t.Errorf("%s: matching %q = %v, want %v", tc.name, tc.query, got, tc.want)
		}
	}

	t.Run("an empty query matches nothing", func(t *testing.T) {
		if got := matchCues(t, []Cue{cue(ms(1000), ms(2000), "get out")}, ""); got != nil {
			t.Fatalf("matches = %v, want none", got)
		}
	})
}
