package companion

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// The window sizes, written out here so a changed constant in plan.go cannot
// move the expectation with it.
const (
	wantPreviouslyEpisodes = 6
	wantLastSeasonEpisodes = 3
)

// hazards says what a family of generated series adds to a plain one, so a
// removed control fails the family that exercises it and no other.
type hazards struct {
	kind       Kind
	specials   bool // season 0 rows with files, and a recap season made only of them
	unlisted   bool // unlisted rows with files
	gaps       bool // episode numbers that are missing
	renumbered bool // seasons and episodes numbered from other starts
	absolute   bool // one long season
	spans      bool // multi-episode files, and a playing file that holds an earlier episode
	access     bool // rejected, missing, other-library, denied and over-ceiling files
	languages  bool // other languages, other spellings, no text, blank synopses
	versions   bool // two files for every episode, with editions
	movie      bool // the playing file is a movie
}

type fileSpec struct {
	file    *models.MediaFile
	episode string
	season  int
	number  int
	langs   []string
	serves  []string
	hasText bool // langs hold a spelling of the world's language
	barred  bool // access, probe, missing, library or the catalog bars it
}

type world struct {
	kind         Kind
	in           PlanInput
	specs        []*fileSpec
	rows         map[string]catalog.RecapEpisode
	language     string
	boundary     position
	window       []string
	premiere     bool
	movie        bool
	prevSeasonID string
	playing      *fileSpec
}

var spellings = map[string][]string{
	"en": {"en", "en-GB", "en-US", "eng"},
	"fr": {"fr", "fr-CA", "fr-FR"},
}

func (w world) spec(fileID int) *fileSpec {
	for _, s := range w.specs {
		if s.file.ID == fileID {
			return s
		}
	}
	return nil
}

// usable reports whether the spec may be a source of the world's window.
func (w world) usable(s *fileSpec) bool {
	return !s.barred && len(s.serves) > 0 &&
		!slices.ContainsFunc(s.serves, func(id string) bool { return !slices.Contains(w.window, id) })
}

// wantFile is the file an episode must read: among its usable files one with
// text in the recap language, then one of the playing file's edition, then the
// lowest ID.
func (w world) wantFile(episode string) *fileSpec {
	var pool []*fileSpec
	for _, s := range w.specs {
		if s.episode == episode && w.usable(s) {
			pool = append(pool, s)
		}
	}
	narrow := func(keep func(*fileSpec) bool) {
		kept := slices.DeleteFunc(slices.Clone(pool), func(s *fileSpec) bool { return !keep(s) })
		if len(kept) > 0 {
			pool = kept
		}
	}
	narrow(func(s *fileSpec) bool { return s.hasText })
	if edition := w.playing.file.EditionKey; edition != "" {
		narrow(func(s *fileSpec) bool { return s.file.EditionKey == edition })
	}
	if len(pool) == 0 {
		return nil
	}
	return slices.MinFunc(pool, func(a, b *fileSpec) int { return cmp.Compare(a.file.ID, b.file.ID) })
}

// expected lists the episodes that must be sources: those of the window with a
// usable file that has text, or has a synopsis to stand in for it.
func (w world) expected() []string {
	var out []string
	for _, id := range w.window {
		s := w.wantFile(id)
		if s == nil || (!s.hasText && strings.TrimSpace(w.rows[id].Synopsis) == "") {
			continue
		}
		out = append(out, id)
	}
	return out
}

// worldBuilder builds one world a stage at a time; each stage reads what the
// ones before it made.
type worldBuilder struct {
	r *rand.Rand
	h hazards
	w world

	nextID      int
	seasons     []int
	bySeason    [][]catalog.RecapEpisode
	si, p       int // the playing season and the playing episode's place in it
	rs, prev    []catalog.RecapEpisode
	cur         []catalog.RecapEpisode // rs and the rows the playing season also holds
	pe          catalog.RecapEpisode
	extras      map[string]catalog.RecapEpisode
	playing     *fileSpec
	boundaryRow catalog.RecapEpisode
}

