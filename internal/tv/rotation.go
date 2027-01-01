package tv

import (
	"cmp"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"slices"
	"strconv"
	"time"

	"github.com/Silo-Server/silo-server/internal/tv/episodeparts"
)

// How often a show comes up in a rotation.
const (
	// BalanceEqual gives every show one turn a round, and the movies
	// together one turn between them.
	BalanceEqual = "equal"
	// BalanceByLength gives a show turns in proportion to its episodes, so
	// that every file plays about once a round.
	BalanceByLength = "by_length"
)

// Where a show that has not aired on the channel starts.
const (
	StartFirst  = "first"
	StartRandom = "random"
)

// MaxEpisodesPerTurn bounds how many episodes of a show play in a row.
const MaxEpisodesPerTurn = 10

// Rotation is how a shuffled channel takes turns. A rule with one draws a
// new order each round, keeps the parts of one story together and remembers
// each show's place. A rule without one repeats a single fixed order (see
// Rebuild), as every rule did before rotations.
type Rotation struct {
	// Balance, EpisodesPerTurn and Start apply to RuleOrderingShuffleShows.
	Balance         string `json:"balance,omitempty"`
	EpisodesPerTurn int    `json:"episodes_per_turn,omitempty"`
	Start           string `json:"start,omitempty"`
}

// normalized fills in what was left out and refuses what cannot be played.
func (r Rotation) normalized() (Rotation, error) {
	r.Balance, r.Start = cmp.Or(r.Balance, BalanceEqual), cmp.Or(r.Start, StartFirst)
	if r.EpisodesPerTurn == 0 {
		r.EpisodesPerTurn = 1
	}
	switch {
	case r.Balance != BalanceEqual && r.Balance != BalanceByLength:
		return r, &FieldError{Field: "rotation.balance", Detail: "must be equal or by_length"}
	case r.Start != StartFirst && r.Start != StartRandom:
		return r, &FieldError{Field: "rotation.start", Detail: "must be first or random"}
	case r.EpisodesPerTurn < 1 || r.EpisodesPerTurn > MaxEpisodesPerTurn:
		return r, &FieldError{Field: "rotation.episodes_per_turn", Detail: fmt.Sprintf("must be between 1 and %d", MaxEpisodesPerTurn)}
	}
	return r, nil
}

// Turn is a slot's place in a rotation: its round, and where in the round
// its turn falls, above 0 and at most 1. The zero Turn is a slot laid out
// without a rotation.
type Turn struct {
	Round int64   `json:"r"`
	Place float64 `json:"p"`
}

// Progress is what a rotation remembers of the slots that have started, so
// that a show goes on from its last episode however long ago that was: slots
// themselves are kept for two days.
type Progress struct {
	// Through is the start of the last slot counted.
	Through time.Time `json:"through"`
	// Last is that slot's turn: where the rounds go on when no slot is left,
	// after a long time off or a restore, which brings back no slots.
	Last Turn `json:"last"`
	// Shows is the last episode aired of each series, by content id.
	Shows map[string]EpisodePlace `json:"shows,omitempty"`
	// Movies is the place in the shuffled movies that equal turns take from.
	Movies MoviePlace `json:"movies"`
}

// EpisodePlace names an episode by its file and, for when the file has been
// replaced, by its numbers.
type EpisodePlace struct {
	File    int  `json:"f"`
	Season  *int `json:"s,omitempty"`
	Episode *int `json:"e,omitempty"`
}

// MoviePlace is the last movie aired: its round through the movies and its
// place in that round, 0 before any has aired.
type MoviePlace struct {
	Round int64   `json:"r,omitempty"`
	Place float64 `json:"p,omitempty"`
}

func parseProgress(raw []byte) Progress {
	var p Progress
	// What does not read is started over: it is only where shows go on from.
	_ = json.Unmarshal(raw, &p)
	return p
}

// rotationShow is one series of a rotation, in episode order.
type rotationShow struct {
	id       string
	episodes []Candidate
	// joined[i] is true when episode i+1 carries on the story of episode i.
	joined []bool
}

