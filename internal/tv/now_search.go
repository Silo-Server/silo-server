package tv

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"unique"
	"unsafe"
	"weak"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/tv/programkind"
)

// A search also finds a channel by the title of what it has on air. What every channel of a base has on air is read
// in one statement into a snapshot the base keeps, shared by every profile
// of the base as its search index is; each profile then keeps of what the
// snapshot finds only the programs it may see now, by the rules its guide
// and On Now apply (admitsSlot). A channel found by its name or number
// ranks before one found by its program alone.

const (
	// nowWindow is how often at most a base's snapshot of what is on air
	// is brought up to date. Only the channels whose program has ended, or
	// whose next has begun, since it was read are read again.
	nowWindow = 30 * time.Second
	// nowFullEvery is how often a snapshot is read whole all the same, and
	// nowFullAfterCue how soon after a TV cue at the soonest: a guide
	// refresh can change a program on air without its times changing.
	nowFullEvery    = 10 * time.Minute
	nowFullAfterCue = 2 * time.Minute
	// nowWait is the longest a search waits for a base's first snapshot.
	// Past it the search answers by names alone, and the read goes on.
	nowWait = 100 * time.Millisecond
	// nowKindWait is the longest a list kept to a kind of program waits for
	// it: such a list has nothing to answer by without it.
	nowKindWait = 5 * time.Second
	// programReadTimeout bounds one read of the programs a search looks
	// through, on air or coming up, whose request does not wait for it.
	programReadTimeout = time.Minute
	// nowTitleBytes is how much of a program's title a snapshot keeps to
	// show, cut between characters, and searchTitleBytes how much of its
	// folded copies: most titles are far shorter, and a search pasted from a
	// long one still finds it.
	nowTitleBytes    = 200
	searchTitleBytes = 160
)

// onAirRow is one channel's program on air and the start of its next, as
// onAir reads them; a channel with neither has no program.
type onAirRow struct {
	Place   int32
	ID      *string
	Title   *string
	Rating  *string
	Origin  *string
	FileID  *int64
	StartAt *time.Time
	EndAt   *time.Time
	NextAt  *time.Time
	// What says the program's kind (Program.Kind).
	Season, Episode *int
	Categories      []string
	InferredKind    *string
}

// onAir reads, for each of channelIDs (by place), the last program to start
// at or before at and the start of the first one after at: two bounded
// walks of the (channel_id, start_at) index a channel.
func (r *Repository) onAir(ctx context.Context, channelIDs []string, at time.Time) ([]onAirRow, error) {
	return queryAll(ctx, r.db, scanOnAir, `
		SELECT (c.place - 1)::int, p.id, p.title, p.rating, p.origin, p.file_id, p.start_at, p.end_at, n.start_at,
			p.season_number, p.episode_number, p.categories, p.inferred_kind
		FROM unnest($1::text[]) WITH ORDINALITY AS c (id, place)
		LEFT JOIN LATERAL (
			SELECT id, title, rating, origin, file_id, start_at, end_at, season_number, episode_number, categories, inferred_kind FROM tv_epg_programs
			WHERE channel_id = c.id AND start_at <= $2 AND origin <> 'placeholder' ORDER BY start_at DESC LIMIT 1) p ON true
		LEFT JOIN LATERAL (
			SELECT start_at FROM tv_epg_programs
			WHERE channel_id = c.id AND start_at > $2 AND origin <> 'placeholder' ORDER BY start_at LIMIT 1) n ON true`, textArray(channelIDs), at)
}

func scanOnAir(row pgx.CollectableRow) (onAirRow, error) {
	var out onAirRow
	err := row.Scan(&out.Place, &out.ID, &out.Title, &out.Rating, &out.Origin, &out.FileID, &out.StartAt, &out.EndAt, &out.NextAt,
		&out.Season, &out.Episode, &out.Categories, &out.InferredKind)
	return out, err
}

// nowEntry is what one channel has on air in a snapshot. origin is empty
// when it has nothing a search looks at: no program, or a placeholder,
// which names the channel. start and end are Unix microseconds, preserving
// the precision of the stored times. change is when it next changes (its program
// ends or the next begins), as Unix seconds; 0 is not before the next
// whole read.
type nowEntry struct {
	id, title, rating  string
	origin             ProgramOrigin
	file               int64
	start, end, change int64
	// stated is the kind the guide's categories say, inferred the one a guide
	// refresh worked out, and numbered a program with a season or an episode
	// number. kindOn weighs them against the channel as it is when it is
	// asked: an administrator's choice there counts at once.
	stated, inferred programkind.Kind
	numbered         bool
}

