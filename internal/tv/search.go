package tv

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"math/bits"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// Search and positions in a profile's channel lists.
//
// Every list a profile reads (all its listed channels, a collection, a
// group, its favorites, a search) is a sequence of places in its base, kept
// to what the profile lists, so nothing outside what it lists can be found,
// counted or opened at. A search reads the base's index, built the first
// time one is asked for and shared by every profile of the base; so is a
// search's ranking, which no profile's rules change. A page copies only its
// own channels.

const (
	// MaxSearchWords is how many words of a search are read; those after
	// them narrow nothing.
	MaxSearchWords = 8
	// MaxSearchRunes bounds a search's text.
	MaxSearchRunes = 200
	// searchFieldBytes is how much of a channel's name and of its call sign
	// the search index keeps, cut between characters: it bounds the
	// index's memory at about 340 bytes a channel whatever the names are
	// (each field twice, as typed and accents aside), about 70 for most.
	searchFieldBytes = 64
)

// ListPosition says where a page of a channel list opens. The zero value
// opens it at the start.
type ListPosition struct {
	// Offset is where the page starts or, with Backward, where the page
	// before it ends. An Offset at or past the list's end is an empty page
	// there.
	Offset   int
	Backward bool
	// Around opens the page with this channel near its middle: the page
	// starts limit/2 before it, and no later than where a full last page
	// starts. A channel not in the list is ErrNotFound, however it is not.
	Around string
	// FromNumber opens the page at the first channel whose number is this
	// number or after it in lineup order: one with a number below it is
	// before, one with no number after. It needs the list in lineup order,
	// so it cannot be asked with a collection or a search; past the last
	// channel the page is the list's last.
	FromNumber string
}

// lineupSearch is a base's search index, built on first use and shared by
// every profile of the base.
type lineupSearch struct {
	once sync.Once
	// text holds each channel's name and call sign, folded as searchFold
	// folds them and cut to searchFieldBytes, a zero byte between the two
	// and a one byte after them, one channel after another; ends[i] is
	// where channel i's ends. A search's words hold neither byte
	// (searchFold drops control characters), so a word found in text is
	// found in one field of one channel.
	text []byte
	ends []int32
	// plain is text without accents (withoutAccents), laid out alike;
	// plainEnds[i] is where channel i's ends.
	plain     []byte
	plainEnds []int32
	// numbers holds each channel's number, folded and cut alike, one after
	// another; numberEnds[i] is where channel i's ends.
	numbers    []byte
	numberEnds []int32

	// recent are the latest searches' rankings of the whole base, most
	// recent last, so that the next page of a search, or a page opened
	// around a channel in it, costs only the page. A ranking is the base's
	// and no profile's: a profile's read keeps what it lists of it. They
	// hold at most recentSearches rankings and recentPlaces places together:
	// a few megabytes at most.
	mu     sync.Mutex
	recent []searchResult

	// indexBytes is what the index holds and recentBytes what the rankings
	// kept hold, both counted in the base's cost. room is how many bytes
	// of rankings may be kept: the cache that keeps the base gives them
	// what its budget has left (lineupCache.evictLocked), and they are
	// the first thing it takes back.
	indexBytes, recentBytes, room atomic.Int64
}

// newLineupSearch is a search index not yet built, whose rankings may be
// kept to their own bound until a cache says otherwise.
func newLineupSearch() *lineupSearch {
	s := &lineupSearch{}
	s.room.Store(math.MaxInt64)
	return s
}

// dropRecent lets go every ranking kept.
func (s *lineupSearch) dropRecent() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recent = nil
	s.recentBytes.Store(0)
}

// searchResult is one search's ranking of the base.
type searchResult struct {
	key    string
	places []int32
}

const (
	recentSearches = 8
	recentPlaces   = 1 << 20
)

// searchIndex returns the base's search index, building it the first time.
func (b *lineupBase) searchIndex() *lineupSearch {
	built := false
	b.search.once.Do(func() { b.search.build(b); built = true })
	if built {
		b.grown()
	}
	return b.search
}

