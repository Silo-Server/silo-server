package tv

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// A search also finds a channel by the title of a program that starts
// within UpcomingWindow. The titles of every channel's programs over that
// time are read into one snapshot that every profile searches, one with a
// lineup of its own too: lineups come and go every few seconds, and none
// takes it along. Each profile then keeps of what it finds only the programs
// it may see, on the channels it is listed, by the rules of its guide
// (admitsSlot). Such a channel ranks after those found by name and by what
// is on air, the one whose program starts soonest first.
//
// A guide repeats its titles, so the snapshot keeps each once, with its
// folded text, and a program as a few numbers: about 40 bytes. It is read
// when a search first asks for it, again as what is on air is read whole
// (nowFullEvery, nowFullAfterCue), and let go when no search has asked for
// upcomingIdle.
//
// It counts against the budget of the lineup cache, which gives it a share
// (lineupCache.upcomingRoom). When the programs of the whole window do not
// fit, it holds those of the hours before: half the time, and half again,
// until they do.

const (
	// UpcomingWindow is how far ahead a search looks for a program.
	UpcomingWindow = 24 * time.Hour
	// upcomingMargin is how much further a snapshot is read, so that it
	// still reaches the window's end when the next is due; and how much
	// before its instant, for a cursor of a read that began earlier.
	upcomingMargin = nowFullEvery + 5*time.Minute
	upcomingIdle   = 15 * time.Minute
	// upcomingShortest is the shortest time ahead worth keeping programs of
	// when the cache has no room for those of the whole window: with less,
	// a search finds none that is coming up.
	upcomingShortest = 30 * time.Minute
	// maxUpcomingFiles bounds the scheduled files one search asks access
	// for: the soonest of those its titles name.
	maxUpcomingFiles = 5000
)

// upcomingEntry is one program of a snapshot. id is its id as a UUID, which
// every program id the server makes is; one that is not is in
// upcomingSnapshot.otherIDs, by entry.
type upcomingEntry struct {
	start    int64 // Unix microseconds
	channel  int32 // in ids
	file     int32 // in files, less one; 0 for none
	duration uint32
	rating   uint16
	origin   uint8
	id       uuid.UUID
}

// upcomingOrigins are the origins an entry can have, by its number.
var upcomingOrigins = [...]ProgramOrigin{ProgramOriginXMLTV, ProgramOriginScheduled}

// upcomingSnapshot is the programs that start from at-upcomingMargin to
// at+window+upcomingMargin on the channels ids, as they were at at, when
// cues TV cues had come: every channel a lineup can have then, live ones only
// when live channels are offered.
type upcomingSnapshot struct {
	serial  uint64
	at      time.Time
	window  time.Duration // UpcomingWindow, or what the budget has room for
	cues    uint64
	offered bool
	ids     []string
	// titles are the distinct titles, to show; index holds them folded, by
	// the same place, and keeps recent searches' rankings of them. entries
	// are the programs by title: those of titles[i] are
	// entries[ends[i-1]:ends[i]].
	titles   []string
	index    *lineupSearch
	ends     []int32
	entries  []upcomingEntry
	ratings  []string
	files    []int64
	otherIDs map[int32]string
	bytes    int64
}

func (s *upcomingSnapshot) of(title int32) (from, to int32) {
	if title > 0 {
		from = s.ends[title-1]
	}
	return from, s.ends[title]
}

// titleOf is the title of an entry, to show.
func (s *upcomingSnapshot) titleOf(entry int32) string {
	k, _ := slices.BinarySearch(s.ends, entry+1)
	return s.titles[k]
}

func (s *upcomingSnapshot) programID(entry int32) string {
	if id, ok := s.otherIDs[entry]; ok {
		return id
	}
	return s.entries[entry].id.String()
}

func (e *upcomingEntry) startAt() time.Time { return time.UnixMicro(e.start).UTC() }
func (e *upcomingEntry) endAt() time.Time {
	return time.UnixMicro(e.start).Add(time.Duration(e.duration) * time.Millisecond).UTC()
}

// errUpcomingOverRoom ends a read of more programs than there is room for.
var errUpcomingOverRoom = errors.New("tv: more programs are coming up than the lineup cache has room for")

