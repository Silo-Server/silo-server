package companion

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

const (
	// askPlanSeed fixes TestAskPlanBoundary's input. Case n of a kind is drawn
	// from the seed and n alone, so a failing case can be built again by itself.
	askPlanSeed = 41
	// askPlanCases is the number of generated series, and of generated movies.
	// The rarest broken rule, a part of another edition becoming a source, needs
	// a split movie with such a part, a few cases in every hundred.
	askPlanCases = 1000
)

// askFile is one generated file and what the test knows about it.
type askFile struct {
	file *models.MediaFile
	// linked is the episode DialogueFiles lists the file under, "" for a movie.
	linked string
	serves []string
	text   bool // it has a track in the plan's language
	barred bool // another library, a rejected probe, missing, or above the quality ceiling
	marked bool // it has a recap marker from second 1 to second 61
}

type askCase struct {
	in       PlanInput // the playing file, its access and what DialogueFiles lists
	earlier  []catalog.RecapEpisode
	rows     map[string]catalog.RecapEpisode
	files    []*askFile
	own      *askFile // the playing file
	language string
}

func (c *askCase) input() AskInput {
	in := AskInput{
		Playing: c.in.Playing, Earlier: slices.Clone(c.earlier), Access: c.in.Access,
		Serves: map[int][]string{}, Languages: map[int][]string{}, At: 14 * time.Minute,
	}
	for _, f := range c.files {
		in.Files = append(in.Files, catalog.DialogueFile{File: f.file, EpisodeID: f.linked})
		if len(f.serves) > 0 {
			in.Serves[f.file.ID] = f.serves
		}
		in.Languages[f.file.ID] = c.in.Languages[f.file.ID]
	}
	if c.in.Playing.EpisodeID == "" {
		in.MovieID = "movie"
	}
	return in
}

func newAskCase(r *rand.Rand) *askCase {
	return &askCase{
		in: PlanInput{
			Access:    catalog.AccessFilter{AllowedLibraryIDs: []int{1, 2}, MaxPlaybackQuality: "1080p"},
			Languages: map[int][]string{},
		},
		rows:     map[string]catalog.RecapEpisode{},
		language: []string{"en", "fr"}[r.IntN(2)],
	}
}

// add stores a file of the playing library, with text in the plan's language,
// that the viewer may play.
func (c *askCase) add(r *rand.Rand, linked string) *askFile {
	f := &askFile{
		file:   &models.MediaFile{ID: 100 + len(c.files), MediaFolderID: 1, Resolution: "1080p", Duration: 3000},
		linked: linked, text: true,
	}
	if linked != "" {
		f.serves = []string{linked}
	}
	if r.IntN(3) == 0 {
		f.marked = true
		f.file.MarkerSegments = []models.MarkerSegment{{Kind: models.MarkerSegmentRecap, StartSeconds: 1, EndSeconds: 61}}
	}
	c.files = append(c.files, f)
	c.in.Languages[f.file.ID] = []string{c.language}
	return f
}

// spoil may bar the file from the viewer, and may take its text away or spell
// its language another way.
func (c *askCase) spoil(r *rand.Rand, f *askFile) {
	if way := r.IntN(12); way < 4 {
		c.bar(f, way)
	}
	spelled := spellings[c.language][r.IntN(len(spellings[c.language]))]
	switch r.IntN(8) {
	case 0:
		f.text, c.in.Languages[f.file.ID] = false, []string{"de"}
	case 1:
		f.text, c.in.Languages[f.file.ID] = false, nil
	case 2:
		c.in.Languages[f.file.ID] = []string{"de", spelled}
	default:
		c.in.Languages[f.file.ID] = []string{spelled}
	}
}

func (c *askCase) bar(f *askFile, way int) {
	now := time.Now()
	switch way {
	case 0:
		f.file.MediaFolderID = 2
	case 1:
		f.file.ProbeFailedAt = &now
	case 2:
		f.file.MissingSince = &now
	default:
		f.file.Resolution = "2160p"
	}
	f.barred = true
}