func (s *lineupSearch) build(b *lineupBase) {
	s.ends = make([]int32, len(b.channels))
	s.plainEnds = make([]int32, len(b.channels))
	s.numberEnds = make([]int32, len(b.channels))
	text := make([]byte, 0, 24*len(b.channels))
	plain := make([]byte, 0, 24*len(b.channels))
	for i := range b.channels {
		channel := &b.channels[i]
		name := cutBytes(searchFold(channel.Name), searchFieldBytes)
		callsign := cutBytes(searchFold(channel.Callsign), searchFieldBytes)
		text = append(append(append(append(text, name...), 0), callsign...), 1)
		s.ends[i] = int32(len(text)) //nolint:gosec // at most 130 bytes a channel, far below 2^31 for any lineup
		plain = append(append(append(append(plain, withoutAccents(name)...), 0), withoutAccents(callsign)...), 1)
		s.plainEnds[i] = int32(len(plain)) //nolint:gosec // as for ends
		s.numbers = append(s.numbers, cutBytes(searchFold(channel.Number), searchFieldBytes)...)
		s.numberEnds[i] = int32(len(s.numbers)) //nolint:gosec // as for ends
	}
	// What the buffers hold is their capacity, room left by append included.
	s.indexBytes.Store(int64(cap(text) + cap(plain) + cap(s.numbers) + 12*len(b.channels)))
	s.text, s.plain, s.numbers = slices.Clip(text), slices.Clip(plain), slices.Clip(s.numbers)
}

// entry returns channel i's folded name and call sign, and its name.
func (s *lineupSearch) entry(i int32) (text, name []byte) {
	start := int32(0)
	if i > 0 {
		start = s.ends[i-1]
	}
	text = s.text[start : s.ends[i]-1]
	return text, text[:bytes.IndexByte(text, 0)]
}

// plainEntry returns channel i's folded name and call sign without
// accents, and its name.
func (s *lineupSearch) plainEntry(i int32) (text, name []byte) {
	start := int32(0)
	if i > 0 {
		start = s.plainEnds[i-1]
	}
	text = s.plain[start : s.plainEnds[i]-1]
	return text, text[:bytes.IndexByte(text, 0)]
}

// number returns channel i's folded number.
func (s *lineupSearch) number(i int32) []byte {
	start := int32(0)
	if i > 0 {
		start = s.numberEnds[i-1]
	}
	return s.numbers[start:s.numberEnds[i]]
}

// eachHolding calls visit, in lineup order, for every channel whose name or
// call sign holds word, accents aside, or whose number begins with it or
// with plainWord: what a search's first word keeps. It finds the word in
// the whole text at once, not channel by channel.
func (s *lineupSearch) eachHolding(word, plainWord []byte, visit func(int32)) {
	if len(word) == 0 || len(plainWord) == 0 {
		return // an empty word would be in every channel (readSearch keeps none)
	}
	n := len(s.plainEnds)
	found := make([]uint64, (n+63)/64)
	for at, i := 0, 0; i < n; {
		k := bytes.Index(s.plain[at:], plainWord)
		if k < 0 {
			break
		}
		for at += k; int(s.plainEnds[i]) <= at; i++ {
		}
		found[i/64] |= 1 << (i % 64)
		at, i = int(s.plainEnds[i]), i+1
	}
	for i := range n {
		if number := s.number(int32(i)); bytes.HasPrefix(number, word) || bytes.HasPrefix(number, plainWord) {
			found[i/64] |= 1 << (i % 64)
		}
	}
	for w, set := range found {
		for set != 0 {
			low := set & -set
			visit(int32(w*64 + bits.TrailingZeros64(low))) //nolint:gosec // as above
			set ^= low
		}
	}
}

// ranked returns the base's channels the search keeps, by rank and then in
// lineup order. A recent ranking is used again; otherwise the base is
// searched once, through eachHolding, and the ranking kept, one for each
// search however many readers asked for it at once, while the rankings
// kept fit their room. kept reports that the base holds more than it did.
func (s *lineupSearch) ranked(search channelSearch, key string) (places []int32, kept bool) {
	return s.rankedBy(search, key, rankSlots, func(i int32) int { return search.rank(s, i) })
}