// readUpcoming reads the snapshot at at, of live channels too when they are
// offered, in at most room bytes: the programs of window, or of the longest
// half of it, or half of that, that fits.
func (r *Repository) readUpcoming(ctx context.Context, offered bool, at time.Time, window time.Duration, room int64) (*upcomingSnapshot, error) {
	channelIDs, err := queryAll(ctx, r.db, pgx.RowTo[string], `
		SELECT c.id FROM tv_channels c JOIN tv_sources s ON s.id = c.source_id
		WHERE c.enabled AND c.present AND s.enabled AND ($1 OR s.id = '`+ScheduledSourceID+`') ORDER BY c.id`, offered)
	if err != nil {
		return nil, err
	}
	b := newUpcomingBuilder(channelIDs, at)
	for ; window >= upcomingShortest; window /= 2 {
		err := r.readUpcomingPrograms(ctx, b, window, room)
		if err == nil {
			break
		}
		if !errors.Is(err, errUpcomingOverRoom) {
			return nil, err
		}
		b = newUpcomingBuilder(channelIDs, at)
	}
	if window < upcomingShortest {
		b, window = newUpcomingBuilder(nil, at), 0
	}
	s := b.snapshot()
	s.offered, s.window = offered, window
	return s, nil
}

// readUpcomingPrograms reads the programs of window into b: a bounded walk
// of the (channel_id, start_at) index a channel. It answers
// errUpcomingOverRoom once they hold more than room.
func (r *Repository) readUpcomingPrograms(ctx context.Context, b *upcomingBuilder, window time.Duration, room int64) error {
	//nolint:rowserrcheck // pgx.ForEachRow answers the rows' error
	rows, err := r.db.Query(ctx, `
		SELECT (c.place - 1)::int, p.id, p.title, p.rating, p.origin, COALESCE(p.file_id, 0), p.start_at, p.end_at
		FROM unnest($1::text[]) WITH ORDINALITY AS c (id, place)
		CROSS JOIN LATERAL (
			SELECT id, title, rating, origin, file_id, start_at, end_at FROM tv_epg_programs
			WHERE channel_id = c.id AND start_at > $2 AND start_at < $3 AND origin <> 'placeholder' AND title <> '') p`,
		textArray(b.s.ids), b.s.at.Add(-upcomingMargin), b.s.at.Add(window+upcomingMargin))
	if err != nil {
		return storeError(err)
	}
	var (
		channel                   int32
		id, title, rating, origin string
		file                      int64
		start, end                time.Time
	)
	_, err = pgx.ForEachRow(rows, []any{&channel, &id, &title, &rating, &origin, &file, &start, &end}, func() error {
		b.add(channel, id, title, rating, ProgramOrigin(origin), file, start, end)
		if b.held > room {
			return errUpcomingOverRoom
		}
		return nil
	})
	if err == nil || errors.Is(err, errUpcomingOverRoom) {
		return err
	}
	return storeError(err)
}

// upcomingBuilder collects a snapshot's programs as they are read.
type upcomingBuilder struct {
	s       *upcomingSnapshot
	title   map[string]int32
	rating  map[string]uint16
	titleOf []int32 // by entry, in the order read
	held    int64   // about what the snapshot will hold
}

func newUpcomingBuilder(ids []string, at time.Time) *upcomingBuilder {
	b := &upcomingBuilder{s: &upcomingSnapshot{at: at, ids: ids, ratings: []string{""}, otherIDs: map[int32]string{}},
		title: map[string]int32{}, rating: map[string]uint16{"": 0}}
	for _, id := range ids {
		b.held += int64(len(id)) + 16
	}
	return b
}

// What a snapshot holds a program in, one with an id that is no UUID beside
// that, and a title beside three times its text: to show, folded, and
// without accents (buildTitles).
const (
	upcomingEntryBytes   = int64(unsafe.Sizeof(upcomingEntry{}))
	upcomingOtherIDBytes = 96
	upcomingTitleBytes   = 36
)