// newWorld builds one series, a playing file in it, and the truth about what a
// recap of it may read.
func newWorld(r *rand.Rand, h hazards) world {
	b := &worldBuilder{r: r, h: h, nextID: 100, extras: map[string]catalog.RecapEpisode{}}
	b.w = world{kind: h.kind, language: "en", rows: map[string]catalog.RecapEpisode{}}
	if h.languages && r.IntN(2) == 0 {
		b.w.language = "fr"
	}
	if h.access {
		b.w.in.Access = catalog.AccessFilter{AllowedLibraryIDs: []int{1, 2}, DisabledLibraryIDs: []int{3}, MaxPlaybackQuality: "1080p"}
	}
	if h.movie {
		b.movie()
		return b.w
	}
	b.series()
	b.choosePlaying()
	b.specialsAndUnlisted()
	b.files()
	b.versions()
	b.spans()
	b.access()
	b.languages()
	b.assemble()
	b.window()
	return b.w
}

func (b *worldBuilder) add(episode string, season, number int) *fileSpec {
	b.nextID++
	s := &fileSpec{
		file:    &models.MediaFile{ID: b.nextID, MediaFolderID: 1, Resolution: "1080p", Duration: 3000},
		episode: episode, season: season, number: number,
		langs: []string{b.w.language}, serves: []string{episode}, hasText: true,
	}
	b.w.specs = append(b.w.specs, s)
	return s
}

func (b *worldBuilder) movie() {
	w := &b.w
	w.movie = true
	w.playing = b.add("", 0, 0)
	w.in.Kind = b.h.kind
	w.in.Playing = catalog.DialogueFile{File: w.playing.file}
	w.in.Files = []catalog.DialogueFile{w.in.Playing}
	w.in.Languages = map[int][]string{w.playing.file.ID: w.playing.langs}
	w.in.Serves = map[int][]string{}
}

// series makes three seasons of regular rows, or one long one.
func (b *worldBuilder) series() {
	r, h := b.r, b.h
	absolute := h.absolute && r.IntN(3) == 0
	seasons, perSeason := []int{1, 2, 3}, 5+r.IntN(8)
	if h.renumbered {
		seasons = []int{3, 5, 6}
	}
	if absolute {
		seasons, perSeason = []int{1}, 30+r.IntN(30)
	}
	b.seasons = seasons
	b.bySeason = make([][]catalog.RecapEpisode, len(seasons))
	for i, s := range seasons {
		start := 1
		if h.renumbered {
			start = r.IntN(4)
		}
		for k := range perSeason {
			if h.gaps && k >= 2 && r.IntN(4) == 0 {
				continue
			}
			synopsis := "What happened in the episode."
			if h.languages && r.IntN(3) == 0 {
				synopsis = []string{"", "   ", strings.Repeat("long ", 200)}[r.IntN(3)]
			}
			e := catalog.RecapEpisode{
				ContentID: fmt.Sprintf("s%de%d", s, start+k), SeasonID: fmt.Sprintf("season-%d", s),
				Season: s, Number: start + k, Synopsis: synopsis,
			}
			b.bySeason[i] = append(b.bySeason[i], e)
			b.w.rows[e.ContentID] = e
		}
	}
}

// choosePlaying picks the playing episode, and the season rows the catalog
// would hand the plan: the playing season and the one before it.
func (b *worldBuilder) choosePlaying() {
	r := b.r
	b.si = r.IntN(len(b.seasons))
	b.rs = b.bySeason[b.si]
	b.p = r.IntN(len(b.rs))
	if b.h.kind == KindLastSeason && r.IntN(10) < 7 {
		b.p = 0
	}
	b.pe = b.rs[b.p]
	b.cur = slices.Clone(b.rs)
	if b.si > 0 {
		b.prev = slices.Clone(b.bySeason[b.si-1])
	}
}