// rankedBy is ranked with a rank of its own: rank answers, for a place the
// search's first word is in, its slot below slots or noMatch.
func (s *lineupSearch) rankedBy(search channelSearch, key string, slots int, rank func(int32) int) (places []int32, kept bool) {
	s.mu.Lock()
	for k := len(s.recent) - 1; k >= 0; k-- {
		if result := s.recent[k]; result.key == key {
			s.recent = append(slices.Delete(s.recent, k, k+1), result)
			s.mu.Unlock()
			return result.places, false
		}
	}
	s.mu.Unlock()

	buckets := make([][]int32, slots)
	s.eachHolding(search.words[0], search.plainWords[0], func(i int32) {
		if r := rank(i); r != noMatch {
			buckets[r] = append(buckets[r], i)
		}
	})
	places = slices.Concat(buckets...)

	s.mu.Lock()
	defer s.mu.Unlock()
	// A reader that searched at the same time may have kept the ranking
	// already: it is used, and the one just made let go.
	if k := slices.IndexFunc(s.recent, func(r searchResult) bool { return r.key == key }); k >= 0 {
		result := s.recent[k]
		s.recent = append(slices.Delete(s.recent, k, k+1), result)
		return result.places, false
	}
	s.recent = append(s.recent, searchResult{key: key, places: places})
	held := 0
	for _, result := range s.recent {
		held += len(result.places)
	}
	before := held - len(places)
	room := s.room.Load() / 4
	for len(s.recent) > 0 && (len(s.recent) > 1 && (len(s.recent) > recentSearches || held > recentPlaces) || int64(held) > room) {
		held -= len(s.recent[0].places)
		s.recent = slices.Delete(s.recent, 0, 1)
	}
	s.recentBytes.Store(int64(4 * held))
	return places, held > before
}

// searchFold is how a name, a call sign, a number and a search are compared:
// the text as ViewerGroup reads it, in lower case.
func searchFold(text string) string {
	return strings.ToLower(ViewerGroup(text))
}

// withoutAccents is folded text with the accents of Latin, Greek and
// Cyrillic letters taken off: the combining diacritical marks (U+0300 to
// U+036F) of its canonical decomposition, so "café" reads as "cafe" and
// "Ñ" as "N". The marks of other scripts are part of their letters and stay,
// and so do letters that do not decompose (ß, ø, æ, ł).
func withoutAccents(folded string) string {
	ascii := true
	for i := 0; i < len(folded) && ascii; i++ {
		ascii = folded[i] < utf8.RuneSelf
	}
	if ascii {
		return folded
	}
	decomposed := norm.NFD.String(folded)
	kept := make([]rune, 0, len(decomposed))
	for _, r := range decomposed {
		if r < 0x300 || r > 0x36f {
			kept = append(kept, r)
		}
	}
	return norm.NFC.String(string(kept))
}

// cutBytes cuts s to at most limit bytes, between two characters.
func cutBytes(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit]
}

// channelSearch is a search, read: its words and phrase as typed, folded,
// and without accents.
type channelSearch struct {
	words       [][]byte
	plainWords  [][]byte
	text        []string
	phrase      []byte
	plainPhrase []byte
}

// readSearch reads a search's text. ok is false for text with no words,
// which narrows nothing.
func readSearch(raw string) (search channelSearch, ok bool, err error) {
	if utf8.RuneCountInString(raw) > MaxSearchRunes {
		return channelSearch{}, false, &FieldError{Field: "q", Detail: fmt.Sprintf("at most %d characters", MaxSearchRunes)}
	}
	folded, words := searchWords(raw)
	if len(words) == 0 {
		return channelSearch{}, false, nil
	}
	search.text, search.phrase, search.plainPhrase = words, []byte(folded), []byte(withoutAccents(folded))
	for _, word := range words {
		search.words = append(search.words, []byte(word))
		search.plainWords = append(search.plainWords, []byte(withoutAccents(word)))
	}
	return search, true, nil
}

// Ranks of a channel a search keeps. Within each, a channel that answers
// the search with its accents as typed comes before one that answers it
// only with accents aside (rankSlots).
const (
	rankNumber = iota // the search is one word and the channel's number is it
	rankName          // the channel's name begins with the search
	rankOther         // every word is in the name or call sign, or begins the number
	ranks
)

