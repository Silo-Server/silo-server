package markerbench

import (
	"os"
	"path/filepath"
	"testing"
)

func TestJudge(t *testing.T) {
	seconds := func(v float64) *float64 { return &v }
	truth := &Range{100, 160}
	tests := []struct {
		name    string
		kind    string
		marker  *Marker
		label   Label
		want    Verdict
		harmful bool
	}{
		{"missed", KindIntro, nil, Label{Truth: truth}, Verdict{}, false},
		{"2 s off is precise", KindIntro, &Marker{Start: 98, End: 162}, Label{Truth: truth}, Verdict{Found: true, Precise: true, Loose: true}, false},
		{"an intro needs both edges", KindIntro, &Marker{Start: 100, End: 162.001}, Label{Truth: truth}, Verdict{Found: true, Loose: true}, false},
		{"5 s outside is not harmful", KindIntro, &Marker{Start: 95, End: 165}, Label{Truth: truth}, Verdict{Found: true, Loose: true}, false},
		{"starts early and ends late", KindIntro, &Marker{Start: 94.9, End: 165.1}, Label{Truth: truth}, Verdict{Found: true, Early: true, Over: true}, true},
		{"touching the truth is no overlap", KindIntro, &Marker{Start: 60, End: 100}, Label{Truth: truth}, Verdict{Found: true, Wrong: true}, true},
		{"late and short skips no story", KindIntro, &Marker{Start: 130, End: 140}, Label{Truth: truth}, Verdict{Found: true, Short: true}, false},
		{"5 s short is not short", KindCredits, &Marker{Start: 100, End: 155}, Label{Truth: truth}, Verdict{Found: true, Precise: true, Loose: true}, false},
		{"false intro", KindIntro, &Marker{Start: 0, End: 30}, Label{}, Verdict{NoIntro: true, Found: true, False: true}, true},

		{"credits are precise by their start", KindCredits, &Marker{Start: 102, End: 300}, Label{Truth: truth}, Verdict{Found: true, Precise: true, Loose: true}, false},
		{"credits right after a short truth are wrong, not precise", KindCredits, &Marker{Start: 102, End: 140}, Label{Truth: &Range{100, 102}}, Verdict{Found: true, Wrong: true}, true},
		{"credits over a following scene", KindCredits, &Marker{Start: 102, End: 165.1}, Label{Truth: truth, Bounded: true}, Verdict{Found: true, Precise: true, Loose: true, Over: true}, true},
		{"early over story", KindCredits, &Marker{Start: 80, End: 160}, Label{Truth: truth, VisibleStart: seconds(90)}, Verdict{Found: true, Early: true}, true},
		{"early over visible credits", KindCredits, &Marker{Start: 90, End: 160}, Label{Truth: truth, VisibleStart: seconds(90)}, Verdict{Found: true}, false},
		{"early and unchecked", KindMovieCredits, &Marker{Start: 90, End: 160}, Label{Truth: truth}, Verdict{Found: true, Early: true, EarlyAssumed: true}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := judge(tt.kind, tt.marker, tt.label)
			if got != tt.want || got.Harmful() != tt.harmful {
				t.Fatalf("judge = %+v (harmful %v), want %+v (harmful %v)", got, got.Harmful(), tt.want, tt.harmful)
			}
		})
	}
}

// Labels decide which files count: a dropped file leaves the denominator, and
// a fixed intro without times moves the file among those without an intro.
func TestLabelsSetTheDenominator(t *testing.T) {
	row := func(file int, set string, truth *Range) Row {
		return Row{File: file, Kind: KindIntro, Series: "r", Set: set, Truth: truth}
	}
	run := &Run{Markers: map[rowKey]Marker{}, Rows: []Row{
		row(1, "main", &Range{10, 40}), row(2, "main", &Range{10, 40}), row(3, "main", &Range{10, 40}),
		row(4, "main", nil), row(5, setNoIntro, nil), row(6, setNoIntro, nil),
	}}
	path := filepath.Join(t.TempDir(), "labels.csv")
	if err := os.WriteFile(path, []byte("file,kind,start,end,bounded,visible_start,status,reason\n"+
		"1,intro,12,42,,,fix,\n2,intro,,,,,fix,no intro\n3,intro,,,,,drop,\n6,intro,,,,,drop,\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	labels, err := ReadLabels(path, run)
	if err != nil {
		t.Fatal(err)
	}
	cases, unlabeled := Cases(run, labels)
	var withIntro, without []int
	for _, c := range cases {
		if c.NoIntro {
			without = append(without, c.Row.File)
		} else {
			withIntro = append(withIntro, c.Row.File)
		}
	}
	if len(withIntro) != 1 || withIntro[0] != 1 || *cases[0].Label.Truth != (Range{12, 42}) {
		t.Fatalf("files with an intro = %v, want file 1 with its corrected times", withIntro)
	}
	if len(without) != 2 || without[0] != 2 || without[1] != 5 || unlabeled != 1 {
		t.Fatalf("files without an intro = %v (%d unlabeled), want 2 and 5 (1)", without, unlabeled)
	}
}

// Ten files that improve together in one of ten series are one piece of
// evidence. Resampling files instead of series would put the whole range above
// zero and call the change certain.
func TestCompareResamplesWholeSeries(t *testing.T) {
	build := func(improved bool) []Case {
		var cases []Case
		for i := range 100 {
			row := &Row{File: i, Kind: KindIntro, Series: string(rune('a' + i/10))}
			cases = append(cases, Case{Row: row, Label: Label{Truth: &Range{10, 40}}, Verdict: Verdict{Found: improved && i < 10}})
		}
		return cases
	}
	run := &Run{Info: Info{Mode: ModeHidden, Input: "same"}}
	_, sections, err := Compare(run, run, build(false), build(true))
	if err != nil {
		t.Fatal(err)
	}
	found := sections[0][0]
	if found.Name != "found" || found.Change != 0.1 || found.Gained != 10 || found.Lost != 0 {
		t.Fatalf("found = %+v, want 10 files gained", found)
	}
	if found.Low != 0 || found.High < 0.2 {
		t.Fatalf("95%% range %.3f to %.3f, want one that starts at 0 and reaches 0.2", found.Low, found.High)
	}
}
