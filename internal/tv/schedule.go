package tv

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
)

// The window a scheduled channel's timeline is kept for, around now.
const (
	ScheduleWindowBack  = 48 * time.Hour
	ScheduleWindowAhead = 14 * 24 * time.Hour
)

// maxWindowSlots bounds the slots of a timeline that end after now, so a
// selection of very short files cannot fill a window with millions of rows.
// Such a channel's timeline reaches that many slots ahead instead of to the
// window's end, and each run moves it on. Slots that ended are not counted:
// there are at most ScheduleWindowBack's seconds of them, and counting them
// could use the bound up before the timeline reaches now.
const maxWindowSlots = 20000

// Bounds of a selector's lists.
const (
	maxSelectorLibraries = 100
	maxSelectorGenres    = 50
	maxSelectorTextLen   = 200
)

// selectorFields are the keys a selector may have, spelled exactly so.
var selectorFields = []string{"library_ids", "genres", "series_id", "library_collection_id"}

// Selector picks the library files a scheduled channel plays. It is the JSON
// object stored in a rule's selector:
//
//	{"library_ids": [3, 4], "genres": ["Comedy"], "series_id": "…", "library_collection_id": "…"}
//
// Every field is optional and the fields narrow each other: a file plays when
// its movie or series matches all the fields that are set. Within a list any
// value matches. A selector with no field set selects nothing.
//
// A selector names no viewer. What a profile may watch is decided when the
// timeline is read, not when it is built.
type Selector struct {
	// LibraryIDs keeps movies and series of these libraries, and of each only
	// the files stored in them.
	LibraryIDs []int `json:"library_ids,omitempty"`
	// Genres keeps movies and series with any of these genres, compared as the
	// catalog stores them.
	Genres []string `json:"genres,omitempty"`
	// SeriesID keeps the episodes of one series.
	SeriesID string `json:"series_id,omitempty"`
	// LibraryCollectionID keeps the movies and series of one library
	// collection. It is not a TV collection, which groups channels.
	LibraryCollectionID string `json:"library_collection_id,omitempty"`
}

// IsEmpty reports a selector with no field set, which selects nothing.
func (s Selector) IsEmpty() bool {
	return len(s.LibraryIDs) == 0 && len(s.Genres) == 0 && s.SeriesID == "" && s.LibraryCollectionID == ""
}

// ParseSelector reads and validates a stored or submitted selector. An error
// is an ErrInvalidInput that says which field is wrong.
func ParseSelector(raw json.RawMessage) (Selector, error) {
	invalid := func(format string, args ...any) (Selector, error) {
		return Selector{}, fmt.Errorf("%w: selector %s", ErrInvalidInput, fmt.Sprintf(format, args...))
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return invalid("must be a JSON object")
	}
	// Unmarshal refuses anything after the object. It matches a key to a
	// field whatever the key's case, so the keys are checked first, as written.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		return invalid("is not readable: %v", err)
	}
	for key := range fields {
		if !slices.Contains(selectorFields, key) {
			return invalid("has an unknown field %q", key)
		}
	}
	var s Selector
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return invalid("is not readable: %v", err)
	}
	if len(s.LibraryIDs) > maxSelectorLibraries {
		return invalid("library_ids has more than %d entries", maxSelectorLibraries)
	}
	for i, id := range s.LibraryIDs {
		// A library id is an int4 in the database.
		if id <= 0 || id > math.MaxInt32 || slices.Contains(s.LibraryIDs[:i], id) {
			return invalid("library_ids must be distinct positive ids")
		}
	}
	if len(s.Genres) > maxSelectorGenres {
		return invalid("genres has more than %d entries", maxSelectorGenres)
	}
	for i, genre := range s.Genres {
		if !validSelectorText(genre) || slices.Contains(s.Genres[:i], genre) {
			return invalid("genres must be distinct, trimmed, without a NUL byte and at most %d bytes each", maxSelectorTextLen)
		}
	}
	if s.SeriesID != "" && !validSelectorText(s.SeriesID) {
		return invalid("series_id must be trimmed, without a NUL byte and at most %d bytes", maxSelectorTextLen)
	}
	if s.LibraryCollectionID != "" && !validSelectorText(s.LibraryCollectionID) {
		return invalid("library_collection_id must be trimmed, without a NUL byte and at most %d bytes", maxSelectorTextLen)
	}
	return s, nil
}