// kindOn is what the program on air is on channel, as Program.Kind says it.
func (e *nowEntry) kindOn(channel *Channel) programkind.Kind {
	if e.origin == "" {
		return ""
	}
	p := Program{Origin: e.origin, InferredKind: e.inferred}
	if e.stated != "" {
		p.Categories = []string{string(e.stated)}
	}
	if e.numbered {
		p.EpisodeNumber = new(int)
	}
	kind, _ := p.Kind(*channel)
	return kind
}

// entryOf is the entry of a row read at at.
func entryOf(row onAirRow, at time.Time) nowEntry {
	var e nowEntry
	if row.EndAt != nil && row.EndAt.After(at) {
		e.change = row.EndAt.Unix()
		if row.Origin != nil && ProgramOrigin(*row.Origin) != ProgramOriginPlaceholder && row.Title != nil {
			e.program(row)
		}
	}
	if row.NextAt != nil && (e.change == 0 || row.NextAt.Unix() < e.change) {
		e.change = row.NextAt.Unix()
	}
	return e
}

// program sets what e says of the program on air in row.
func (e *nowEntry) program(row onAirRow) {
	e.stated, e.numbered = programkind.OfText(row.Categories...), row.Season != nil || row.Episode != nil
	if row.InferredKind != nil {
		// One string a kind, not one a program.
		e.inferred = unique.Make(programkind.Kind(*row.InferredKind)).Value()
	}
	if row.ID != nil {
		e.id = *row.ID
	}
	e.title, e.origin, e.end = cutBytes(*row.Title, nowTitleBytes), ProgramOrigin(*row.Origin), row.EndAt.UnixMicro()
	e.start = row.StartAt.UnixMicro()
	if row.Rating != nil {
		e.rating = *row.Rating
	}
	if row.FileID != nil {
		e.file = *row.FileID
	}
}

// nowSnapshot is what each channel of a base has on air: read at at, and
// read whole last at full, when cues TV cues had come (Projector.guideCues).
type nowSnapshot struct {
	at, full time.Time
	cues     uint64
	// base is the base it was read for: a snapshot of the same base reads
	// its next by place, one of another by channel id. It is weak: the last
	// snapshot outlives its base, and must not keep the base's channels and
	// indexes alive once the cache lets the base go.
	base weak.Pointer[lineupBase]
	// ids are the base's channels, by place, as entries are.
	ids     []string
	entries []nowEntry
	// index holds the titles folded and without accents, by place, as a
	// base's search index holds names (lineupSearch).
	index *lineupSearch
	bytes int64
}

// newNowSnapshot lays out entries, by place of ids.
func newNowSnapshot(base *lineupBase, at, full time.Time, ids []string, entries []nowEntry) *nowSnapshot {
	n := len(ids)
	s := &nowSnapshot{base: weak.Make(base), at: at, full: full, ids: ids, entries: entries, index: newLineupSearch()}
	ratings := map[string]string{}
	titles := make([]string, n)
	held := 0
	for place := range entries {
		e := &entries[place]
		if e.origin == "" {
			continue // its title, if any, is not searched
		}
		titles[place] = e.title
		if r, ok := ratings[e.rating]; ok {
			e.rating = r
		} else {
			ratings[e.rating] = e.rating
		}
		held += len(e.title) + len(e.id)
	}
	s.bytes = int64(held + n*(16+int(unsafe.Sizeof(nowEntry{}))) + s.index.buildTitles(titles))
	return s
}