// rankSlots are the ranks, each as typed and with accents aside.
const rankSlots = 2 * ranks

// noMatch is the rank of a channel the search does not keep.
const noMatch = -1

// fieldFromNumber is the parameter a refused number names.
const fieldFromNumber = "from_number"

// rank is where base channel i comes in the search: its rank slot, or
// noMatch. A channel is kept when every word is in its name or call sign,
// accents aside, or begins its number; it is ranked as typed when the words
// also answer it with their accents, and with accents aside otherwise.
func (s channelSearch) rank(index *lineupSearch, i int32) int {
	text, name := index.entry(i)
	plainText, plainName := index.plainEntry(i)
	number := index.number(i)
	typed := true
	for k, word := range s.words {
		switch {
		case bytes.Contains(text, word) || bytes.HasPrefix(number, word):
		case bytes.Contains(plainText, s.plainWords[k]) || bytes.HasPrefix(number, s.plainWords[k]):
			typed = false
		default:
			return noMatch
		}
	}
	slot := func(rank int, typed bool) int {
		if typed {
			return 2 * rank
		}
		return 2*rank + 1
	}
	switch {
	case len(s.words) == 1 && bytes.Equal(number, s.words[0]):
		return slot(rankNumber, true)
	case len(s.words) == 1 && bytes.Equal(number, s.plainWords[0]):
		return slot(rankNumber, false)
	case bytes.HasPrefix(name, s.phrase):
		return slot(rankName, typed)
	case bytes.HasPrefix(plainName, s.plainPhrase):
		return slot(rankName, false)
	}
	return slot(rankOther, typed)
}

// channelList is what one query lists, before it is cut into a page: a
// sequence of base places in the list's order (the profile's listed
// channels, or those of places), and the filters still to apply to each.
type channelList struct {
	manage, hiddenOnly bool
	l                  lineup
	// all reads the profile's listed channels; otherwise places.
	all     bool
	places  []int32
	ordered bool // places are in lineup order
	// listed keeps only what the profile lists: places taken from the base,
	// which holds what every profile sees.
	listed   bool
	favorite bool
	group    string
	// mode keeps the channels of one mode; empty keeps both.
	mode Mode
	// searched is a search's list: places are what it finds by name, call
	// sign or number, and extra, after them, what it finds by program alone
	// (lineup.now), each a place the profile may see the program of now.
	searched bool
	extra    []int32
	// upcoming, after extra, are those found by a program coming up.
	upcoming []upcomingMatch
	// outside keeps only the channels in no collection the profile is shown
	// (lineup.uncollected), as a bitset of those in one; nil keeps every one.
	outside []uint64
	// kind keeps only the channels it marks (lineup.kind); nil keeps every one.
	kind *kindMatches
}

// listOf reads what query lists. A collection the profile is not shown is
// ErrNotFound; a search that is too long is ErrInvalidInput.
func (l lineup) listOf(query ChannelQuery) (channelList, error) {
	list, err := l.listOfAnyKind(query)
	if query.Kind != "" {
		if list.kind = l.kind; list.kind == nil {
			// Not worked out (withKind): nothing is known to be of the kind.
			list.kind = &kindMatches{bits: make([]uint64, (len(l.base.channels)+63)/64), partial: true}
		}
	}
	return list, err
}