// turnsThrough is how many turns of perTurn episodes play the show about
// once. A turn plays on to the end of a story. Fewer episodes than half a
// turn left at the end are no turn of their own: it would play a whole one.
func (s *rotationShow) turnsThrough(perTurn int) (turns int) {
	for at := 0; at < len(s.episodes) && (turns == 0 || 2*(len(s.episodes)-at) >= perTurn); turns++ {
		at = min(at+perTurn, len(s.episodes))
		for s.joined[at-1] {
			at++
		}
	}
	return turns
}

// next is the index of the episode that follows place.
func (s *rotationShow) next(place EpisodePlace) int {
	for i := range s.episodes {
		if s.episodes[i].FileID == place.File {
			return (i + 1) % len(s.episodes)
		}
	}
	at := Candidate{SeasonNumber: place.Season, EpisodeNumber: place.Episode}
	for i := range s.episodes {
		if compareEpisodes(s.episodes[i], at) > 0 {
			return i
		}
	}
	return 0
}

// rotator lays out turns. It holds the state of the generation as it goes.
type rotator struct {
	Rotation
	seed    int64
	shuffle bool
	shows   []rotationShow
	byShow  map[string]int
	movies  []Candidate
	// stories are the units of a shuffle of everything: a movie, an episode,
	// or the parts of one story.
	stories [][]Candidate
	// movieOrder is the movies in the order of round movieRound.
	movieOrder []placedMovie
	movieRound int64
	progress   Progress
}

// newRotator reads candidates, in any order, for rule.
func newRotator(rule Rule, rotation Rotation, candidates []Candidate, progress Progress) *rotator {
	files := make([]Candidate, 0, len(candidates))
	for _, c := range candidates {
		if c.Duration = c.Duration.Truncate(time.Second); c.Duration > 0 {
			files = append(files, c)
		}
	}
	slices.SortFunc(files, func(a, b Candidate) int {
		return cmp.Or(cmp.Compare(a.ItemID, b.ItemID), compareEpisodes(a, b), cmp.Compare(a.FileID, b.FileID))
	})
	files = slices.CompactFunc(files, func(a, b Candidate) bool { return a.FileID == b.FileID })
	r := &rotator{Rotation: rotation, seed: rule.Seed, shuffle: rule.Ordering == RuleOrderingShuffle,
		byShow: map[string]int{}, progress: progress}
	// The caller's map is not written to.
	shows := make(map[string]EpisodePlace, len(progress.Shows))
	for id, place := range progress.Shows {
		shows[id] = place
	}
	r.progress.Shows = shows
	for start := 0; start < len(files); {
		end := start + 1
		if !files[start].IsEpisode() {
			r.movies = append(r.movies, files[start])
			r.stories = append(r.stories, files[start:end])
			start = end
			continue
		}
		for end < len(files) && files[end].ItemID == files[start].ItemID && files[end].IsEpisode() {
			end++
		}
		show := rotationShow{id: files[start].ItemID, episodes: files[start:end], joined: joinedParts(files[start:end])}
		r.byShow[show.id] = len(r.shows)
		r.shows = append(r.shows, show)
		for first := 0; first < len(show.episodes); {
			last := first
			for show.joined[last] {
				last++
			}
			r.stories = append(r.stories, show.episodes[first:last+1])
			first = last + 1
		}
		start = end
	}
	// Movies alone have no shows to take turns: they are a plain shuffle, whose
	// rounds keep a movie from following itself.
	r.shuffle = r.shuffle || len(r.shows) == 0
	return r
}

// joinedParts marks each episode whose story goes on in the next one.
func joinedParts(episodes []Candidate) []bool {
	parts := make([]episodeparts.Episode, len(episodes))
	for i, e := range episodes {
		parts[i] = episodeparts.Episode{Title: e.Subtitle, Season: numberOrZero(e.SeasonNumber), Number: numberOrZero(e.EpisodeNumber)}
	}
	return episodeparts.Joined(parts)
}

func (r *rotator) empty() bool { return len(r.shows) == 0 && len(r.movies) == 0 }