func validSelectorText(value string) bool {
	// PostgreSQL stores no NUL byte in text.
	return value != "" && len(value) <= maxSelectorTextLen && strings.TrimSpace(value) == value &&
		!strings.ContainsRune(value, 0)
}

// Candidate is one file a selector matched: at most one per movie and one per
// episode. The schedule reads FileID, Duration and the ordering keys; the
// rest labels the slot.
type Candidate struct {
	FileID int
	// Aired are other versions of the same movie or episode that slots already
	// aired: a timeline goes on from one as from FileID.
	Aired []int
	// Duration is the file's play time. A candidate shorter than a second is
	// never scheduled.
	Duration time.Duration
	// ItemID is the movie's or the series' content id.
	ItemID string
	// AiredAt is the release or air date, zero when the catalog has none.
	AiredAt time.Time
	// TitleDate dates the movie or series as a whole, for a file without a
	// date of its own: a series' first air date, else 1 January of the
	// title's year, zero when the catalog has neither.
	TitleDate time.Time
	// AddedAt is when the file entered the library.
	AddedAt time.Time
	// Title is the movie's or the series' title; Subtitle is an episode's.
	Title         string
	Subtitle      string
	SeasonNumber  *int
	EpisodeNumber *int
	Rating        string
	Categories    []string
	// Year is the movie's or the series' year, 0 when the catalog has none.
	Year int
	// ListRank is the title's place in the channel's one collection, from 0,
	// when the candidates were read for RuleOrderingCollection.
	ListRank int
}

// IsEpisode reports a file of an episode.
func (c Candidate) IsEpisode() bool { return c.EpisodeNumber != nil || c.SeasonNumber != nil }

// Slot is one file's place on a channel's timeline: on air from StartAt up to,
// and not including, EndAt.
type Slot struct {
	StartAt time.Time
	EndAt   time.Time
	FileID  int
	// Turn is the slot's place in its rule's rotation.
	Turn Turn
}

// OnAir reports whether the slot is playing at at. A slot ends, and the next
// begins, exactly at EndAt.
func (s Slot) OnAir(at time.Time) bool {
	return !at.Before(s.StartAt) && at.Before(s.EndAt)
}

// PositionAt is how far into the file the channel is at at.
func (s Slot) PositionAt(at time.Time) time.Duration {
	return at.Sub(s.StartAt)
}

// Slot is the program's place on the timeline. FileID is 0 for a program
// that plays no library file.
func (p Program) Slot() Slot {
	s := Slot{StartAt: p.StartAt, EndAt: p.EndAt, Turn: p.Turn}
	if p.FileID != nil {
		s.FileID = *p.FileID
	}
	return s
}

// Window is the span of a channel's timeline that is stored: Start inclusive,
// End exclusive.
type Window struct {
	Start time.Time
	End   time.Time
}

// WindowAt is the stored window at now, in whole seconds so every bound
// survives the database unchanged.
func WindowAt(now time.Time) Window {
	now = now.UTC().Truncate(time.Second)
	return Window{Start: now.Add(-ScheduleWindowBack), End: now.Add(ScheduleWindowAhead)}
}