// newAskSeries builds up to four seasons, with specials and unlisted rows, a
// playing episode anywhere in them, and up to two more files for every row,
// some of which also hold the rows after it. The playing file sometimes holds
// the episode before or after its own.
func newAskSeries(r *rand.Rand) *askCase {
	c := newAskCase(r)
	var rows []catalog.RecapEpisode
	add := func(season, number int) {
		e := catalog.RecapEpisode{
			ContentID: fmt.Sprintf("s%de%d", season, number), Season: season, Number: number,
			Unlisted: r.IntN(8) == 0, Synopsis: "What happened in the episode.",
		}
		rows, c.rows[e.ContentID] = append(rows, e), e
	}
	for number := range r.IntN(3) {
		add(0, number+1)
	}
	for season := range 1 + r.IntN(4) {
		for number := range 1 + r.IntN(4) {
			add(season+1, number+1)
		}
	}
	at := r.IntN(len(rows))
	playing := rows[at]
	c.earlier = rows[:at]

	c.own = c.add(r, playing.ContentID)
	switch {
	case at > 0 && r.IntN(3) == 0:
		c.own.linked = rows[at-1].ContentID
		c.own.serves = []string{rows[at-1].ContentID, playing.ContentID}
	case at+1 < len(rows) && r.IntN(4) == 0:
		c.own.serves = append(c.own.serves, rows[at+1].ContentID)
	}
	c.in.Playing = catalog.DialogueFile{File: c.own.file, EpisodeID: playing.ContentID, Season: playing.Season, Episode: playing.Number}

	for i, e := range rows {
		for range r.IntN(3) {
			f := c.add(r, e.ContentID)
			for next := i + 1; next < len(rows) && next <= i+2 && r.IntN(4) == 0; next++ {
				f.serves = append(f.serves, rows[next].ContentID)
			}
			c.spoil(r, f)
		}
	}
	return c
}

// newAskMovie builds a movie that is often split, with other files of its own
// and of other presentation groups, editions and parts.
func newAskMovie(r *rand.Rand) *askCase {
	c := newAskCase(r)
	edition := func() string { return []string{"", "dc"}[r.IntN(2)] }
	c.own = c.add(r, "")
	if r.IntN(4) != 0 {
		c.own.file.PresentationGroupKey = "movie"
	}
	c.own.file.EditionKey, c.own.file.PresentationPartIndex = edition(), r.IntN(4)
	c.own.file.PresentationPartTotal = 3
	c.in.Playing = catalog.DialogueFile{File: c.own.file}
	for range r.IntN(9) {
		f := c.add(r, "")
		f.file.PresentationGroupKey = []string{"movie", "movie", "movie", "movie", "movie", "movie", "other", ""}[r.IntN(8)]
		f.file.EditionKey, f.file.PresentationPartIndex = edition(), r.IntN(4)
		f.file.PresentationPartTotal = 3
		c.spoil(r, f)
	}
	return c
}

// better reports whether a is the file to read rather than b: one with text,
// then one of the playing file's edition, then the lowest ID.
func (c *askCase) better(a, b *askFile) bool {
	edition := c.own.file.EditionKey
	same := func(f *askFile) int {
		if edition != "" && f.file.EditionKey == edition {
			return 0
		}
		return 1
	}
	missing := func(f *askFile) int {
		if f.text {
			return 0
		}
		return 1
	}
	return cmp.Or(cmp.Compare(missing(a), missing(b)), cmp.Compare(same(a), same(b)), cmp.Compare(a.file.ID, b.file.ID)) < 0
}

func describeAskSource(s askSource) string {
	fileID := 0
	if s.file != nil {
		fileID = s.file.ID
	}
	return fmt.Sprintf("%s %q S%d E%d part %d file %d covers %v", s.label, s.contentID, s.season, s.episode, s.part, fileID, s.covers)
}

// first is the position of the first episode the playing file holds.
func (c *askCase) first() position {
	first := position{season: c.in.Playing.Season, number: c.in.Playing.Episode}
	for _, id := range c.own.serves {
		if at := posOf(c.rows[id]); at.before(first) {
			first = at
		}
	}
	return first
}

// wantSeries works out, from the generated files alone, the earlier sources of
// a series plan and the number of earlier episodes the viewer may play.
func (c *askCase) wantSeries() (sources []string, total int) {
	first := c.first()
	var reached []catalog.RecapEpisode // in the order the series is shown in
	var ids []string
	for _, e := range c.earlier {
		if e.Season > 0 && !e.Unlisted && posOf(e).before(first) {
			reached, ids = append(reached, e), append(ids, e.ContentID)
		}
	}
	outside := func(id string) bool { return !slices.Contains(ids, id) }
	for _, e := range reached {
		var best *askFile
		playable := false
		for _, f := range c.files {
			if f.barred {
				continue
			}
			playable = playable || slices.Contains(f.serves, e.ContentID)
			if f.linked == e.ContentID && !slices.ContainsFunc(f.serves, outside) && (best == nil || c.better(f, best)) {
				best = f
			}
		}
		if playable {
			total++
		}
		if best != nil && best.text {
			sources = append(sources, describeAskSource(askSource{
				label: fmt.Sprintf("S%02dE%02d", e.Season, e.Number), contentID: e.ContentID,
				season: e.Season, episode: e.Number, file: best.file, covers: best.serves,
			}))
		}
	}
	return sources, total
}