// observe counts a slot that has aired, or that generation just laid out.
func (r *rotator) observe(c Candidate) {
	if c.IsEpisode() {
		r.progress.Shows[c.ItemID] = EpisodePlace{File: c.FileID, Season: c.SeasonNumber, Episode: c.EpisodeNumber}
		return
	}
	at := &r.progress.Movies
	place := r.spacedPlace(at.Round, c)
	if place <= at.Place {
		at.Round++
		place = r.spacedPlace(at.Round, c)
	}
	at.Place = place
}

// roundTurn is one turn of a round. A series' turn has show set and plays
// that show's next episodes; any other plays files, and one with neither
// plays the next movie.
type roundTurn struct {
	place float64
	show  *rotationShow
	files []Candidate
}

// round is the turns of round n, in order.
func (r *rotator) round(n int64) []roundTurn {
	var turns []roundTurn
	switch {
	case r.shuffle:
		return r.shuffledRound(n)
	case r.Balance == BalanceByLength:
		for _, movie := range r.movies {
			turns = append(turns, roundTurn{place: r.spacedPlace(n, movie), files: []Candidate{movie}})
		}
		for i := range r.shows {
			show := &r.shows[i]
			count := show.turnsThrough(r.EpisodesPerTurn)
			for k := range count {
				within := drawn(r.seed, n, show.id+"/"+strconv.Itoa(k))
				turns = append(turns, roundTurn{place: (float64(k) + within) / float64(count), show: show})
			}
		}
	default:
		return r.equalRound(n)
	}
	sortTurns(turns)
	return turns
}

func sortTurns(turns []roundTurn) {
	slices.SortStableFunc(turns, func(a, b roundTurn) int { return cmp.Compare(a.place, b.place) })
}

// shuffledRound is every story once, in an order drawn anew each round. As
// in equalRound, nothing follows itself across two rounds.
func (r *rotator) shuffledRound(n int64) []roundTurn {
	if len(r.stories) <= 2 {
		n = 0
	}
	turns := make([]roundTurn, len(r.stories))
	for i, story := range r.stories {
		turns[i] = roundTurn{place: r.spacedPlace(n, story[0]), files: story}
	}
	sortTurns(turns)
	if n == 0 {
		return turns
	}
	closing, latest := 0, 0.0
	for _, story := range r.stories {
		if place := r.spacedPlace(n-1, story[0]); place >= latest {
			closing, latest = story[0].FileID, place
		}
	}
	if turns[0].files[0].FileID == closing {
		turns[0].files, turns[1].files = turns[1].files, turns[0].files
	}
	return turns
}

// equalRound gives each show one turn, and the movies one between them. The
// order is drawn anew each round, except that nothing follows itself across
// two rounds: with two to choose from that leaves one order, and with more
// the first two change places when the round would open as the last closed.
func (r *rotator) equalRound(n int64) []roundTurn {
	draw := func(n int64) []roundTurn {
		turns := make([]roundTurn, 0, len(r.shows)+1)
		for i := range r.shows {
			turns = append(turns, roundTurn{place: drawn(r.seed, n, r.shows[i].id), show: &r.shows[i]})
		}
		if len(r.movies) > 0 {
			turns = append(turns, roundTurn{place: drawn(r.seed, n, "")})
		}
		sortTurns(turns)
		return turns
	}
	if len(r.shows)+min(len(r.movies), 1) <= 2 {
		return draw(0)
	}
	turns := draw(n)
	if before := draw(n - 1); n > 0 && before[len(before)-1].show == turns[0].show {
		turns[0].show, turns[1].show = turns[1].show, turns[0].show
	}
	return turns
}

// spacedPlace is a story's place in round n. One drawn late in a round is
// kept out of the first quarter of the next, so it is not soon back.
func (r *rotator) spacedPlace(n int64, first Candidate) float64 {
	key := "f" + strconv.Itoa(first.FileID)
	place := drawn(r.seed, n, key)
	if n > 0 && drawn(r.seed, n-1, key) > 2.0/3 {
		place = 0.25 + 0.75*place
	}
	return place
}

// placedMovie is a movie with its place in a round through the movies.
type placedMovie struct {
	place float64
	movie Candidate
}