// specialsAndUnlisted adds the rows a recap must never read.
func (b *worldBuilder) specialsAndUnlisted() {
	if b.h.specials {
		for n := 1; n <= 3; n++ {
			sp := catalog.RecapEpisode{ContentID: fmt.Sprintf("sp%d", n), SeasonID: "season-0", Season: 0, Number: n, Synopsis: "A special."}
			b.cur, b.prev = append(b.cur, sp), append(b.prev, sp)
			b.extras[sp.ContentID], b.w.rows[sp.ContentID] = sp, sp
		}
	}
	if b.h.unlisted {
		for _, list := range []*[]catalog.RecapEpisode{&b.cur, &b.prev} {
			for _, e := range slices.Clone(*list) {
				if e.Season > 0 && b.r.IntN(3) == 0 {
					u := e
					u.ContentID, u.Unlisted = "u-"+e.ContentID, true
					*list = append(*list, u)
					b.extras[u.ContentID], b.w.rows[u.ContentID] = u, u
				}
			}
		}
	}
}

// files gives every row a file, and the playing episode its own file as the
// one being played.
func (b *worldBuilder) files() {
	w := &b.w
	rows := slices.Concat(b.rs, b.prev)
	for _, id := range slices.Sorted(maps.Keys(b.extras)) {
		rows = append(rows, b.extras[id])
	}
	for _, e := range rows {
		if w.firstSpecOf(e.ContentID) == nil {
			b.add(e.ContentID, e.Season, e.Number)
		}
	}
	w.playing = w.firstSpecOf(b.pe.ContentID)
	b.playing = w.playing
	if b.h.languages {
		b.playing.langs = []string{"en"}
		switch w.language {
		case "en":
			b.playing.langs = [][]string{{"en"}, {"en-GB"}, {"eng"}, {"fr", "en-US"}}[b.r.IntN(4)]
		case "fr":
			b.playing.langs = [][]string{{"fr"}, {"fr-CA"}}[b.r.IntN(2)]
		}
	}
}

// versions gives the playing episode another version, and with the hazard
// every episode one, each with an edition.
func (b *worldBuilder) versions() {
	for _, e := range slices.Concat(b.rs, b.prev) {
		if b.h.versions || e.ContentID == b.pe.ContentID {
			b.add(e.ContentID, e.Season, e.Number)
		}
	}
	if b.h.versions {
		for _, s := range b.w.specs {
			s.file.EditionKey = []string{"", "dc", "ext"}[b.r.IntN(3)]
		}
	}
}

// spans lets the playing file hold an earlier episode than its own, and other
// files serve a second episode.
func (b *worldBuilder) spans() {
	r := b.r
	b.boundaryRow = b.pe
	if !b.h.spans {
		return
	}
	switch {
	case b.p > 0 && r.IntN(3) == 0:
		b.boundaryRow = b.rs[b.p-1]
		b.playing.serves = []string{b.pe.ContentID, b.rs[b.p-1].ContentID}
	case b.p+1 < len(b.rs) && r.IntN(3) == 0:
		b.playing.serves = []string{b.pe.ContentID, b.rs[b.p+1].ContentID}
	}
	for _, list := range [][]catalog.RecapEpisode{b.rs, b.prev} {
		for k, e := range list {
			s := b.w.firstSpecOf(e.ContentID)
			if s == b.playing || r.IntN(4) != 0 {
				continue
			}
			partners := []string{b.pe.ContentID, "sp1", "ghost", list[min(k+1, len(list)-1)].ContentID}
			if k >= 7 {
				partners = append(partners, list[k-7].ContentID)
			}
			s.serves = []string{e.ContentID, partners[r.IntN(len(partners))]}
		}
	}
}

// access bars some files for the viewer, each in one way.
func (b *worldBuilder) access() {
	if !b.h.access {
		return
	}
	now := time.Now()
	for _, s := range b.w.specs {
		if s == b.playing || b.r.IntN(4) != 0 {
			continue
		}
		switch b.r.IntN(6) {
		case 0:
			s.file.ProbeFailedAt = &now
		case 1:
			s.file.MissingSince = &now
		case 2:
			s.file.MediaFolderID = 2
		case 3:
			s.file.MediaFolderID = 3
		case 4:
			s.file.Resolution = "2160p"
		case 5:
			s.serves = nil
		}
		s.barred = true
	}
}