// wantParts is wantSeries for a movie: its earlier parts.
func (c *askCase) wantParts() (sources []string, total int) {
	own := c.own.file
	if own.PresentationGroupKey == "" {
		return nil, 0
	}
	for part := 1; part < own.PresentationPartIndex; part++ {
		var best *askFile
		for _, f := range c.files {
			if !f.barred && f.file.PresentationGroupKey == own.PresentationGroupKey && f.file.EditionKey == own.EditionKey &&
				f.file.PresentationPartIndex == part && (best == nil || c.better(f, best)) {
				best = f
			}
		}
		if best == nil {
			continue
		}
		total++
		if best.text {
			label := fmt.Sprintf("PART%d", part)
			sources = append(sources, describeAskSource(askSource{
				label: label, contentID: "movie", part: part, file: best.file, covers: []string{label},
			}))
		}
	}
	return sources, total
}

func (c *askCase) wantPlaying() string {
	p := c.in.Playing
	want := askSource{label: "FILM", contentID: "movie", file: p.File}
	switch {
	case p.EpisodeID != "":
		want = askSource{
			label: fmt.Sprintf("S%02dE%02d", p.Season, p.Episode), contentID: p.EpisodeID,
			season: p.Season, episode: p.Episode, file: p.File,
		}
	case p.File.PresentationGroupKey != "" && p.File.PresentationPartIndex > 0:
		want.label, want.part = fmt.Sprintf("PART%d", p.File.PresentationPartIndex), p.File.PresentationPartIndex
	}
	return describeAskSource(want)
}

// checkAskPlan reports every rule the plan breaks. A rule's words name no file
// or case, so one rule reads the same wherever it breaks.
func checkAskPlan(c *askCase, plan AskPlan, report func(string)) {
	movie := c.in.Playing.EpisodeID == ""
	if plan.language != c.language || plan.library != 1 || plan.at != 14*time.Minute {
		report("the plan has another language, library or playhead than the playing file's")
	}
	if got := describeAskSource(plan.playing); got != c.wantPlaying() {
		report("the playing source is not the playing file under its own label")
	}
	labels := map[string]bool{}
	for i, s := range append([]askSource{plan.playing}, plan.earlier...) {
		if labels[s.label] {
			report("two sources have the same label")
		}
		labels[s.label] = true
		f := c.files[s.file.ID-100]
		var cuts []Span
		if f.marked {
			cuts = []Span{{Start: time.Second, End: 61 * time.Second}}
		}
		if !slices.Equal(s.cuts, cuts) {
			report("a source does not carry its file's recap marker")
		}
		if i == 0 {
			continue // the playing file: the rules below are for earlier ones
		}
		if f.file.MediaFolderID != 1 {
			report("a source is in another library than the playing file's")
		} else if f.barred {
			report("a source is a file the viewer may not read")
		}
		if !f.text {
			report("a source has no text in the plan's language")
		}
		if movie {
			checkAskPart(c.own.file, f.file, report)
			continue
		}
		for _, id := range f.serves {
			switch e := c.rows[id]; {
			case !posOf(e).before(c.first()):
				report("a source serves the first episode the playing file holds or a later one")
			case e.Season == 0 || e.Unlisted:
				report("a source serves a special or an unlisted episode")
			}
		}
	}
	want, total := c.wantSeries()
	if movie {
		want, total = c.wantParts()
	}
	var got []string
	for _, s := range plan.earlier {
		got = append(got, describeAskSource(s))
	}
	if !slices.Equal(got, want) {
		report("the earlier sources are not the expected ones")
	}
	if plan.total != total {
		report("the plan counts another number of earlier episodes or parts")
	}
}

func checkAskPart(own, part *models.MediaFile, report func(string)) {
	if own.PresentationGroupKey == "" || part.PresentationGroupKey != own.PresentationGroupKey {
		report("a part source is of another presentation group than the playing file's")
	}
	if part.EditionKey != own.EditionKey {
		report("a part source is of another edition than the playing file's")
	}
	if part.PresentationPartIndex <= 0 || part.PresentationPartIndex >= own.PresentationPartIndex {
		report("a part source is not an earlier part")
	}
}