// listOfAnyKind is listOf before the kind of program asked for narrows it.
func (l lineup) listOfAnyKind(query ChannelQuery) (channelList, error) {
	list := channelList{l: l, all: true, ordered: true, mode: query.Mode}
	search, searched, err := readSearch(query.Search)
	if err != nil {
		return channelList{}, err
	}
	if query.Manage {
		list.manage, list.hiddenOnly = true, query.HiddenOnly
		if searched {
			list.all, list.ordered = false, false
			var kept bool
			list.places, kept = l.base.searchIndex().ranked(search, SearchKey(query.Search))
			if kept {
				l.base.grown()
			}
		}
		return list, nil
	}
	collection := -1
	if query.CollectionID != "" {
		if collection = slices.IndexFunc(l.collections, func(c VisibleCollection) bool { return c.ID == query.CollectionID }); collection < 0 {
			return channelList{}, ErrNotFound
		}
	}
	group := ViewerGroup(query.Group)
	if query.Group != "" && group == "" {
		// Text that reads as no group names none.
		return channelList{l: l, places: []int32{}, ordered: true}, nil
	}
	switch {
	case query.Uncollected && !searched:
		// The channels in no collection, in lineup order; the group and
		// favorites asked for narrow them.
		list.all = false
		list.places, _ = l.uncollected()
		list.favorite, list.group = query.FavoritesOnly, group
		return list, nil
	case collection >= 0:
		// The collection's channels the profile lists, in its order.
		list.all, list.ordered = false, false
		list.places = make([]int32, 0, len(l.collections[collection].ChannelIDs))
		for _, id := range l.collections[collection].ChannelIDs {
			if place, ok := l.base.index[id]; ok && l.lists(place) {
				list.places = append(list.places, place)
			}
		}
		list.favorite, list.group = query.FavoritesOnly, group
		if searched {
			// Ranked in the collection's own order, which no shared ranking
			// has: collections are small. Those found by program alone come
			// after, in the order of what the search finds by program.
			index := l.base.searchIndex()
			var buckets [rankSlots][]int32
			for _, place := range list.places {
				if r := search.rank(index, place); r != noMatch {
					buckets[r] = append(buckets[r], place)
				}
			}
			if l.now != nil {
				in := make(map[int32]struct{}, len(list.places))
				for _, place := range list.places {
					in[place] = struct{}{}
				}
				for _, place := range l.now.places {
					if _, ok := in[place]; ok {
						list.extra = append(list.extra, place)
					}
				}
				for _, match := range l.now.upcoming {
					if _, ok := in[match.place]; ok {
						list.upcoming = append(list.upcoming, match)
					}
				}
			}
			list.places, list.searched = slices.Concat(buckets[:]...), true
		}
		return list, nil
	case searched:
		// The base's ranking, kept to what the profile lists and to the
		// group and favorites asked for.
		list.all, list.ordered = false, false
		var kept bool
		if list.places, kept = l.base.searchIndex().ranked(search, SearchKey(query.Search)); kept {
			l.base.grown()
		}
		if l.now != nil {
			list.extra, list.upcoming = l.now.places, l.now.upcoming
		}
		list.listed, list.favorite, list.group, list.searched = !l.listsEvery(), query.FavoritesOnly, group, true
		if query.Uncollected {
			_, list.outside = l.uncollected()
		}
	case group != "":
		list.all, list.places = false, l.base.groupIndex().members[group]
		list.listed, list.favorite = !l.listsEvery(), query.FavoritesOnly
	case query.FavoritesOnly:
		list.all, list.places = false, l.favorites
	case query.Mode == ModeScheduled:
		// The base's own list of them, so a page does not read past every
		// live channel.
		list.all, list.places, list.mode = false, l.base.scheduled, ""
		list.listed = !l.listsEvery()
	}
	return list, nil
}

// size is how many places the list reads before its filters.
func (c channelList) size() int {
	if c.all {
		if c.manage {
			return c.l.seenLen()
		}
		return c.l.listedLen()
	}
	return len(c.places) + len(c.extra) + len(c.upcoming)
}

func (c channelList) at(k int) int32 {
	if c.all {
		if c.manage {
			return c.l.seenAt(k)
		}
		return c.l.listedAt(k)
	}
	if k < len(c.places) {
		return c.places[k]
	}
	if k -= len(c.places); k < len(c.extra) {
		return c.extra[k]
	}
	return c.upcoming[k-len(c.extra)].place
}