// languages gives the other files other languages and other spellings of the
// recap language, and some no text.
func (b *worldBuilder) languages() {
	if !b.h.languages {
		return
	}
	others := []string{"de", "ja", "es"}
	if b.w.language == "fr" {
		others = append(others, "en")
	}
	for _, s := range b.w.specs {
		if s == b.playing {
			continue
		}
		spelled := spellings[b.w.language][b.r.IntN(len(spellings[b.w.language]))]
		other := others[b.r.IntN(len(others))]
		switch b.r.IntN(10) {
		case 6, 7:
			s.langs, s.hasText = []string{other}, false
		case 8:
			s.langs, s.hasText = nil, false
		case 9:
			s.langs = []string{other, spelled}
		default:
			s.langs = []string{spelled}
		}
	}
}

// assemble writes what the catalog would hand the plan.
func (b *worldBuilder) assemble() {
	w := &b.w
	b.r.Shuffle(len(b.cur), func(i, j int) { b.cur[i], b.cur[j] = b.cur[j], b.cur[i] })
	b.r.Shuffle(len(b.prev), func(i, j int) { b.prev[i], b.prev[j] = b.prev[j], b.prev[i] })
	w.in.Kind = b.h.kind
	w.in.Seasons = catalog.RecapSeasons{Current: b.cur, Previous: b.prev}
	w.in.Serves = map[int][]string{}
	w.in.Languages = map[int][]string{}
	for _, s := range w.specs {
		w.in.Files = append(w.in.Files, catalog.DialogueFile{File: s.file, EpisodeID: s.episode, Season: s.season, Episode: s.number})
		if len(s.serves) > 0 {
			w.in.Serves[s.file.ID] = s.serves
		}
		if len(s.langs) > 0 {
			w.in.Languages[s.file.ID] = s.langs
		}
	}
	w.in.Playing = catalog.DialogueFile{File: b.playing.file, EpisodeID: b.pe.ContentID, Season: b.pe.Season, Episode: b.pe.Number}
	w.boundary = position{season: b.boundaryRow.Season, number: b.boundaryRow.Number}
}

// window writes the truth: which episodes the recap may read.
func (b *worldBuilder) window() {
	w := &b.w
	var same []catalog.RecapEpisode
	for _, e := range b.rs {
		if e.Number < b.boundaryRow.Number {
			same = append(same, e)
		}
	}
	w.premiere = len(same) == 0
	var window []catalog.RecapEpisode
	switch {
	case b.h.kind == KindPreviously:
		window = same[max(len(same)-wantPreviouslyEpisodes, 0):]
	case w.premiere && b.si > 0:
		window = b.bySeason[b.si-1][max(len(b.bySeason[b.si-1])-wantLastSeasonEpisodes, 0):]
		w.prevSeasonID = window[0].SeasonID
	}
	for _, e := range window {
		w.window = append(w.window, e.ContentID)
	}
}

func (w world) firstSpecOf(episode string) *fileSpec {
	for _, s := range w.specs {
		if s.episode == episode {
			return s
		}
	}
	return nil
}

// checkPlan reports every rule the plan breaks, each under its own message.
func checkPlan(w world, plan RecapPlan) []string {
	var bad []string
	report := func(format string, args ...any) { bad = append(bad, fmt.Sprintf(format, args...)) }
	if w.movie {
		if plan.Reason() != ReasonNotAnEpisode || len(plan.Sources()) != 0 {
			report("a movie's plan has reason %q and %d sources, want %q and none", plan.Reason(), len(plan.Sources()), ReasonNotAnEpisode)
		}
		return bad
	}
	if plan.Language() != w.language {
		report("the plan language is %q, want %q", plan.Language(), w.language)
	}
	limit := wantPreviouslyEpisodes
	if w.kind == KindLastSeason {
		limit = wantLastSeasonEpisodes
	}
	srcs := plan.Sources()
	if len(srcs) > limit {
		report("the plan has %d sources, want at most %d", len(srcs), limit)
	}
	seenEpisode, seenFile := map[string]bool{}, map[int]bool{}
	var last position
	var lines []string
	for i, s := range srcs {
		id := s.Episode.ContentID
		checkSource(w, s, report)
		if seenEpisode[id] || seenFile[s.File.ID] {
			report("episode %s or file %d is a source twice", id, s.File.ID)
		}
		seenEpisode[id], seenFile[s.File.ID] = true, true
		if at := posOf(w.rows[id]); i > 0 && !last.before(at) {
			report("source %s is out of order", id)
		}
		last = posOf(w.rows[id])
		lines = append(lines, fmt.Sprintf("%s:%d\n", id, s.File.ID))
	}
	for _, id := range w.expected() {
		if !seenEpisode[id] {
			report("episode %s has a usable file but the plan leaves it out", id)
		}
	}
	sum := sha256.Sum256([]byte(strings.Join(lines, "")))
	if got := plan.SourceKey(); got != hex.EncodeToString(sum[:]) {
		report("the source key is %s, want the hash of the ordered pairs", got)
	}
	checkReason(w, plan, report)
	if len(srcs) > 0 {
		checkRecapKey(w, plan, report)
	}
	return bad
}