// nextMovie is the movie after the last one aired in the shuffled movies.
// The movies of a round are put in order once: a channel can hold tens of
// thousands and take thousands of turns.
func (r *rotator) nextMovie() Candidate {
	at := r.progress.Movies
	for round := at.Round; ; round, at.Place = round+1, 0 {
		if r.movieOrder == nil || r.movieRound != round {
			r.movieRound, r.movieOrder = round, make([]placedMovie, len(r.movies))
			for i, movie := range r.movies {
				r.movieOrder[i] = placedMovie{r.spacedPlace(round, movie), movie}
			}
			slices.SortFunc(r.movieOrder, func(a, b placedMovie) int { return cmp.Compare(a.place, b.place) })
		}
		next, _ := slices.BinarySearchFunc(r.movieOrder, at.Place, func(m placedMovie, after float64) int {
			if m.place <= after {
				return -1
			}
			return 1
		})
		if next < len(r.movieOrder) {
			return r.movieOrder[next].movie
		}
	}
}

// episodesFor is the rest of a show's turn when aired episodes of it have
// played: its next episodes, and on to the end of a story that is begun.
func (r *rotator) episodesFor(show *rotationShow, aired int) []Candidate {
	place, started := r.progress.Shows[show.id]
	at := 0
	switch {
	case started:
		at = show.next(place)
	case r.Start == StartRandom:
		at = int(drawn(r.seed, 0, "start/"+show.id) * float64(len(show.episodes)))
		at = min(at, len(show.episodes)-1)
		for at > 0 && show.joined[at-1] {
			at--
		}
	}
	// A turn never plays a show's episodes twice.
	left := min(r.EpisodesPerTurn, len(show.episodes)) - aired
	var out []Candidate
	for len(out) < len(show.episodes) {
		before := (at - 1 + len(show.episodes)) % len(show.episodes)
		goesOn := show.joined[before] && (started || len(out) > 0)
		if len(out) >= left && !goesOn {
			break
		}
		out = append(out, show.episodes[at])
		at = (at + 1) % len(show.episodes)
	}
	return out
}

// RebuildRotation is Rebuild for a rule with a rotation. Slots that started
// at or before now are kept, and the turns go on after the last of them:
// the turn it is in is finished, then the round, then the next round. Every
// show goes on from its last episode aired, which progress carries past the
// slots still stored. It returns progress through now. A channel that has
// nothing stored starts at now, or at its anchor when that is later.
//
// A slot progress counts has started, whatever now says: a server whose clock
// is behind the one that counted it keeps it, and passes over no episode.
//
// It is a pure function, as Rebuild is.
func RebuildRotation(rule Rule, rotation Rotation, candidates []Candidate, stored []Slot, progress Progress, now time.Time, window Window) (timeline []Slot, reached Progress, capped bool) {
	r := newRotator(rule, rotation, candidates, progress)
	byFile := make(map[int]*Candidate, len(candidates))
	for i := range candidates {
		byFile[candidates[i].FileID] = &candidates[i]
		for _, id := range candidates[i].Aired {
			byFile[id] = &candidates[i]
		}
	}
	for _, slot := range stored {
		// One counted elsewhere that this rule no longer plays has nothing left
		// to label it with, and by this clock has not started: it is given up.
		// Another version of its program (Candidate.Aired) does not keep it.
		c := byFile[slot.FileID]
		if slot.StartAt.After(now) && (slot.StartAt.After(progress.Through) || c == nil || c.FileID != slot.FileID) {
			break // stored is in start order: nothing after it has started
		}
		if slot.StartAt.After(r.progress.Through) {
			r.progress.Through, r.progress.Last = slot.StartAt, slot.Turn
			if c != nil {
				r.observe(*c)
			}
		}
		if slot.EndAt.After(window.Start) {
			timeline = append(timeline, slot)
		}
	}
	r.redrawMovie(timeline, byFile)
	reached = r.progress
	reached.Shows = make(map[string]EpisodePlace, len(r.progress.Shows))
	for id, place := range r.progress.Shows {
		reached.Shows[id] = place
	}
	if r.empty() {
		return timeline, reached, false
	}

	at := time.Unix(max(rule.AnchorAt.Unix(), now.Unix()), 0).UTC()
	last := progress.Last
	if len(timeline) > 0 {
		at, last = timeline[len(timeline)-1].EndAt, timeline[len(timeline)-1].Turn
		last.Place = r.redrawnPlace(last, timeline[len(timeline)-1].FileID, byFile)
	}
	upcoming := 0
	play := func(turn Turn, files []Candidate) bool {
		for _, file := range files {
			if !at.Before(window.End) {
				return false
			}
			if upcoming == maxWindowSlots {
				capped = true
				return false
			}
			end := at.Add(file.Duration)
			timeline = append(timeline, Slot{StartAt: at, EndAt: end, FileID: file.FileID, Turn: turn})
			r.observe(file)
			if end.After(now) {
				upcoming++
			}
			at = end
		}
		return true
	}
	if len(timeline) > 0 && last.Place > 0 && !play(last, r.restOfTurn(timeline, last, byFile)) {
		return timeline, reached, capped
	}
	for round := last.Round; ; round, last.Place = round+1, 0 {
		for _, turn := range r.round(round) {
			if turn.place <= last.Place {
				continue
			}
			files := turn.files
			switch {
			case turn.show != nil:
				files = r.episodesFor(turn.show, 0)
			case files == nil:
				files = []Candidate{r.nextMovie()}
			}
			if !play(Turn{Round: round, Place: turn.place}, files) {
				return timeline, reached, capped
			}
		}
	}
}