// visible is the list's k-th place as the profile sees it, with what a
// search found it by.
func (c channelList) visible(k int) VisibleChannel {
	place := c.at(k)
	channel := c.l.visible(place)
	switch {
	case c.manage && !c.all:
		channel.Match = &SearchMatch{}
	case !c.searched:
	case k < len(c.places):
		channel.Match = &SearchMatch{}
	case k < len(c.places)+len(c.extra):
		e := &c.l.now.snap.entries[place]
		channel.Match = &SearchMatch{Program: true, ProgramID: e.id, ProgramTitle: e.title,
			StartAt: time.UnixMicro(e.start).UTC(), EndAt: time.UnixMicro(e.end).UTC()}
	default:
		soon, match := c.l.now.soon, c.upcoming[k-len(c.places)-len(c.extra)]
		e, title := &soon.entries[match.entry], soon.titleOf(match.entry)
		channel.Match = &SearchMatch{Upcoming: true, ProgramID: soon.programID(match.entry), ProgramTitle: title, StartAt: e.startAt(), EndAt: e.endAt()}
	}
	return channel
}

// plain reports a list that keeps every place it reads, in its own order:
// one that pages, counts and finds by position alone.
func (c channelList) plain() bool {
	return !c.manage && !c.listed && !c.favorite && c.group == "" && c.mode == "" && c.outside == nil && c.kind == nil
}

// keeps reports a base channel the list's filters keep.
func (c channelList) keeps(place int32) bool {
	channel := &c.l.base.channels[place]
	if c.manage {
		_, hidden := c.l.viewer.hiddenChannels[channel.ID]
		return c.l.sees(place) && (!c.hiddenOnly || hidden)
	}
	if c.listed && !c.l.lists(place) || c.group != "" && channel.Group != c.group || c.outside != nil && hasBit(c.outside, place) ||
		c.kind != nil && !hasBit(c.kind.bits, place) ||
		c.mode != "" && channel.isLive() != (c.mode == ModeLive) {
		return false
	}
	if c.favorite {
		_, favorite := c.l.viewer.favorites[channel.ID]
		return favorite
	}
	return true
}

// PageRevision identifies a list and its search results separately: a
// schedule can change without changing the profile's lineup.
type PageRevision struct {
	Lineup string
	Search SearchState
}

// SearchState is empty on an unfiltered list. Partial means that not every
// program was searched, because the first index of what is on air or of what
// is coming up was still loading.
type SearchState struct {
	Revision string
	Partial  bool
}

func (c channelList) searchState() SearchState {
	if !c.searched && c.kind == nil {
		return SearchState{}
	}
	// A given query and lineup revision fix the order of name matches.
	// Hash only program matches in this list's final order. A channel id
	// is part of its digest. Its position in the shared base could change
	// when a channel outside this profile's projection changes.
	h := sha256.New()
	found := c.extra
	if c.kind != nil {
		// What is on air decides every place, not only those found by program.
		found = make([]int32, c.size()-len(c.upcoming))
		for k := range found {
			found[k] = c.at(k)
		}
	}
	for _, place := range found {
		if c.keeps(place) {
			_, _ = h.Write(c.l.base.digests[place][:])
		}
	}
	// A program coming up is hashed with its start, so that one that has
	// begun, or moved, is another result.
	for _, match := range c.upcoming {
		if c.keeps(match.place) {
			_, _ = h.Write(c.l.base.digests[match.place][:])
			_, _ = h.Write(binary.BigEndian.AppendUint64(nil, uint64(c.l.now.soon.entries[match.entry].start))) //nolint:gosec // its bits, hashed
		}
	}
	return SearchState{Revision: hex.EncodeToString(h.Sum(nil)[:16]), Partial: c.kind != nil && c.kind.partial || c.searched && (c.l.now == nil || c.l.now.soon == nil) && c.l.listedLen() != 0}
}

// listedWindow returns the page of query's list that at opens, at most
// limit channels; where in the list it starts; and how many the list
// holds. A list a filter narrows is read once to count it and once to cut
// the page; a list of whole places pages by position alone. Only the page is
// copied.
func (l lineup) listedWindow(query ChannelQuery, at ListPosition, limit int) (page []VisibleChannel, offset, total int, err error) {
	return l.listedPage(query, at, limit, nil)
}