// checkSource reports every rule one source breaks: its episode, its file and
// what it reads from the file.
func checkSource(w world, s Source, report func(string, ...any)) {
	id := s.Episode.ContentID
	row := w.rows[id]
	switch {
	case row.Season <= 0:
		report("source %s is a special", id)
	case row.Unlisted:
		report("source %s is an unlisted row", id)
	case !posOf(row).before(w.boundary):
		report("source %s is not strictly earlier than the first episode the playing file holds", id)
	case !slices.Contains(w.window, id):
		report("source %s is outside the window", id)
	}
	spec := w.spec(s.File.ID)
	if spec == nil || spec.episode != id {
		report("source file %d is not a file of episode %s", s.File.ID, id)
		return
	}
	file := spec.file
	switch {
	case !catalog.FileAllowedByAccess(file, w.in.Access):
		report("source file %d is above the viewer's access", file.ID)
	case file.ProbeRejected():
		report("source file %d was rejected by the probe", file.ID)
	case file.MissingSince != nil:
		report("source file %d is missing", file.ID)
	case file.MediaFolderID != w.playing.file.MediaFolderID:
		report("source file %d is in library %d, not the playing file's %d", file.ID, file.MediaFolderID, w.playing.file.MediaFolderID)
	case len(spec.serves) == 0:
		report("source file %d serves no episode the catalog knows", file.ID)
	case !w.usable(spec):
		report("source file %d serves an episode outside the window: %v", file.ID, spec.serves)
	}
	switch {
	case !s.SynopsisOnly && !spec.hasText:
		report("text source file %d has no text in %q", file.ID, w.language)
	case s.SynopsisOnly && spec.hasText:
		report("synopsis-only source %s reads file %d, which has text in %q", id, file.ID, w.language)
	case s.SynopsisOnly && strings.TrimSpace(s.Synopsis) == "":
		report("synopsis-only source %s has no synopsis", id)
	}
	if got := len([]rune(s.Synopsis)); got > 600 {
		report("source %s has a synopsis of %d characters, want at most 600", id, got)
	}
	if want := w.wantFile(id); want != nil && want != spec {
		report("episode %s reads file %d, want file %d", id, file.ID, want.file.ID)
	}
}

// checkReason reports a wrong reason for a plan's emptiness.
func checkReason(w world, plan RecapPlan, report func(string, ...any)) {
	empty := len(plan.Sources()) == 0
	switch {
	case !empty && plan.Reason() != "":
		report("a plan with sources has reason %q", plan.Reason())
	case empty && w.kind == KindLastSeason && !w.premiere && plan.Reason() != ReasonNotAPremiere:
		report("a last-season plan off the premiere has reason %q, want %q", plan.Reason(), ReasonNotAPremiere)
	case empty && (w.kind == KindPreviously || w.premiere) && plan.Reason() != ReasonNothingEarlier:
		report("an empty plan has reason %q, want %q", plan.Reason(), ReasonNothingEarlier)
	}
}