// redrawMovie moves the place in the shuffled movies to where the last movie
// kept is drawn now, when the rule plays another version of it. A movie is
// drawn by its file, so its next one would otherwise be itself again.
func (r *rotator) redrawMovie(kept []Slot, byFile map[int]*Candidate) {
	for i := len(kept) - 1; i >= 0; i-- {
		c := byFile[kept[i].FileID]
		if c == nil || c.IsEpisode() {
			continue
		}
		if c.FileID != kept[i].FileID {
			r.progress.Movies.Place = r.spacedPlace(r.progress.Movies.Round, *c)
		}
		return
	}
}

// redrawnPlace is where turn, that of the last kept slot, falls in its round
// now: a turn that is no show's is drawn by its file, and the rule can play
// another version of it.
func (r *rotator) redrawnPlace(turn Turn, file int, byFile map[int]*Candidate) float64 {
	c := byFile[file]
	if c == nil || c.FileID == file || turn.Place == 0 {
		return turn.Place
	}
	for _, t := range r.round(turn.Round) {
		if slices.ContainsFunc(t.files, func(f Candidate) bool { return f.FileID == c.FileID }) {
			return t.place
		}
	}
	return turn.Place
}

// restOfTurn is what is left to play of the turn the last kept slot is in.
func (r *rotator) restOfTurn(kept []Slot, turn Turn, byFile map[int]*Candidate) []Candidate {
	last := byFile[kept[len(kept)-1].FileID]
	if last == nil || !last.IsEpisode() {
		return nil
	}
	if r.shuffle {
		for _, story := range r.stories {
			for i := range story {
				if story[i].FileID == last.FileID {
					return story[i+1:]
				}
			}
		}
		return nil
	}
	aired := 0
	for i := len(kept) - 1; i >= 0 && kept[i].Turn == turn; i-- {
		aired++
	}
	return r.episodesFor(&r.shows[r.byShow[last.ItemID]], aired)
}

// drawn is a number above 0 and at most 1 fixed by a seed, a round and a key.
func drawn(seed, round int64, key string) float64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	s, n := uint64(seed), uint64(round) //nolint:gosec // G115: only the bits are mixed
	x := mix64(h.Sum64() ^ mix64(s^mix64(n+0x9E3779B97F4A7C15)))
	return float64(x>>11+1) / (1 << 53)
}

// mix64 is the splitmix64 finalizer, as in shuffleKey.
func mix64(x uint64) uint64 {
	x ^= x >> 30
	x *= 0xBF58476D1CE4E5B9
	x ^= x >> 27
	x *= 0x94D049BB133111EB
	x ^= x >> 31
	return x
}