// listedPage also records the search revision for a paged viewer response.
func (l lineup) listedPage(query ChannelQuery, at ListPosition, limit int, search *SearchState) (page []VisibleChannel, offset, total int, err error) {
	if err := CheckList(query, at); err != nil {
		return nil, 0, 0, err
	}
	if l.base == nil {
		return nil, 0, 0, nil
	}
	// Personal channels form a small, separately owned prefix. Count the
	// server list in place and copy only the part of either list on this page.
	private := l.personalPage(query)
	var list channelList
	var countedServer = counted{place: -1}
	privateTarget := -1
	if at.Around != "" {
		privateTarget = slices.IndexFunc(private, func(ch VisibleChannel) bool { return ch.ID == at.Around })
	}
	if !query.PersonalOnly {
		var err error
		list, err = l.listOf(query)
		if err != nil {
			return nil, 0, 0, err
		}
		if search != nil {
			*search = list.searchState()
		}
		target := int32(-1)
		if at.Around != "" && privateTarget < 0 {
			place, ok := l.base.index[at.Around]
			if !ok || !l.sees(place) || !query.Manage && !l.lists(place) {
				return nil, 0, 0, ErrNotInList
			}
			target = place
		}
		countedServer = list.measure(target, at.FromNumber)
	}
	if search != nil && len(private) > 0 && (SearchKey(query.Search) != "" || query.Kind != "") {
		h := sha256.New()
		h.Write([]byte(search.Revision))
		for _, c := range private {
			h.Write([]byte(c.ID))
			if c.Match != nil {
				h.Write([]byte(c.Match.ProgramID))
			}
		}
		search.Revision = hex.EncodeToString(h.Sum(nil)[:16])
	}
	merged := counted{total: len(private) + countedServer.total, place: privateTarget}
	if at.FromNumber != "" && countedServer.total == 0 && len(private) > 0 {
		// With no server results, the whole list is unnumbered. As in
		// atOrAfter, a number opens at the first unnumbered channel.
		merged.place = 0
	} else if privateTarget < 0 && countedServer.place >= 0 {
		merged.place = len(private) + countedServer.place
	}
	offset, end, err := merged.open(at, max(limit, 0))
	if err != nil {
		return nil, 0, 0, err
	}
	if offset >= end {
		return nil, offset, merged.total, nil
	}
	if len(private) == 0 {
		return list.cut(offset, end), offset, merged.total, nil
	}
	if offset < len(private) {
		page = slices.Clone(private[offset:min(end, len(private))])
	}
	if end > len(private) {
		page = append(page, list.cut(max(offset-len(private), 0), end-len(private))...)
	}
	return page, offset, merged.total, nil
}

// counted is a list counted: how many channels it keeps, and where a
// position falls in it (-1 when it falls nowhere).
type counted struct {
	total int
	place int
}

// measure counts the list and finds where target, or the first channel at
// or after fromNumber, comes in it.
func (c channelList) measure(target int32, fromNumber string) counted {
	out := counted{place: -1}
	var number [2]int
	if fromNumber != "" {
		major, minor, _ := channelNumber(fromNumber)
		number = [2]int{major, minor}
	}
	if c.plain() {
		out.total = c.size()
		if target >= 0 {
			out.place = c.find(target)
		} else if fromNumber != "" {
			out.place = sort.Search(c.size(), func(k int) bool { return atOrAfter(&c.l.base.channels[c.at(k)], number) })
		}
		return out
	}
	for k := range c.size() {
		place := c.at(k)
		if !c.keeps(place) {
			continue
		}
		if out.place < 0 && (place == target || fromNumber != "" && atOrAfter(&c.l.base.channels[place], number)) {
			out.place = out.total
		}
		out.total++
	}
	return out
}

// open resolves where a page of at most limit opens: [offset, end).
func (c counted) open(at ListPosition, limit int) (offset, end int, err error) {
	total := c.total
	switch {
	case at.Around != "":
		if c.place < 0 {
			return 0, 0, ErrNotInList
		}
		offset = min(max(c.place-limit/2, 0), total-min(limit, total))
	case at.FromNumber != "":
		offset = c.place
		if offset < 0 || offset >= total {
			offset = total - min(limit, total)
		}
	case at.Backward:
		end = min(max(at.Offset, 0), total)
		return end - min(limit, end), end, nil
	default:
		// An offset at or past the end opens an empty page there: the
		// caller is told where it asked and how long the list is.
		offset = max(at.Offset, 0)
	}
	return offset, offset + min(limit, max(total-offset, 0)), nil
}