// checkRecapKey reports a recap key anchored on the wrong row.
func checkRecapKey(w world, plan RecapPlan, report func(string, ...any)) {
	key := plan.RecapKey()
	switch w.kind {
	case KindPreviously:
		if key.EpisodeID != w.in.Playing.EpisodeID || key.SeasonID != "" {
			report("a previously key is anchored on episode %q and season %q, want episode %q alone", key.EpisodeID, key.SeasonID, w.in.Playing.EpisodeID)
		}
	case KindLastSeason:
		if key.SeasonID != w.prevSeasonID || key.EpisodeID != "" {
			report("a last-season key is anchored on season %q and episode %q, want the recapped season %q alone", key.SeasonID, key.EpisodeID, w.prevSeasonID)
		}
	}
}

// TestPlanProperty runs the plan over generated series: every source must be
// strictly earlier than the first episode the playing file holds, eligible for
// the viewer, in the playing file's library and in the recap language, and no
// eligible episode may be left out. A fixed seed makes a failure repeat.
func TestPlanProperty(t *testing.T) {
	for _, family := range []struct {
		name string
		h    hazards
	}{
		{"a plain series", hazards{kind: KindPreviously}},
		{"specials and unlisted rows", hazards{kind: KindPreviously, specials: true, unlisted: true}},
		{"gaps, renumbering and absolute order", hazards{kind: KindPreviously, gaps: true, renumbered: true, absolute: true}},
		{"multi-episode files", hazards{kind: KindPreviously, spans: true}},
		{"files the viewer may not read", hazards{kind: KindPreviously, access: true}},
		{"languages and synopses", hazards{kind: KindPreviously, languages: true}},
		{"versions and editions", hazards{kind: KindPreviously, versions: true}},
		{"versions that differ in language", hazards{kind: KindPreviously, versions: true, languages: true}},
		{"last season", hazards{kind: KindLastSeason, specials: true, unlisted: true, gaps: true, spans: true}},
		{"a movie", hazards{kind: KindPreviously, movie: true}},
	} {
		t.Run(family.name, func(t *testing.T) {
			r := rand.New(rand.NewPCG(5, uint64(len(family.name))))
			for n := range 150 {
				w := newWorld(r, family.h)
				plan, err := BuildPlan(w.in)
				if err != nil {
					t.Fatalf("case %d: BuildPlan: %v", n, err)
				}
				bad := checkPlan(w, plan)
				// The same inputs in another order make the same plan.
				shuffled := w.in
				shuffled.Files = slices.Clone(w.in.Files)
				r.Shuffle(len(shuffled.Files), func(i, j int) { shuffled.Files[i], shuffled.Files[j] = shuffled.Files[j], shuffled.Files[i] })
				if again, err := BuildPlan(shuffled); err != nil || again.SourceKey() != plan.SourceKey() {
					bad = append(bad, "the plan changes with the order of the files")
				}
				if len(bad) > 0 {
					for _, msg := range bad {
						t.Errorf("case %d: %s", n, msg)
					}
					t.FailNow()
				}
			}
		})
	}
}

// TestEveryReaderChoosesTheSameLanguage: a recap, the list of earlier episodes
// and a question all read the title's original language when the file has no
// English text. An Ask reads the playing file before it plans, so a plan that
// chose another language would look for its earlier lines in the wrong one.
func TestEveryReaderChoosesTheSameLanguage(t *testing.T) {
	playing := catalog.DialogueFile{File: &models.MediaFile{ID: 1, Duration: 3000}, EpisodeID: "e1", Season: 1, Episode: 1, OriginalLanguage: "ja"}
	languages := map[int][]string{1: {"ar", "es", "ja"}}
	in := PlanInput{Kind: KindSoFar, Playing: playing, At: 10 * time.Minute, Languages: languages}
	recap, err := BuildPlan(in)
	if err != nil {
		t.Fatal(err)
	}
	earlier, err := BuildEarlier(in)
	if err != nil {
		t.Fatal(err)
	}
	ask, err := BuildAskPlan(AskInput{Playing: playing, At: 10 * time.Minute, Languages: languages})
	if err != nil {
		t.Fatal(err)
	}
	if recap.language != "ja" || earlier.language != "ja" || ask.language != "ja" {
		t.Fatalf("languages = recap %q, earlier %q, ask %q, want ja for all", recap.language, earlier.language, ask.language)
	}
}