// Rebuild returns the timeline a channel should have in window, given the
// slots it has stored (in start order). It is a pure function: the same rule,
// candidates, stored slots, now and window give the same slots on every
// server.
//
// Stored slots that started at or before now are kept as they are, so the
// slot on air keeps its start when the rule or the library changes. Every
// later slot is generated: the candidates are put in the rule's order, and
// the timeline continues, without a gap, from the end of the last kept slot
// with the candidate that follows that slot's file in the order, or follows
// another version of the same program (Candidate.Aired). When the last kept
// slot has no candidate the earlier kept slots are tried, newest first, and
// failing those the order starts over. A hole that kept slots end before (a
// file left the library and took its slots with it) is therefore closed from
// the hole's start.
//
// A channel with no kept slot starts at the rule's anchor: the order begins
// there and repeats, and the slots that fall in the window are returned. An
// anchor before 1970 counts as 1970-01-01 UTC.
//
// The order repeats unchanged; a shuffle is one permutation fixed by the
// seed, in which a file keeps its place relative to the others when files
// are added or removed. Candidates without a duration of at least a second
// are left out, and with none left only the kept slots are returned.
//
// capped reports a timeline that stops before the window's end because
// maxWindowSlots generated slots end after now.
func Rebuild(rule Rule, candidates []Candidate, stored []Slot, now time.Time, window Window) (timeline []Slot, capped bool) {
	for _, slot := range stored {
		if !slot.StartAt.After(now) && slot.EndAt.After(window.Start) {
			timeline = append(timeline, slot)
		}
	}
	order := orderCandidates(rule, candidates)
	if len(order) == 0 {
		return timeline, false
	}
	at, next := resumePoint(rule, order, timeline, window)
	for upcoming := 0; at.Before(window.End); next = (next + 1) % len(order) {
		if upcoming == maxWindowSlots {
			return timeline, true
		}
		end := at.Add(order[next].Duration)
		if end.After(window.Start) {
			timeline = append(timeline, Slot{StartAt: at, EndAt: end, FileID: order[next].FileID})
		}
		if end.After(now) {
			upcoming++
		}
		at = end
	}
	return timeline, false
}

// resumePoint is where generation continues: the time the next slot starts
// and the index in order of the candidate it plays.
func resumePoint(rule Rule, order []Candidate, kept []Slot, window Window) (time.Time, int) {
	if len(kept) > 0 {
		at := kept[len(kept)-1].EndAt
		// Most builds can resume from the last file with one scan.
		// If it left the rule, index the order once before looking back
		// through what could be two days of very short programs.
		last := kept[len(kept)-1].FileID
		for i := range order {
			if order[i].FileID == last || slices.Contains(order[i].Aired, last) {
				return at, (i + 1) % len(order)
			}
		}
		if len(kept) == 1 {
			return at, 0
		}
		byFile := make(map[int]int, len(order))
		for i := range order {
			byFile[order[i].FileID] = i
			for _, id := range order[i].Aired {
				byFile[id] = i
			}
		}
		for i := len(kept) - 2; i >= 0; i-- {
			if idx, ok := byFile[kept[i].FileID]; ok {
				return at, (idx + 1) % len(order)
			}
		}
		return at, 0
	}
	// An anchor before 1970 is moved up to it: where so old a timeline began
	// is of no use to anyone, and a caller that leaves the anchor out passes
	// year 1.
	anchor := max(rule.AnchorAt.Unix(), 0)
	if anchor >= window.Start.Unix() {
		return time.Unix(anchor, 0).UTC(), 0
	}
	// Skip the whole passes through the order that end before the window. The
	// sum stays in Unix seconds: as a Duration, three centuries overflow.
	var pass int64
	for _, c := range order {
		pass += int64(c.Duration / time.Second)
	}
	skipped := (window.Start.Unix() - anchor) / pass
	return time.Unix(anchor+skipped*pass, 0).UTC(), 0
}