// TestAskPlanBoundary plans a question over generated series and split movies.
// Every earlier source must be an episode shown before the first one the
// playing file holds, or an earlier part of the playing file's cut, one the
// viewer may play in the playing file's library, with text to read and under a
// label of its own; and none the viewer may read is left out.
func TestAskPlanBoundary(t *testing.T) {
	broken := map[string]string{} // rule -> the first case that breaks it
	for _, kind := range []struct {
		name  string
		build func(*rand.Rand) *askCase
	}{{"series", newAskSeries}, {"movie", newAskMovie}} {
		for n := range askPlanCases {
			r := rand.New(rand.NewPCG(askPlanSeed, uint64(n)))
			c := kind.build(r)
			barred := r.IntN(16) == 0
			if barred {
				c.bar(c.own, 1+r.IntN(3))
			}
			var rules []string
			report := func(rule string) { rules = append(rules, rule) }
			plan, err := BuildAskPlan(c.input())
			switch {
			case barred:
				if !errors.Is(err, ErrNotEligible) {
					report("a barred playing file was planned")
				}
			case err != nil:
				t.Fatalf("seed %d, %s case %d: BuildAskPlan: %v", askPlanSeed, kind.name, n, err)
			default:
				checkAskPlan(c, plan, report)
			}
			for _, rule := range rules {
				if _, seen := broken[rule]; !seen {
					broken[rule] = fmt.Sprintf("first at seed %d, %s case %d", askPlanSeed, kind.name, n)
				}
			}
		}
	}
	for _, rule := range slices.Sorted(maps.Keys(broken)) {
		t.Error(rule)
		t.Log(broken[rule])
	}
}

// A file that spans more episodes than a lookup expands is listed without its
// last ones, so it can hold the playing episode while it seems to end before it.
func TestAskPlanLeavesOutALongEpisodeRange(t *testing.T) {
	const playing = 12
	playingFile := &models.MediaFile{ID: 1, MediaFolderID: 1}
	compilation := &models.MediaFile{ID: 2, MediaFolderID: 1, MultiEpisodeStart: 1, MultiEpisodeEnd: playing}
	single := &models.MediaFile{ID: 3, MediaFolderID: 1}
	in := AskInput{
		Playing: catalog.DialogueFile{File: playingFile, EpisodeID: "e12", Season: 1, Episode: playing},
		Files: []catalog.DialogueFile{
			{File: playingFile, EpisodeID: "e12"}, {File: compilation, EpisodeID: "e1"}, {File: single, EpisodeID: "e1"},
		},
		Serves:    map[int][]string{1: {"e12"}, 3: {"e1"}},
		Languages: map[int][]string{1: {"en"}, 2: {"en"}, 3: {"en"}},
		At:        time.Minute,
	}
	for n := 1; n < playing; n++ {
		id := fmt.Sprintf("e%d", n)
		in.Earlier = append(in.Earlier, catalog.RecapEpisode{ContentID: id, Season: 1, Number: n})
		in.Serves[2] = append(in.Serves[2], id) // e12 is past catalog.MaxEpisodeSpan
	}
	plan, err := BuildAskPlan(in)
	if err != nil {
		t.Fatal(err)
	}
	if got := plan.fileIDs(); !slices.Equal(got, []int{1, 3}) {
		t.Fatalf("files read = %v, want the playing file and the single-episode one", got)
	}
}

// The scanner keeps the part number of a lone file such as "Mockingjay - Part 2"
// and gives it no part total: it is a whole movie, not a part of one.
func TestAskPlanReadsALonePartNamedFileAsAMovie(t *testing.T) {
	playing := catalog.DialogueFile{File: &models.MediaFile{
		ID: 1, MediaFolderID: 1, PresentationGroupKey: "movie", PresentationPartIndex: 2,
	}}
	plan, err := BuildAskPlan(AskInput{
		Playing: playing, Files: []catalog.DialogueFile{playing},
		Languages: map[int][]string{1: {"en"}}, At: time.Minute, MovieID: "movie",
	})
	if err != nil {
		t.Fatal(err)
	}
	if plan.playing.label != "FILM" || plan.playing.part != 0 {
		t.Fatalf("playing source is %s, part %d, want FILM with no part", plan.playing.label, plan.playing.part)
	}
}