func (b *upcomingBuilder) add(channel int32, id, title, rating string, origin ProgramOrigin, file int64, start, end time.Time) {
	number := slices.Index(upcomingOrigins[:], origin)
	if number < 0 {
		return
	}
	title = cutBytes(title, nowTitleBytes)
	k, ok := b.title[title]
	if !ok {
		k = int32(len(b.s.titles)) //nolint:gosec // far fewer titles than 2^31
		b.title[title], b.s.titles = k, append(b.s.titles, title)
		b.held += upcomingTitleBytes + 3*int64(len(title))
	}
	rated, ok := b.rating[rating]
	if !ok {
		if len(b.s.ratings) > math.MaxUint16 {
			// No guide has so many ratings: a program with one more is left
			// out, never shown as unrated.
			return
		}
		rated = uint16(len(b.s.ratings)) //nolint:gosec // bounded above
		b.rating[rating], b.s.ratings = rated, append(b.s.ratings, rating)
	}
	e := upcomingEntry{start: start.UnixMicro(), channel: channel, rating: rated, origin: uint8(number), //nolint:gosec // one of two
		duration: uint32(min(max(end.Sub(start).Milliseconds(), 0), math.MaxUint32))}
	if file != 0 {
		b.s.files = append(b.s.files, file)
		b.held += 8
		e.file = int32(len(b.s.files)) //nolint:gosec // a scheduled slot each
	}
	parsed, err := uuid.Parse(id)
	if err != nil || parsed.String() != id {
		b.s.otherIDs[int32(len(b.s.entries))] = id //nolint:gosec // far below 2^31 programs
		b.held += upcomingOtherIDBytes
	}
	e.id = parsed
	b.held += upcomingEntryBytes
	b.s.entries, b.titleOf = append(b.s.entries, e), append(b.titleOf, k)
}

// upcomingSerials numbers the snapshots of the process.
var upcomingSerials atomic.Uint64

// snapshot lays the programs out by title and folds the titles.
func (b *upcomingBuilder) snapshot() *upcomingSnapshot {
	s := b.s
	s.serial = upcomingSerials.Add(1)
	n := len(s.titles)
	s.ends = make([]int32, n)
	for _, k := range b.titleOf {
		s.ends[k]++
	}
	next := make([]int32, n)
	for k, total := 0, int32(0); k < n; k++ {
		next[k] = total
		total += s.ends[k]
		s.ends[k] = total
	}
	entries, others := make([]upcomingEntry, len(s.entries)), make(map[int32]string, len(s.otherIDs))
	for i, k := range b.titleOf {
		at := next[k]
		next[k]++
		entries[at] = s.entries[i]
		if id, ok := s.otherIDs[int32(i)]; ok {
			others[at] = id
		}
	}
	s.entries, s.otherIDs = entries, others
	s.index = newLineupSearch()
	held := s.index.buildTitles(s.titles)
	for _, title := range s.titles {
		held += len(title) + 16
	}
	s.titles, s.files, s.ratings = slices.Clip(s.titles), slices.Clip(s.files), slices.Clip(s.ratings)
	for _, id := range s.ids {
		held += len(id) + 16
	}
	s.bytes = int64(held+4*n+8*len(s.files)) + upcomingEntryBytes*int64(len(entries)) + upcomingOtherIDBytes*int64(len(others))
	return s
}

// buildTitles fills an index with titles in place of names, and answers how
// many bytes it holds.
func (s *lineupSearch) buildTitles(titles []string) int {
	n := len(titles)
	text, plain := make([]byte, 0, 24*n), make([]byte, 0, 24*n)
	s.ends, s.plainEnds, s.numberEnds = make([]int32, n), make([]int32, n), make([]int32, n)
	for k, title := range titles {
		if title != "" {
			folded := cutBytes(searchFold(title), searchTitleBytes)
			text = append(append(append(text, folded...), 0), 1)
			plain = append(append(append(plain, withoutAccents(folded)...), 0), 1)
		}
		s.ends[k] = int32(len(text))       //nolint:gosec // titles are cut, far below 2^31
		s.plainEnds[k] = int32(len(plain)) //nolint:gosec // as above
	}
	s.text, s.plain = slices.Clip(text), slices.Clip(plain)
	return cap(s.text) + cap(s.plain) + 12*n
}

// upcomingHolder keeps a snapshot, the read of the next one in flight, and
// when a search last asked for it.
type upcomingHolder struct {
	mu       sync.Mutex
	building chan struct{}
	// cut is how much of UpcomingWindow the last snapshot left out.
	cut  time.Duration
	used time.Time
	idle *time.Timer
	// held is the snapshot, read without mu to count it (cost).
	held atomic.Pointer[upcomingSnapshot]
}

func (h *upcomingHolder) cost() int64 {
	if h == nil {
		return 0
	}
	if s := h.held.Load(); s != nil {
		return s.bytes + s.index.recentBytes.Load()
	}
	return 0
}