// orderCandidates returns the candidates that can be scheduled, each once and
// with its duration in whole seconds, in the rule's order:
//
//   - shuffle: by a hash of the seed and the file id.
//   - aired: oldest air date first, then by series, season and episode. An
//     episode without an air date takes one from its series (see
//     fillAirDates); a file that still has none is placed by its title's
//     date, which is its year when the catalog knows no more; files without
//     even that go last.
//   - newest_first: the newest air date first, dated as oldest_first dates;
//     files of one date still run series, season and episode upward.
//   - added: newest in the library first.
//   - shuffle_shows: every file once, each series' episodes in season and
//     episode order, specials last (see shuffleShows).
//   - collection_order: by the title's place in the channel's collection, a
//     series in it episode by episode.
func orderCandidates(rule Rule, candidates []Candidate) []Candidate {
	order := make([]Candidate, 0, len(candidates))
	for _, c := range candidates {
		if c.Duration = c.Duration.Truncate(time.Second); c.Duration > 0 {
			order = append(order, c)
		}
	}
	var less func(a, b Candidate) int
	switch rule.Ordering {
	case RuleOrderingShuffleShows:
		return shuffleShows(rule.Seed, order)
	case RuleOrderingCollection:
		less = func(a, b Candidate) int {
			return cmp.Or(cmp.Compare(a.ListRank, b.ListRank), cmp.Compare(a.ItemID, b.ItemID), compareEpisodes(a, b))
		}
	case RuleOrderingOldest, RuleOrderingNewest:
		newest := rule.Ordering == RuleOrderingNewest
		fillAirDates(order)
		for i := range order {
			if order[i].AiredAt.IsZero() {
				order[i].AiredAt = order[i].TitleDate
			}
		}
		less = func(a, b Candidate) int {
			dated := a.AiredAt.Compare(b.AiredAt)
			if newest {
				dated = -dated
			}
			return cmp.Or(
				cmp.Compare(boolRank(a.AiredAt.IsZero()), boolRank(b.AiredAt.IsZero())),
				dated,
				cmp.Compare(a.ItemID, b.ItemID),
				cmp.Compare(numberOrZero(a.SeasonNumber), numberOrZero(b.SeasonNumber)),
				cmp.Compare(numberOrZero(a.EpisodeNumber), numberOrZero(b.EpisodeNumber)),
			)
		}
	case RuleOrderingAdded:
		less = func(a, b Candidate) int {
			return cmp.Or(b.AddedAt.Compare(a.AddedAt), cmp.Compare(b.FileID, a.FileID))
		}
	default:
		less = func(a, b Candidate) int {
			return cmp.Compare(shuffleKey(rule.Seed, a.FileID), shuffleKey(rule.Seed, b.FileID))
		}
	}
	slices.SortFunc(order, func(a, b Candidate) int {
		return cmp.Or(less(a, b), cmp.Compare(a.FileID, b.FileID))
	})
	return slices.CompactFunc(order, func(a, b Candidate) bool { return a.FileID == b.FileID })
}

// shuffleShows puts candidates, each a schedulable file, in the
// shuffle_shows order: a shuffle of the whole selection in which the
// episodes of a series stay in their own order.
//
// Each file gets a place between 0 and 1 in one pass through the selection.
// A movie's place is drawn from the seed. The k-th of a series' n episodes is
// placed in the k-th n-th of the pass, at a point of that stretch drawn from
// the seed. Sorting by place gives every file once, a series' episodes in
// order and spread over the whole pass, so each time a series comes up it
// plays its next episode, and every series reaches its last episode as the
// pass ends and starts over with the next pass. A series with more episodes
// comes up more often; no series runs out before another.
//
// A file's place depends on its own series alone, so titles joining or
// leaving the selection leave the others' order among themselves as it was.
// An episode joining a series moves that series' episodes, as it must.
//
// Episodes are ordered by season and episode number; specials (season 0)
// come after the last numbered season, so a pass does not open with them.
func shuffleShows(seed int64, files []Candidate) []Candidate {
	slices.SortFunc(files, func(a, b Candidate) int {
		return cmp.Or(cmp.Compare(a.ItemID, b.ItemID), compareEpisodes(a, b), cmp.Compare(a.FileID, b.FileID))
	})
	files = slices.CompactFunc(files, func(a, b Candidate) bool { return a.FileID == b.FileID })
	type placed struct {
		Candidate
		place float64
	}
	out := make([]placed, 0, len(files))
	for start := 0; start < len(files); {
		end := start + 1
		for end < len(files) && files[end].ItemID == files[start].ItemID && files[start].IsEpisode() {
			end++
		}
		n := float64(end - start)
		for k := start; k < end; k++ {
			// 53 bits of the key make a fraction in [0, 1).
			within := float64(shuffleKey(seed, files[k].FileID)>>11) / (1 << 53)
			out = append(out, placed{files[k], (float64(k-start) + within) / n})
		}
		start = end
	}
	slices.SortFunc(out, func(a, b placed) int {
		return cmp.Or(cmp.Compare(a.place, b.place), cmp.Compare(a.FileID, b.FileID))
	})
	for i := range out {
		files[i] = out[i].Candidate
	}
	return files
}