// cut copies the list's channels [offset, end) into a page, as the profile
// sees them.
func (c channelList) cut(offset, end int) []VisibleChannel {
	page := make([]VisibleChannel, 0, end-offset)
	if c.plain() {
		for k := offset; k < end; k++ {
			page = append(page, c.visible(k))
		}
		return page
	}
	kept := 0
	for k := 0; k < c.size() && kept < end; k++ {
		if !c.keeps(c.at(k)) {
			continue
		}
		if kept >= offset {
			page = append(page, c.visible(k))
		}
		kept++
	}
	return page
}

// CheckList is the check every list read makes of its search and position
// before it reads the lineup, as a *FieldError naming the parameter: a
// search of more than MaxSearchRunes characters, a
// number that is not a channel number, a number with around, and a number
// in a list not in lineup order (a collection's, a search's).
func CheckList(query ChannelQuery, at ListPosition) error {
	if _, _, err := readSearch(query.Search); err != nil {
		return err
	}
	if query.Uncollected && query.CollectionID != "" {
		return &FieldError{Field: fieldUncollected, Detail: "cannot be sent with collection_id: a collection's channels are in a collection"}
	}
	if at.FromNumber == "" {
		return nil
	}
	if _, _, ok := channelNumber(at.FromNumber); !ok {
		return &FieldError{Field: fieldFromNumber, Detail: "must be a channel number such as 5 or 5.1"}
	}
	switch {
	case at.Around != "":
		return &FieldError{Field: fieldFromNumber, Detail: "cannot be sent with around"}
	case query.CollectionID != "" || SearchKey(query.Search) != "":
		return &FieldError{Field: fieldFromNumber, Detail: "needs lineup order: it cannot be sent with collection_id or q"}
	}
	return nil
}

// fieldUncollected is the parameter ChannelQuery.Uncollected comes in.
const fieldUncollected = "uncollected"

// find is where a base channel comes in a plain list, or -1.
func (c channelList) find(place int32) int {
	switch {
	case c.all:
		return c.l.listedPlace(place)
	case c.ordered:
		if k, ok := slices.BinarySearch(c.places, place); ok {
			return k
		}
		return -1
	}
	if k := slices.Index(c.places, place); k >= 0 {
		return k
	}
	if k := slices.Index(c.extra, place); k >= 0 {
		return len(c.places) + k
	}
	if k := slices.IndexFunc(c.upcoming, func(m upcomingMatch) bool { return m.place == place }); k >= 0 {
		return len(c.places) + len(c.extra) + k
	}
	return -1
}

// atOrAfter reports a channel at or after number in lineup order: numbered
// at or above it, or with no number, which lineup order puts after every
// numbered channel.
func atOrAfter(channel *Channel, number [2]int) bool {
	major, minor, ok := channelNumber(channel.Number)
	return !ok || major > number[0] || major == number[0] && minor >= number[1]
}

// allOfList is a limit that takes the whole of any list.
const allOfList = math.MaxInt32

// ErrNotInList is the answer for a page opened around a channel the list
// does not hold: one the profile does not list, does not see, or that does
// not exist, which are not told apart.
var ErrNotInList = fmt.Errorf("%w: the channel is not in the list", ErrNotFound)

// SearchKey is a search's text as it is compared: its words, folded, one
// space between. Two searches with one key keep the same channels in the
// same order.
func SearchKey(search string) string {
	_, words := searchWords(search)
	return strings.Join(words, " ")
}

// searchWords is a search's words, folded (searchFold), and the text they
// make. A word of combining marks alone is nothing with accents aside: it
// is left out, and a search of such words alone is no search. So is every
// word after the first MaxSearchWords: a title pasted whole still finds its
// program.
func searchWords(raw string) (folded string, words []string) {
	folded = searchFold(raw)
	all := strings.Fields(folded)
	words = slices.DeleteFunc(slices.Clone(all), func(word string) bool { return withoutAccents(word) == "" })
	words = words[:min(len(words), MaxSearchWords)]
	if len(words) < len(all) {
		folded = strings.Join(words, " ")
	}
	return folded, words
}