// due reports the places whose entry is due to be read again at at: those
// prev does not hold (by channel id) and those whose program has ended, or
// next begun, since; all of them when prev is nil. It returns the entries
// prev holds for the rest.
func due(prev *nowSnapshot, ids []string, at time.Time) ([]nowEntry, []int32) {
	entries := make([]nowEntry, len(ids))
	if prev == nil {
		all := make([]int32, len(ids))
		for place := range all {
			all[place] = int32(place)
		}
		return entries, all
	}
	var held func(place int) (nowEntry, bool)
	if len(prev.ids) == len(ids) && (len(ids) == 0 || &prev.ids[0] == &ids[0]) {
		held = func(place int) (nowEntry, bool) { return prev.entries[place], true }
	} else {
		byID := make(map[string]int32, len(prev.ids))
		for place, id := range prev.ids {
			byID[id] = int32(place)
		}
		held = func(place int) (nowEntry, bool) {
			old, ok := byID[ids[place]]
			if !ok {
				return nowEntry{}, false
			}
			return prev.entries[old], true
		}
	}
	now := at.Unix()
	var places []int32
	for place := range ids {
		e, ok := held(place)
		if !ok || e.change != 0 && e.change <= now {
			places = append(places, int32(place))
			continue
		}
		entries[place] = e
	}
	return entries, places
}

// onAt reports that place's program is still on air at at.
func (s *nowSnapshot) onAt(place int32, at time.Time) bool {
	e := &s.entries[place]
	return e.origin != "" && at.UnixMicro() >= e.start && at.UnixMicro() < e.end
}

// titleRanking returns the places whose program title holds every word of
// search and whose channel the search does not find by its name, call sign
// or number (names, the base's index): those whose title holds it as typed
// first, then those that hold it only with accents aside, each in lineup
// order. One ranking is kept per search in the snapshot, as a base keeps its
// name rankings; kept reports that the snapshot holds more than it did.
func (s *nowSnapshot) titleRanking(search channelSearch, key string, names *lineupSearch) (places []int32, kept bool) {
	return s.index.rankedBy(search, key, 2, func(i int32) int {
		if search.rank(names, i) != noMatch {
			return noMatch
		}
		typed, ok := search.titleHolds(s.index, i)
		switch {
		case !ok:
			return noMatch
		case typed:
			return 0
		}
		return 1
	})
}

// titleHolds reports whether place i of an index of titles holds every word
// of the search, and whether it does with its accents as typed.
func (search channelSearch) titleHolds(index *lineupSearch, i int32) (typed, ok bool) {
	text, _ := index.entry(i)
	plainText, _ := index.plainEntry(i)
	if len(text) == 0 {
		return false, false
	}
	typed = true
	for k, word := range search.words {
		switch {
		case bytes.Contains(text, word):
		case bytes.Contains(plainText, search.plainWords[k]):
			typed = false
		default:
			return false, false
		}
	}
	return typed, true
}

// nowHolder is a base's snapshot of what is on air, and the read of the
// next one in flight.
type nowHolder struct {
	mu       sync.Mutex
	snap     *nowSnapshot
	building chan struct{}
	// held is snap, read without mu to count what it holds in the base's
	// cost (cost) and to give its rankings their room (lineupCache.evictLocked).
	held atomic.Pointer[nowSnapshot]
}

// cost is what the snapshot holds, with the rankings of program titles its
// searches kept.
func (h *nowHolder) cost() int64 {
	snap := h.held.Load()
	if snap == nil {
		return 0
	}
	return snap.bytes + snap.index.recentBytes.Load()
}

// rankings is the snapshot's index of program titles, whose kept rankings
// the cache gives room and takes back as it does the base's name rankings;
// nil when there is no snapshot.
func (h *nowHolder) rankings() *lineupSearch {
	if snap := h.held.Load(); snap != nil {
		return snap.index
	}
	return nil
}

// keep holds snap in place of the snapshot held, its rankings with the
// room the cache gave the last one's. The caller holds h.mu.
func (h *nowHolder) keep(snap *nowSnapshot) {
	if h.snap != nil {
		snap.index.room.Store(h.snap.index.room.Load())
	}
	h.snap = snap
	h.held.Store(snap)
}

