package tv

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

// rotationShows is a series of count half-hour episodes per name and count,
// ten to a season.
func rotationShows(shows map[string]int) []Candidate {
	var out []Candidate
	id := 0
	names := make([]string, 0, len(shows))
	for name := range shows {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		for i := range shows[name] {
			id++
			season, episode := i/10+1, i%10+1
			out = append(out, Candidate{FileID: id, Duration: 30 * time.Minute, ItemID: name, Title: name,
				Subtitle: fmt.Sprintf("Episode %d", i+1), SeasonNumber: &season, EpisodeNumber: &episode})
		}
	}
	return out
}

func rotationMovies(firstFile, count int) []Candidate {
	out := make([]Candidate, count)
	for i := range out {
		out[i] = Candidate{FileID: firstFile + i, Duration: 90 * time.Minute, ItemID: fmt.Sprintf("movie-%d", i), Title: "Movie"}
	}
	return out
}

func rotationRule(ordering RuleOrdering) Rule {
	return Rule{ChannelID: "channel", Ordering: ordering, Seed: 7, AnchorAt: scheduleNow}
}

func mustRotation(t *testing.T, r Rotation) Rotation {
	t.Helper()
	out, err := r.normalized()
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// played lists the candidates of a timeline in order.
func played(timeline []Slot, candidates []Candidate) []Candidate {
	byFile := map[int]Candidate{}
	for _, c := range candidates {
		byFile[c.FileID] = c
	}
	out := make([]Candidate, len(timeline))
	for i, slot := range timeline {
		out[i] = byFile[slot.FileID]
	}
	return out
}

func absolute(c Candidate) int { return (*c.SeasonNumber-1)*10 + *c.EpisodeNumber }

func TestEqualTurnsGiveEveryShowTheSameNumber(t *testing.T) {
	candidates := append(rotationShows(map[string]int{"long": 300, "mid": 40, "short": 6}), rotationMovies(1000, 25)...)
	rotation := mustRotation(t, Rotation{EpisodesPerTurn: 2})
	timeline, _, _ := RebuildRotation(rotationRule(RuleOrderingShuffleShows), rotation, candidates, nil, Progress{}, scheduleNow, WindowAt(scheduleNow))
	requireUnbroken(t, timeline)

	turns, last := map[string]int{}, ""
	next := map[string]int{}
	for i, c := range played(timeline, candidates) {
		name := c.ItemID
		if !c.IsEpisode() {
			name = "movies"
		}
		if name != last {
			turns[name]++
		} else if name == "movies" || i >= 2 && timeline[i-2].FileID != 0 && played(timeline[i-2:i-1], candidates)[0].ItemID == name {
			t.Fatalf("slot %d: %s plays on past its turn", i, name)
		}
		last = name
		if c.IsEpisode() {
			size := map[string]int{"long": 300, "mid": 40, "short": 6}[name]
			if want := next[name]%size + 1; absolute(c) != want {
				t.Fatalf("slot %d: %s plays episode %d, want %d", i, name, absolute(c), want)
			}
			next[name]++
		}
	}
	if len(turns) != 4 || slices.Max([]int{turns["long"], turns["mid"], turns["short"], turns["movies"]})-
		slices.Min([]int{turns["long"], turns["mid"], turns["short"], turns["movies"]}) > 1 {
		t.Fatalf("turns are not equal: %v", turns)
	}
}

func TestTurnsByLengthFollowTheNumberOfEpisodes(t *testing.T) {
	candidates := rotationShows(map[string]int{"long": 90, "short": 10})
	rotation := mustRotation(t, Rotation{Balance: BalanceByLength})
	timeline, _, _ := RebuildRotation(rotationRule(RuleOrderingShuffleShows), rotation, candidates, nil, Progress{}, scheduleNow, WindowAt(scheduleNow))
	count := map[string]int{}
	for _, c := range played(timeline[:300], candidates) {
		count[c.ItemID]++
	}
	if count["long"] != 270 || count["short"] != 30 {
		t.Fatalf("three rounds play %v, want 270 and 30", count)
	}
}

// A last turn of a few episodes does not count as a whole one: a show just
// over one turn long would play as often as one of twice its length.
func TestTurnsByLengthHoldWithLongTurns(t *testing.T) {
	candidates := rotationShows(map[string]int{"eleven": 11, "twenty": 20})
	rotation := mustRotation(t, Rotation{Balance: BalanceByLength, EpisodesPerTurn: 10})
	timeline, _, _ := RebuildRotation(rotationRule(RuleOrderingShuffleShows), rotation, candidates, nil, Progress{}, scheduleNow, WindowAt(scheduleNow))
	count := map[string]int{}
	for _, c := range played(timeline[:600], candidates) {
		count[c.ItemID]++
	}
	if ratio := float64(count["twenty"]) / float64(count["eleven"]); ratio < 1.5 {
		t.Fatalf("20 episodes play %.2f times as often as 11, want about 1.8: %v", ratio, count)
	}
}

func TestShuffleDrawsANewOrderEachRound(t *testing.T) {
	candidates := rotationMovies(1, 40)
	timeline, _, _ := RebuildRotation(rotationRule(RuleOrderingShuffle), mustRotation(t, Rotation{}), candidates, nil, Progress{}, scheduleNow, WindowAt(scheduleNow))
	files := make([]int, len(timeline))
	for i := range timeline {
		files[i] = timeline[i].FileID
	}
	first, second := files[:40], files[40:80]
	if slices.Equal(first, second) {
		t.Fatal("the second round repeats the first one's order")
	}
	for _, round := range [][]int{first, second} {
		sorted := slices.Clone(round)
		slices.Sort(sorted)
		if len(slices.Compact(sorted)) != 40 {
			t.Fatal("a round does not play every movie once")
		}
	}
	for i := 1; i < len(files); i++ {
		if files[i] == files[i-1] {
			t.Fatalf("movie %d follows itself", files[i])
		}
	}
}

// With a few files the draws of two rounds often meet in the middle.
func TestNoMovieFollowsItselfInASmallShuffle(t *testing.T) {
	for count := 2; count <= 5; count++ {
		candidates := rotationMovies(1, count)
		for seed := range int64(40) {
			rule := rotationRule([]RuleOrdering{RuleOrderingShuffle, RuleOrderingShuffleShows}[seed%2])
			rule.Seed = seed
			timeline, _, _ := RebuildRotation(rule, mustRotation(t, Rotation{}), candidates, nil, Progress{}, scheduleNow, WindowAt(scheduleNow))
			for i := 1; i < len(timeline); i++ {
				if timeline[i].FileID == timeline[i-1].FileID {
					t.Fatalf("%s, %d movies, seed %d: movie %d follows itself", rule.Ordering, count, seed, timeline[i].FileID)
				}
			}
		}
	}
}

// A draw goes by the file, so new versions of the movies draw a new order: it
// goes on after the movie on air and does not play it again at once. There are
// enough movies here that none closes one round and opens the next.
func TestNoMovieFollowsItselfWhenVersionsChange(t *testing.T) {
	for _, tc := range []struct {
		name     string
		ordering RuleOrdering
		balance  string
		shows    map[string]int
	}{
		{"shuffle", RuleOrderingShuffle, "", nil},
		{"by length", RuleOrderingShuffleShows, BalanceByLength, map[string]int{"a": 3}},
		{"equal turns", RuleOrderingShuffleShows, BalanceEqual, map[string]int{"a": 9, "b": 9}},
	} {
		for seed := range int64(200) {
			rule, rotation := rotationRule(tc.ordering), mustRotation(t, Rotation{Balance: tc.balance})
			rule.Seed = seed
			before := append(rotationShows(tc.shows), rotationMovies(100, 30)...)
			later := scheduleNow.Add(time.Duration(5+seed%20) * time.Hour)
			stored, progress, _ := RebuildRotation(rule, rotation, before, nil, Progress{}, scheduleNow, WindowAt(scheduleNow))
			if seed%2 == 0 { // the movie on air was counted by an earlier build
				stored, progress, _ = RebuildRotation(rule, rotation, before, stored, progress, later, WindowAt(later))
			}
			after := slices.Clone(before)
			for i := range after {
				after[i].FileID, after[i].Aired = after[i].FileID+1000, []int{after[i].FileID}
			}
			timeline, _, _ := RebuildRotation(rule, rotation, after, stored, progress, later, WindowAt(later))
			last := ""
			for i, c := range played(timeline, append(before, after...)) {
				if c.IsEpisode() {
					continue
				}
				if !timeline[i].StartAt.After(later) {
					last = c.ItemID
					continue
				}
				if c.ItemID == last {
					t.Errorf("%s, seed %d: %s plays again as the next movie", tc.name, seed, last)
				}
				break
			}
		}
	}
}

// A two-part story is one turn, so it does not count as two by length.
func TestTurnsByLengthCountAStoryOnce(t *testing.T) {
	candidates := rotationShows(map[string]int{"parts": 2, "single": 2})
	for i := range candidates {
		if candidates[i].ItemID == "parts" {
			candidates[i].Subtitle = fmt.Sprintf("The Storm (Part %d)", i+1)
		}
	}
	timeline, _, _ := RebuildRotation(rotationRule(RuleOrderingShuffleShows), mustRotation(t, Rotation{Balance: BalanceByLength}), candidates, nil, Progress{}, scheduleNow, WindowAt(scheduleNow))
	count := map[string]int{}
	for _, c := range played(timeline[:80], candidates) {
		count[c.ItemID]++
	}
	if count["parts"] != 40 || count["single"] != 40 {
		t.Fatalf("20 rounds play %v, want 40 of each", count)
	}
}

// A server whose clock is behind builds after one that counted the slot
// starting between the two clocks.
func TestASlowerClockPassesOverNoEpisode(t *testing.T) {
	candidates := rotationShows(map[string]int{"show": 40})
	rule, rotation := rotationRule(RuleOrderingShuffleShows), mustRotation(t, Rotation{})
	whole, progress, _ := RebuildRotation(rule, rotation, candidates, nil, Progress{}, scheduleNow, WindowAt(scheduleNow))
	starts := whole[1].StartAt
	stored, progress, _ := RebuildRotation(rule, rotation, candidates, whole, progress, starts.Add(2*time.Second), WindowAt(starts))
	stored, _, _ = RebuildRotation(rule, rotation, candidates, stored, progress, starts.Add(-2*time.Second), WindowAt(starts))
	if !slices.Equal(stored[:20], whole[:20]) {
		t.Fatalf("the slower server lays out %v, want %v", stored[:3], whole[:3])
	}
}

// A slot the other server counted is given up when the rule no longer plays
// its file: nothing is left to label it with, should it have to be stored again.
func TestASlowerClockDropsACountedSlotTheRuleLeftOut(t *testing.T) {
	candidates := rotationShows(map[string]int{"a": 40, "b": 40})
	rule, rotation := rotationRule(RuleOrderingShuffleShows), mustRotation(t, Rotation{})
	whole, _, _ := RebuildRotation(rule, rotation, candidates, nil, Progress{}, scheduleNow, WindowAt(scheduleNow))
	starts := whole[1].StartAt
	stored, progress, _ := RebuildRotation(rule, rotation, candidates, whole, Progress{}, starts.Add(2*time.Second), WindowAt(starts))
	left := played(whole[1:2], candidates)[0].ItemID
	kept := slices.DeleteFunc(slices.Clone(candidates), func(c Candidate) bool { return c.ItemID == left })
	// The file on air has gone missing, so its slot is not handed in.
	after, _, _ := RebuildRotation(rule, rotation, kept, stored[1:], progress, starts.Add(-2*time.Second), WindowAt(starts))
	for _, slot := range after {
		if !slices.ContainsFunc(kept, func(c Candidate) bool { return c.FileID == slot.FileID }) {
			t.Fatalf("the slot at %v plays file %d, which the rule left out", slot.StartAt, slot.FileID)
		}
	}
	// So is one that the rule now plays from another version.
	others := slices.Clone(candidates)
	for i := range others {
		others[i].FileID, others[i].Aired = others[i].FileID+1000, []int{others[i].FileID}
	}
	after, _, _ = RebuildRotation(rule, rotation, others, stored[1:], progress, starts.Add(-2*time.Second), WindowAt(starts))
	for _, slot := range after {
		if slot.FileID <= 1000 {
			t.Fatalf("the slot at %v plays file %d, whose place another version took", slot.StartAt, slot.FileID)
		}
	}
}

// With no slot left, after a restore or days without a build, the rounds go
// on from the last one counted rather than from the first.
func TestRoundsGoOnWithoutStoredSlots(t *testing.T) {
	candidates := rotationMovies(1, 40)
	rule, rotation := rotationRule(RuleOrderingShuffle), mustRotation(t, Rotation{})
	whole, _, _ := RebuildRotation(rule, rotation, candidates, nil, Progress{}, scheduleNow, WindowAt(scheduleNow))
	now := whole[50].StartAt
	_, progress, _ := RebuildRotation(rule, rotation, candidates, whole, Progress{}, now, WindowAt(now))
	later := now.Add(30 * 24 * time.Hour)
	after, _, _ := RebuildRotation(rule, rotation, candidates, nil, progress, later, WindowAt(later))
	for i := range 40 {
		if after[i].FileID != whole[51+i].FileID {
			t.Fatalf("slot %d plays %d, want %d", i, after[i].FileID, whole[51+i].FileID)
		}
	}
}

// A run that goes on from what has aired, hour by hour and over the days in
// which slots are forgotten, gives the timeline one run gives.
func TestRotationGoesOnFromWhatAired(t *testing.T) {
	candidates := append(rotationShows(map[string]int{"a": 300, "b": 45, "c": 7}), rotationMovies(1000, 9)...)
	candidates[2].Subtitle, candidates[3].Subtitle = "The Siege (1)", "The Siege (2)"
	for _, test := range []struct {
		ordering RuleOrdering
		rotation Rotation
	}{
		{RuleOrderingShuffle, Rotation{}},
		{RuleOrderingShuffleShows, Rotation{EpisodesPerTurn: 3, Start: StartRandom}},
		{RuleOrderingShuffleShows, Rotation{Balance: BalanceByLength, EpisodesPerTurn: 2}},
	} {
		rule, rotation := rotationRule(test.ordering), mustRotation(t, test.rotation)
		whole, _, _ := RebuildRotation(rule, rotation, candidates, nil, Progress{}, scheduleNow, WindowAt(scheduleNow))
		stored, progress := whole, Progress{}
		for now := scheduleNow; now.Before(scheduleNow.Add(12 * 24 * time.Hour)); now = now.Add(61 * time.Minute) {
			stored, progress, _ = RebuildRotation(rule, rotation, candidates, stored, progress, now, WindowAt(now))
			progress = parseProgress(mustJSON(t, progress)) // as it is stored
		}
		at := slices.IndexFunc(whole, func(s Slot) bool { return s.StartAt.Equal(stored[0].StartAt) })
		if at < 0 || !slices.EqualFunc(whole[at:], stored[:len(whole)-at], sameSlot) {
			t.Fatalf("%s %+v: runs in steps and one run disagree", test.ordering, test.rotation)
		}
	}
}

func TestShowsKeepTheirPlaceWhenTheRuleOrLibraryChanges(t *testing.T) {
	candidates := rotationShows(map[string]int{"a": 100, "b": 100, "c": 100})
	rule, rotation := rotationRule(RuleOrderingShuffleShows), mustRotation(t, Rotation{})
	stored, progress, _ := RebuildRotation(rule, rotation, candidates, nil, Progress{}, scheduleNow, WindowAt(scheduleNow))
	// Five days on, further than slots are kept.
	now := scheduleNow
	for range 5 * 24 {
		now = now.Add(time.Hour)
		stored, progress, _ = RebuildRotation(rule, rotation, candidates, stored, progress, now, WindowAt(now))
	}
	was := map[string]int{}
	for id, place := range progress.Shows {
		was[id] = (*place.Season-1)*10 + *place.Episode
	}
	// A new seed, longer turns, a show gone, one new, and c's last file replaced.
	rule.Seed, rotation.EpisodesPerTurn = 99, 2
	changed := rotationShows(map[string]int{"b": 100, "c": 100, "d": 20})
	for i := range changed {
		changed[i].FileID += 5000
	}
	after, _, _ := RebuildRotation(rule, rotation, changed, stored, progress, now, WindowAt(now))
	first := map[string]int{}
	for i, c := range played(after, changed) {
		if after[i].StartAt.After(now) && c.FileID != 0 && first[c.ItemID] == 0 {
			first[c.ItemID] = absolute(c)
		}
	}
	if first["b"] != was["b"]+1 || first["c"] != was["c"]+1 || first["d"] != 1 {
		t.Fatalf("shows go on at %v after %v", first, was)
	}
}

func TestPartsOfAStoryPlayTogether(t *testing.T) {
	candidates := rotationShows(map[string]int{"a": 20, "b": 20, "c": 20})
	candidates[4].Subtitle, candidates[5].Subtitle = "The Siege, Part One", "The Siege, Part Two"
	for _, ordering := range []RuleOrdering{RuleOrderingShuffle, RuleOrderingShuffleShows} {
		timeline, _, _ := RebuildRotation(rotationRule(ordering), mustRotation(t, Rotation{}), candidates, nil, Progress{}, scheduleNow, WindowAt(scheduleNow))
		seen := 0
		for i, slot := range timeline[:len(timeline)-1] {
			if slot.FileID == candidates[4].FileID {
				seen++
				if timeline[i+1].FileID != candidates[5].FileID {
					t.Fatalf("%s: part one is followed by file %d", ordering, timeline[i+1].FileID)
				}
			}
		}
		if seen == 0 {
			t.Fatalf("%s: part one never plays", ordering)
		}
	}
}

func TestRandomStartGoesOnInOrder(t *testing.T) {
	shows := map[string]int{}
	for i := range 12 {
		shows[fmt.Sprintf("show-%02d", i)] = 100
	}
	candidates := rotationShows(shows)
	timeline, _, _ := RebuildRotation(rotationRule(RuleOrderingShuffleShows), mustRotation(t, Rotation{Start: StartRandom}), candidates, nil, Progress{}, scheduleNow, WindowAt(scheduleNow))
	last, late := map[string]int{}, 0
	for _, c := range played(timeline, candidates) {
		if before, ok := last[c.ItemID]; !ok {
			if absolute(c) > 10 {
				late++
			}
		} else if absolute(c) != before%100+1 {
			t.Fatalf("%s plays %d after %d", c.ItemID, absolute(c), before)
		}
		last[c.ItemID] = absolute(c)
	}
	if late < 6 {
		t.Fatalf("only %d of 12 shows start past their first season", late)
	}
}

// The largest channel a rule can make is laid out in well under a build's time.
func BenchmarkRotationOfALargeLibrary(b *testing.B) {
	candidates := append(rotationShows(map[string]int{"a": 5000, "b": 5000}), rotationMovies(100000, 40000)...)
	for i := range candidates {
		candidates[i].Duration = time.Minute
	}
	rotation, _ := Rotation{}.normalized()
	for b.Loop() {
		RebuildRotation(rotationRule(RuleOrderingShuffleShows), rotation, candidates, nil, Progress{}, scheduleNow, WindowAt(scheduleNow))
	}
}