// letGo drops the snapshot, if it holds any program: the next search reads
// another, within the room there is then. One that holds none costs nothing,
// and stays to answer that there was no room.
func (h *upcomingHolder) letGo() bool {
	if h.cost() == 0 {
		return false
	}
	h.held.Store(nil)
	return true
}

// rankings are the rankings of titles recent searches kept, nil when no
// snapshot is held.
func (h *upcomingHolder) rankings() *lineupSearch {
	if h != nil {
		if s := h.held.Load(); s != nil {
			return s.index
		}
	}
	return nil
}

// upcomingAt returns the snapshot a search at at reads, nil when there is
// none yet, and what is closed once a read under way has ended, nil when
// none is. A snapshot that is due is used as it is while the next is read.
func (p *Projector) upcomingAt(ctx context.Context, at time.Time) (*upcomingSnapshot, <-chan struct{}) {
	h, offered := &p.upcoming, liveChannelsOffered(ctx)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.keepAwakeLocked(p.now())
	snap := h.held.Load()
	if snap != nil && snap.offered != offered {
		// Of the lineup before the switch.
		snap = nil
	}
	due := snap == nil || at.Sub(snap.at) >= nowFullEvery || p.guideCues.Load() != snap.cues && at.Sub(snap.at) >= nowFullAfterCue
	if due && h.building == nil {
		h.building = make(chan struct{})
		go p.readUpcomingInto(context.WithoutCancel(ctx), offered, at, h.building)
	}
	return snap, h.building
}

// keepAwakeLocked notes a search at now, and has the snapshot let go once
// none has come for upcomingIdle.
func (h *upcomingHolder) keepAwakeLocked(now time.Time) {
	h.used = now
	if h.idle == nil {
		h.idle = time.AfterFunc(upcomingIdle, func() { h.sleep(now) })
	}
}

// sleep lets the snapshot go when no search has come since since, and looks
// again later otherwise.
func (h *upcomingHolder) sleep(since time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.used.After(since) {
		used := h.used
		h.idle = time.AfterFunc(upcomingIdle, func() { h.sleep(used) })
		return
	}
	h.idle = nil
	h.held.Store(nil)
}

// readUpcomingInto reads the snapshot at at. A read that fails keeps the one
// held, and the next search tries again.
func (p *Projector) readUpcomingInto(ctx context.Context, offered bool, at time.Time, done chan struct{}) {
	defer close(done)
	ctx, cancel := context.WithTimeout(ctx, programReadTimeout)
	defer cancel()
	h, cues, room := &p.upcoming, p.guideCues.Load(), int64(math.MaxInt64)
	if p.cache != nil {
		room = p.cache.upcomingRoom()
	}
	h.mu.Lock()
	last := UpcomingWindow - h.cut
	window := max(last, upcomingShortest)
	if held := h.held.Load(); held != nil && held.bytes < room/3 {
		// What was cut short may fit further ahead now.
		window = min(2*window, UpcomingWindow)
	}
	h.mu.Unlock()
	snap, err := p.repo.readUpcoming(ctx, offered, at, window, room)
	if err != nil {
		slog.WarnContext(ctx, "the TV programs coming up could not be read for search", "component", "tv", "error", err)
	} else if snap.window != last && snap.window < UpcomingWindow {
		slog.WarnContext(ctx, "the TV lineup cache budget has no room for the programs of a whole day; search finds those of fewer hours ahead; raise tv.lineup_cache_mib",
			"component", "tv", "hours", snap.window.Hours(), "room_mib", room>>20)
	}
	h.mu.Lock()
	h.building = nil
	if err == nil {
		snap.cues, h.cut = cues, UpcomingWindow-snap.window
		h.held.Store(snap)
	}
	h.mu.Unlock()
	p.TrimLineupCache() // counts it
}

// upcomingPlaces is where a snapshot's channels are in a base, -1 for one
// that is not: worked out once a base and snapshot.
type upcomingPlaces struct {
	serial uint64
	places []int32
}

func (b *lineupBase) placesOf(s *upcomingSnapshot) []int32 {
	if known := b.upcomingPlaces.Load(); known != nil && known.serial == s.serial {
		return known.places
	}
	places := make([]int32, len(s.ids))
	for i, id := range s.ids {
		place, ok := b.index[id]
		if !ok {
			place = -1
		}
		places[i] = place
	}
	b.upcomingPlaces.Store(&upcomingPlaces{serial: s.serial, places: places})
	return places
}