// compareEpisodes orders two files of one series: by season and episode
// number, specials (season 0) after the numbered seasons.
func compareEpisodes(a, b Candidate) int {
	special := func(c Candidate) int { return boolRank(c.SeasonNumber != nil && *c.SeasonNumber == 0) }
	return cmp.Or(
		cmp.Compare(special(a), special(b)),
		cmp.Compare(numberOrZero(a.SeasonNumber), numberOrZero(b.SeasonNumber)),
		cmp.Compare(numberOrZero(a.EpisodeNumber), numberOrZero(b.EpisodeNumber)),
	)
}

// fillAirDates gives each episode without an air date the date of a dated
// episode of its series, so it sorts beside that one by season and episode
// number instead of after everything: the nearest before it in its season,
// else the nearest after it in its season, else the nearest before and then
// after it in the series. It reorders candidates.
func fillAirDates(candidates []Candidate) {
	slices.SortFunc(candidates, func(a, b Candidate) int {
		return cmp.Or(
			cmp.Compare(a.ItemID, b.ItemID),
			cmp.Compare(numberOrZero(a.SeasonNumber), numberOrZero(b.SeasonNumber)),
			cmp.Compare(numberOrZero(a.EpisodeNumber), numberOrZero(b.EpisodeNumber)),
		)
	})
	known := make([]time.Time, len(candidates))
	for i, c := range candidates {
		known[i] = c.AiredAt
	}
	// fill walks the candidates from first in steps of step and gives each
	// undated one the date of the dated one last passed in its series, or
	// only in its season.
	fill := func(first, step int, sameSeason bool) {
		last := -1
		for i := first; i >= 0 && i < len(candidates); i += step {
			c := &candidates[i]
			switch {
			case !known[i].IsZero():
				last = i
			case last >= 0 && c.AiredAt.IsZero() && c.ItemID == candidates[last].ItemID &&
				(!sameSeason || numberOrZero(c.SeasonNumber) == numberOrZero(candidates[last].SeasonNumber)):
				c.AiredAt = known[last]
			}
		}
	}
	for _, sameSeason := range []bool{true, false} {
		fill(0, 1, sameSeason)
		fill(len(candidates)-1, -1, sameSeason)
	}
}

// shuffleKey places a file in a seed's shuffle. It is the splitmix64
// finalizer, written out so the order cannot change with the Go release.
func shuffleKey(seed int64, fileID int) uint64 {
	x := uint64(seed) ^ (uint64(fileID) * 0x9E3779B97F4A7C15) //nolint:gosec // G115: only the bits are mixed
	x ^= x >> 30
	x *= 0xBF58476D1CE4E5B9
	x ^= x >> 27
	x *= 0x94D049BB133111EB
	x ^= x >> 31
	return x
}

func boolRank(b bool) int {
	if b {
		return 1
	}
	return 0
}

func numberOrZero(n *int) int {
	if n == nil {
		return 0
	}
	return *n
}