// onAirAt returns base's snapshot of what is on air for at, or nil when the
// base has none yet and its first is not read within wait. A snapshot
// past its window is used as it is while the next is read in the background,
// so a search never waits for a read but the base's first. The next is read
// from the one held, or for a new base from the last one the projector read
// (by channel id): only what is due is read again, and the whole once
// nowFullEvery has passed, or nowFullAfterCue after a TV cue.
func (p *Projector) onAirAt(ctx context.Context, base *lineupBase, at time.Time, wait time.Duration) (*nowSnapshot, error) {
	h := &base.now
	h.mu.Lock()
	snap := h.snap
	// A new base reads its first from the last snapshot read, so that
	// snapshot's whole read is due as the base's own would be: a base can
	// serve a single search before the cache lets it go.
	from := snap
	if from == nil {
		from = p.lastNow.Load()
	}
	full := from == nil
	if from != nil && !at.Before(from.full) {
		full = at.Sub(from.full) >= nowFullEvery || p.guideCues.Load() != from.cues && at.Sub(from.full) >= nowFullAfterCue
	}
	// A cursor can ask about an older instant. Never roll the shared
	// snapshot back. onAt checks both ends of each airing and the cursor
	// detects any membership lost when an old slot fell out of the index.
	if snap != nil && (at.Before(snap.at) || !full && at.Sub(snap.at) < nowWindow) {
		h.mu.Unlock()
		return snap, nil
	}
	if h.building == nil {
		prev := from
		if full {
			prev = nil
		}
		h.building = make(chan struct{})
		go p.readOnAir(context.WithoutCancel(ctx), base, prev, at, h.building)
	}
	building := h.building
	h.mu.Unlock()
	if snap != nil {
		return snap, nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, nil
	case <-building:
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.snap, nil
}

// readOnAir reads base's snapshot for at from prev and keeps it, then tells
// those who wait. A read that fails keeps the snapshot held, if any, and
// the next search tries again. A whole read (prev nil) answers the cues
// that came before it began.
func (p *Projector) readOnAir(ctx context.Context, base *lineupBase, prev *nowSnapshot, at time.Time, done chan struct{}) {
	h := &base.now
	defer close(done)
	ctx, cancel := context.WithTimeout(ctx, programReadTimeout)
	defer cancel()
	var ids []string
	if prev != nil && prev.base == weak.Make(base) {
		ids = prev.ids // the same base: its entries go by place
	} else {
		ids = make([]string, len(base.channels))
		for place := range base.channels {
			ids[place] = base.channels[place].ID
		}
	}
	entries, places := due(prev, ids, at)
	full, cues := at, p.guideCues.Load()
	if prev != nil {
		full, cues = prev.full, prev.cues
	}
	var snap *nowSnapshot
	if len(places) > 0 {
		probe := make([]string, len(places))
		for k, place := range places {
			probe[k] = ids[place]
		}
		rows, err := p.repo.onAir(ctx, probe, at)
		if err != nil {
			slog.WarnContext(ctx, "the TV programs on air could not be read for search", "component", "tv", "error", err)
			h.mu.Lock()
			h.building = nil
			h.mu.Unlock()
			return
		}
		for _, row := range rows {
			entries[places[row.Place]] = entryOf(row, at)
		}
	}
	snap = newNowSnapshot(base, at, full, ids, entries)
	snap.cues = cues
	h.mu.Lock()
	if h.snap == nil || snap.at.After(h.snap.at) {
		h.keep(snap)
	}
	h.building = nil
	h.mu.Unlock()
	if base.shared {
		p.lastNow.Store(snap)
	}
	base.grown()
}

// nowMatches is what a search finds by program for one profile at one
// instant: the places of its list found by their program alone, in rank
// order, each one the profile may see now, and their titles; then, of soon,
// those found by a program that is coming up.
type nowMatches struct {
	snap     *nowSnapshot
	places   []int32
	soon     *upcomingSnapshot
	upcoming []upcomingMatch
}

// withKind returns l with the places whose program on air at at is of kind,
// for a list kept to it (ChannelQuery.Kind); l itself when kind is "". Only
// programs the profile may see now count, as for a search.
func (p *Projector) withKind(ctx context.Context, l lineup, kind programkind.Kind, at time.Time) (lineup, error) {
	if kind == "" || l.base == nil {
		return l, nil
	}
	l.kind = &kindMatches{bits: make([]uint64, (len(l.base.channels)+63)/64)}
	if l.listedLen() == 0 {
		return l, nil
	}
	snap, err := p.onAirAt(ctx, l.base, at, nowKindWait)
	if err != nil {
		return lineup{}, err
	}
	if snap == nil {
		l.kind.partial = true
		return l, nil
	}
	var found []int32
	for place := range snap.entries {
		if snap.entries[place].kindOn(&l.base.channels[place]) == kind {
			found = append(found, int32(place))
		}
	}
	playable, err := p.playableNow(ctx, l, snap, found)
	if err != nil {
		return lineup{}, err
	}
	for _, place := range l.matchesNow(snap, found, at, playable).places {
		l.kind.bits[place/64] |= 1 << (place % 64)
	}
	return l, nil
}

// kindMatches are the places whose program on air is of the kind asked for.
type kindMatches struct {
	bits []uint64
	// partial says what is on air was not read in time: nothing is marked.
	partial bool
}

// playableNow reads which files of the scheduled programs on air at places
// the profile may play.
func (p *Projector) playableNow(ctx context.Context, l lineup, snap *nowSnapshot, places []int32) (map[int]playableFile, error) {
	var fileIDs []int
	for _, place := range places {
		if file := snap.entries[place].file; file != 0 && l.sees(place) {
			fileIDs = append(fileIDs, int(file))
		}
	}
	if len(fileIDs) == 0 {
		return map[int]playableFile{}, nil
	}
	slices.Sort(fileIDs)
	return p.repo.playableFileIDs(ctx, l.viewer.filter, slices.Compact(fileIDs))
}

// withNow returns l with what query's search finds by program for its
// profile at at; l itself when query searches nothing. Scheduled programs are
// kept only when the profile may play their file (playableFileIDs), read for
// those the search found.
func (p *Projector) withNow(ctx context.Context, l lineup, query ChannelQuery, at time.Time) (lineup, error) {
	if query.Manage {
		return l, nil
	}
	if query.wantsPersonal() && len(l.viewer.personal) > 0 && (SearchKey(query.Search) != "" || query.Kind != "") {
		matches, err := p.repo.personalMatches(ctx, l.viewer, query, at)
		if err != nil {
			return lineup{}, err
		}
		l.personalMatches = matches
	}
	if query.PersonalOnly {
		return l, nil
	}
	l, err := p.withKind(ctx, l, query.Kind, at)
	if err != nil {
		return l, err
	}
	search, searched, err := readSearch(query.Search)
	if err != nil || !searched || l.listedLen() == 0 {
		return l, err
	}
	// Asked for first, so that its first read runs while what is on air is
	// waited for; both within one nowWait.
	deadline := time.Now().Add(nowWait)
	soon, reading := p.upcomingAt(ctx, at)
	snap, err := p.onAirAt(ctx, l.base, at, nowWait)
	if err != nil || snap == nil {
		return l, err
	}
	found, kept := snap.titleRanking(search, SearchKey(query.Search), l.base.searchIndex())
	if kept {
		l.base.grown()
	}
	playable, err := p.playableNow(ctx, l, snap, found)
	if err != nil {
		return lineup{}, err
	}
	l.now = l.matchesNow(snap, found, at, playable)
	if soon == nil {
		if err := waitUntil(ctx, reading, deadline); err != nil {
			return lineup{}, err
		}
		if soon, _ = p.upcomingAt(ctx, at); soon == nil {
			// Not read yet: the answer says it is partial.
			return l, nil
		}
	}
	onAir := make(map[int32]struct{}, len(l.now.places))
	for _, place := range l.now.places {
		onAir[place] = struct{}{}
	}
	if l.now.upcoming, err = p.matchesUpcoming(ctx, l, soon, search, SearchKey(query.Search), at, onAir); err != nil {
		return lineup{}, err
	}
	l.now.soon = soon
	return l, nil
}

// waitUntil waits for done, at most until deadline.
func waitUntil(ctx context.Context, done <-chan struct{}, deadline time.Time) error {
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
	case <-done:
	}
	return nil
}

// matchesNow keeps, of the places found by program, those the profile sees
// whose program is still on air at at and that it may see by the rules its
// guide and On Now apply (admitsSlot), playable holding the scheduled files
// it may play.
func (l lineup) matchesNow(snap *nowSnapshot, found []int32, at time.Time, playable map[int]playableFile) *nowMatches {
	matches := &nowMatches{snap: snap}
	for _, place := range found {
		if !l.sees(place) || !snap.onAt(place, at) {
			continue
		}
		channel := &l.base.channels[place]
		_, granted := l.granted[channel.ID]
		e := &snap.entries[place]
		slot := Program{Origin: e.origin, Rating: e.rating}
		if e.file != 0 {
			id := int(e.file)
			slot.FileID = &id
		}
		if l.viewer.admitsSlot(*channel, granted, slot, playable) {
			matches.places = append(matches.places, place)
		}
	}
	return matches
}