// upcomingMatch is a channel a search finds by a program it has coming up:
// the soonest the profile may see.
type upcomingMatch struct{ place, entry int32 }

// matchesUpcoming finds, for the lineup's profile at at, the channels with a
// program that starts after at and within UpcomingWindow, whose title holds
// every word of search, and that found does not name already: soonest first,
// then in lineup order.
func (p *Projector) matchesUpcoming(ctx context.Context, l lineup, s *upcomingSnapshot, search channelSearch, key string, at time.Time,
	found map[int32]struct{}) ([]upcomingMatch, error) {
	titles, kept := s.titleRanking(search, key)
	if kept {
		p.TrimLineupCache() // counts it
	}
	names, places := l.base.searchIndex(), l.base.placesOf(s)
	from, to := at.UnixMicro(), at.Add(UpcomingWindow).UnixMicro()
	// named keeps whether a channel's name answers the search, asked once.
	named := map[int32]bool{}
	// candidate is the place of an entry the search may show.
	candidate := func(e *upcomingEntry) (int32, bool) {
		place := places[e.channel]
		if place < 0 || e.start <= from || e.start > to || !l.lists(place) {
			return 0, false
		}
		if _, on := found[place]; on {
			return 0, false
		}
		byName, asked := named[place]
		if !asked {
			byName = search.rank(names, place) != noMatch
			named[place] = byName
		}
		return place, !byName
	}
	playable, err := p.upcomingPlayable(ctx, l, s, titles, candidate)
	if err != nil {
		return nil, err
	}
	best := map[int32]int32{}
	for _, title := range titles {
		first, end := s.of(title)
		for k := first; k < end; k++ {
			e := &s.entries[k]
			place, ok := candidate(e)
			if !ok {
				continue
			}
			if had, known := best[place]; known && s.entries[had].start <= e.start {
				continue
			}
			channel := &l.base.channels[place]
			_, granted := l.granted[channel.ID]
			slot := Program{Origin: upcomingOrigins[e.origin], Rating: s.ratings[e.rating]}
			if e.file != 0 {
				slot.FileID = new(int(s.files[e.file-1]))
			}
			if l.viewer.admitsSlot(*channel, granted, slot, playable) {
				best[place] = k
			}
		}
	}
	matches := make([]upcomingMatch, 0, len(best))
	for place, entry := range best {
		matches = append(matches, upcomingMatch{place: place, entry: entry})
	}
	slices.SortFunc(matches, func(a, b upcomingMatch) int {
		return cmp.Or(cmp.Compare(s.entries[a.entry].start, s.entries[b.entry].start), cmp.Compare(a.place, b.place))
	})
	return matches, nil
}

// upcomingPlayable is which of the scheduled files the matched titles name
// the profile may play, of the maxUpcomingFiles that start soonest.
func (p *Projector) upcomingPlayable(ctx context.Context, l lineup, s *upcomingSnapshot, titles []int32,
	candidate func(*upcomingEntry) (int32, bool)) (map[int]playableFile, error) {
	if len(s.files) == 0 {
		return nil, nil //nolint:nilnil // no scheduled program is coming up: nothing to ask
	}
	var scheduled []int32
	for _, title := range titles {
		first, end := s.of(title)
		for k := first; k < end; k++ {
			if s.entries[k].file != 0 {
				if _, ok := candidate(&s.entries[k]); ok {
					scheduled = append(scheduled, k)
				}
			}
		}
	}
	if len(scheduled) == 0 {
		return nil, nil //nolint:nilnil // as above
	}
	slices.SortFunc(scheduled, func(a, b int32) int { return cmp.Compare(s.entries[a].start, s.entries[b].start) })
	files := make([]int, 0, min(len(scheduled), maxUpcomingFiles))
	for _, k := range scheduled[:cap(files)] {
		files = append(files, int(s.files[s.entries[k].file-1]))
	}
	slices.Sort(files)
	return p.repo.playableFileIDs(ctx, l.viewer.filter, slices.Compact(files))
}

// titleRanking returns the titles that hold every word of search, accents
// aside; kept reports that the snapshot holds more than it did.
func (s *upcomingSnapshot) titleRanking(search channelSearch, key string) (titles []int32, kept bool) {
	return s.index.rankedBy(search, key, 1, func(k int32) int {
		if _, ok := search.titleHolds(s.index, k); ok {
			return 0
		}
		return noMatch
	})
}
