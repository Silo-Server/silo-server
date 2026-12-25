package tv

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/tv/programkind"
)

// The admin channel list: every source's channels together, a page at a
// time, filtered, searched, ordered and counted by the server from its
// index of the lineup (admin_index.go). A live source has no bound on its
// channels, so a client reads only the page it shows.

// AdminChannelSort is an order of the admin channel list.
type AdminChannelSort string

const (
	// AdminChannelsOldest is the order channels were created in.
	AdminChannelsOldest AdminChannelSort = "created_at"
	AdminChannelsNewest AdminChannelSort = "-created_at"
	// AdminChannelsByNumber is the lineup's own order (compareKeys), as a
	// viewer's channel list is ordered.
	AdminChannelsByNumber AdminChannelSort = "number"
	// AdminChannelsByName is by name as the lineup compares names
	// (compareNames), then id.
	AdminChannelsByName AdminChannelSort = "name"
)

// The kinds of channel the list can be narrowed to.
const (
	AdminChannelsScheduled = "scheduled"
	AdminChannelsLive      = "live"
)

// AdminChannelFilter narrows the admin channel list. The zero value keeps
// every channel.
type AdminChannelFilter struct {
	// Search keeps the channels a viewer's search of the same text keeps
	// (channelSearch): every word in the name or the call sign, case and
	// accents aside, or at the start of the number.
	Search string
	// Enabled keeps the channels turned on, or off.
	Enabled *bool
	// Kind keeps the scheduled channels or the live ones.
	Kind string
	// SourceID keeps one source's channels.
	SourceID string
	// SourceGroup keeps the channels a live source puts in this group: its
	// text as the source stores it. Without SourceID, of every source that
	// names one so.
	SourceGroup string
	// CollectionID keeps the channels one collection lists; Uncollected
	// those no collection lists. They cannot both be set.
	CollectionID string
	Uncollected  bool
	// HasRule keeps the scheduled channels that have a schedule rule, or
	// those that have none and so nothing to play. A live channel plays its
	// source and is kept by neither.
	HasRule *bool
	// SourceEnabled keeps the live channels whose source is on, or off,
	// whatever their own switch says. A scheduled channel is kept by neither.
	SourceEnabled *bool
	// Available keeps the channels turned on whose source is on too, every
	// scheduled one turned on among them: what is not kept out of every
	// lineup by a switch.
	Available bool
	// SharesNumber keeps those of Available whose number another of them has.
	SharesNumber bool
	// Listed leaves out the live channels their source no longer lists.
	Listed bool
	// Mostly keeps the channels that mostly show programs of this kind
	// (AdminChannels.mostly).
	Mostly programkind.Kind
	// IDs, when set, keeps only the channels named: how a page that holds
	// a list of ids of its own (a collection's draft) reads the rows of the
	// part it shows. At most MaxAdminChannelIDs.
	IDs []string
}

// maxAdminGroupBytes bounds a group a list is narrowed to, as the source
// channel list bounds it.
const maxAdminGroupBytes = 2048

// MaxAdminChannelIDs is how many channels a list may be narrowed to by id.
const MaxAdminChannelIDs = 200

// MaxAdminChannelIDList is how many ids ListIDs answers at most: as many
// channels as a collection holds.
const MaxAdminChannelIDList = 10000

// AdminChannelKey is where a page of the admin channel list ended: the
// members its order reads of the page's last channel.
type AdminChannelKey struct {
	CreatedAt time.Time `json:"c"`
	ID        string    `json:"i"`
	Number    string    `json:"n,omitempty"`
	Name      string    `json:"m,omitempty"`
}

// AdminChannelQuery asks for a page of the admin channel list.
type AdminChannelQuery struct {
	AdminChannelFilter
	Sort  AdminChannelSort
	After *AdminChannelKey
	Limit int
}

// AdminChannelCounts count the list a page is of.
type AdminChannelCounts struct {
	// Matching is how many channels the filter keeps in all.
	Matching int
	// Total and Enabled count the whole lineup, whatever the filter.
	Total, Enabled int
	// Available counts those AdminChannelFilter.Available keeps.
	Available int
}

// AdminChannelPage is a page of the admin channel list. Its counts and its
// rows are of one snapshot of the lineup.
type AdminChannelPage struct {
	Channels []AdminChannel
	More     bool
	// Next is where the page after this one continues, set when More is:
	// the index's own key of the place this page was cut at.
	Next   *AdminChannelKey
	Counts AdminChannelCounts
}

func usableAdminText(s string, limit int) bool {
	return len(s) <= limit && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

// check refuses a filter that cannot be applied, naming its member.
func (f AdminChannelFilter) check() error {
	switch {
	case f.Kind != "" && f.Kind != AdminChannelsScheduled && f.Kind != AdminChannelsLive:
		return &FieldError{Field: "kind", Detail: "scheduled or live"}
	case f.CollectionID != "" && f.Uncollected:
		return &FieldError{Field: "uncollected", Detail: "collection_id and uncollected cannot be sent together"}
	case f.Mostly != "" && (f.Mostly == programkind.None || !slices.Contains(programkind.Choices, f.Mostly)):
		return &FieldError{Field: "mostly", Detail: "not a kind of program"}
	case !usableAdminText(f.SourceID, 64):
		return &FieldError{Field: "source_id", Detail: "not an id"}
	case !usableAdminText(f.SourceGroup, maxAdminGroupBytes):
		return &FieldError{Field: "source_group", Detail: "not a group"}
	case !usableAdminText(f.CollectionID, 64):
		return &FieldError{Field: "collection_id", Detail: "not an id"}
	case len(f.IDs) > MaxAdminChannelIDs:
		return &FieldError{Field: "ids", Detail: fmt.Sprintf("at most %d ids", MaxAdminChannelIDs)}
	}
	for _, id := range f.IDs {
		if id == "" || !usableAdminText(id, 64) {
			return &FieldError{Field: "ids", Detail: "not an id"}
		}
	}
	if !usableAdminText(f.Search, 4*MaxSearchRunes) {
		return &FieldError{Field: "q", Detail: "not text"}
	}
	_, _, err := readSearch(f.Search)
	return err
}

// Whole reports a filter that keeps every channel of the sources it names
// and nothing less: no filter at all, a kind, or one source.
func (f AdminChannelFilter) Whole() bool {
	return SearchKey(f.Search) == "" && f.Enabled == nil && f.SourceGroup == "" && f.CollectionID == "" && !f.Uncollected && f.HasRule == nil && f.SourceEnabled == nil && !f.Available && !f.SharesNumber && f.Mostly == "" && !f.Listed && f.IDs == nil
}

// adminMatch is a filter laid over one index: what a place must be to be
// kept.
type adminMatch struct {
	x       *adminIndex
	filter  AdminChannelFilter
	marks   [][]uint64 // a place is kept only if every one holds it
	without []uint64   // and this one, when set, does not
	// search is the filter's search, read, when it has one.
	search *channelSearch
}

// match lays the filter over the index. The channels with a schedule rule
// are read now: a rule's write publishes no cue that drops the index. So are
// the sources that are on or off, which the index does not hold.
func (a *AdminChannels) match(ctx context.Context, x *adminIndex, filter AdminChannelFilter) (adminMatch, error) {
	if err := filter.check(); err != nil {
		return adminMatch{}, err
	}
	m := adminMatch{x: x, filter: filter}
	n := len(x.base.channels)
	if search, ok, _ := readSearch(filter.Search); ok {
		places, kept := x.base.searchIndex().ranked(search, string(search.phrase))
		if kept {
			// A ranking kept is held by the index: it counts toward the bound.
			x.base.grown()
		}
		m.marks = append(m.marks, bitsOf(places, n))
		m.search = &search
	}
	if filter.CollectionID != "" {
		m.marks = append(m.marks, bitsOf(x.base.members[filter.CollectionID], n))
	}
	if filter.IDs != nil {
		places := make([]int32, 0, len(filter.IDs))
		for _, id := range filter.IDs {
			if place, ok := x.base.index[id]; ok {
				places = append(places, place)
			}
		}
		m.marks = append(m.marks, bitsOf(places, n))
	}
	if filter.Uncollected {
		m.without = x.collected
	}
	if filter.HasRule != nil {
		ruled, err := queryAll(ctx, a.repo.db, pgx.RowTo[string], `SELECT channel_id FROM tv_virtual_rules`)
		if err != nil {
			return adminMatch{}, err
		}
		var places []int32
		for _, id := range ruled {
			if place, ok := x.base.index[id]; ok {
				places = append(places, place)
			}
		}
		bits := bitsOf(places, n)
		if !*filter.HasRule {
			// The scheduled channels with none: every bit turned, and the
			// kind narrowed below.
			for i := range bits {
				bits[i] = ^bits[i]
			}
		}
		m.marks = append(m.marks, bits)
	}
	if filter.SourceEnabled != nil {
		sources, err := queryAll(ctx, a.repo.db, pgx.RowTo[string],
			`SELECT id FROM tv_sources WHERE kind <> 'scheduled' AND enabled = $1`, *filter.SourceEnabled)
		if err != nil {
			return adminMatch{}, err
		}
		var places []int32
		for i := range x.base.channels {
			if slices.Contains(sources, x.base.channels[i].SourceID) {
				places = append(places, int32(i))
			}
		}
		m.marks = append(m.marks, bitsOf(places, n))
	}
	if filter.Mostly != "" {
		kinds, err := a.mostly(ctx, x)
		if err != nil {
			return adminMatch{}, err
		}
		var places []int32
		for place, kind := range kinds {
			if kind == filter.Mostly {
				places = append(places, int32(place))
			}
		}
		m.marks = append(m.marks, bitsOf(places, n))
	}
	if filter.Available || filter.SharesNumber {
		available, err := a.available(ctx, x)
		if err != nil {
			return adminMatch{}, err
		}
		if filter.SharesNumber {
			available = x.sharingNumber(available)
		}
		m.marks = append(m.marks, bitsOf(available, n))
	}
	return m, nil
}

// available is the places of the channels turned on whose source is on. The
// sources' switches are read now, as match reads them.
func (a *AdminChannels) available(ctx context.Context, x *adminIndex) ([]int32, error) {
	off, err := queryAll(ctx, a.repo.db, pgx.RowTo[string], `SELECT id FROM tv_sources WHERE kind <> 'scheduled' AND NOT enabled`)
	if err != nil {
		return nil, err
	}
	places := make([]int32, 0, x.enabled)
	for i := range x.base.channels {
		if c := &x.base.channels[i]; c.Enabled && !slices.Contains(off, c.SourceID) {
			places = append(places, int32(i))
		}
	}
	return places, nil
}

// sharingNumber is those of places whose number another of them has.
func (x *adminIndex) sharingNumber(places []int32) []int32 {
	held := make(map[string]int, len(places))
	for _, place := range places {
		held[x.channel(place).Number]++
	}
	var sharing []int32
	for _, place := range places {
		if number := x.channel(place).Number; number != "" && held[number] > 1 {
			sharing = append(sharing, place)
		}
	}
	return sharing
}

// keepsChannel is the part of the filter a channel's own fields answer. A
// row read from the database is judged by it again, so a channel changed
// since the index was built is never listed under a filter it no longer
// meets.
func (m adminMatch) keepsChannel(c *Channel) bool {
	f := m.filter
	scheduled := c.SourceID == ScheduledSourceID
	switch {
	case f.Enabled != nil && c.Enabled != *f.Enabled,
		f.Kind == AdminChannelsScheduled && !scheduled, f.Kind == AdminChannelsLive && scheduled,
		f.SourceID != "" && c.SourceID != f.SourceID,
		f.SourceGroup != "" && c.SourceGroup != f.SourceGroup,
		// A live channel plays its source: it neither has a rule nor lacks one.
		f.HasRule != nil && !scheduled,
		f.SourceEnabled != nil && scheduled,
		f.Listed && !scheduled && !c.Present:
		return false
	}
	return true
}

// keepsRow judges a row read from the database by every part of the filter
// its own fields answer: what keepsChannel judges, and the search, the
// collection, being in none, having a rule, and its source being on, all of
// which the row carries as stored now. A row the index listed and the database no longer
// agrees on is not shown under the filter.
func (m adminMatch) keepsRow(row *AdminChannel) bool {
	f := m.filter
	switch {
	case !m.keepsChannel(&row.Channel),
		(f.Available || f.SharesNumber) && (!row.Enabled || row.Live != nil && !row.Live.SourceEnabled),
		f.CollectionID != "" && !slices.Contains(row.CollectionIDs, f.CollectionID),
		f.Uncollected && len(row.CollectionIDs) > 0,
		f.HasRule != nil && (row.Rule != nil) != *f.HasRule,
		f.SourceEnabled != nil && (row.Live == nil || row.Live.SourceEnabled != *f.SourceEnabled):
		return false
	}
	if m.search == nil {
		return true
	}
	// The viewers' search, over this one channel.
	places, _ := newLineupBaseOf([]Channel{row.Channel}, nil, nil, false, false).searchIndex().ranked(*m.search, string(m.search.phrase))
	return len(places) > 0
}

func (m adminMatch) keeps(place int32) bool {
	if !m.keepsChannel(m.x.channel(place)) {
		return false
	}
	for _, bits := range m.marks {
		if !hasBit(bits, place) {
			return false
		}
	}
	return m.without == nil || !hasBit(m.without, place)
}

// count is how many channels the filter keeps.
func (m adminMatch) count() int {
	if m.filter.Whole() && m.filter.Kind == "" && m.filter.SourceID == "" {
		return len(m.x.base.channels)
	}
	n := 0
	for place := range m.x.base.channels {
		if m.keeps(int32(place)) {
			n++
		}
	}
	return n
}

// adminOrder is one order of the index: its places, and how a place
// compares with the key a page ended at.
type adminOrder struct {
	places     []int32 // nil for lineup order, where a place is its own rank
	descending bool
	compare    func(c *Channel, key *AdminChannelKey) int
}

func (x *adminIndex) order(by AdminChannelSort) (adminOrder, error) {
	created := func(c *Channel, key *AdminChannelKey) int {
		return cmp.Or(c.CreatedAt.Compare(key.CreatedAt), cmp.Compare(c.ID, key.ID))
	}
	switch by {
	case "", AdminChannelsOldest:
		return adminOrder{places: x.createdOrder(), compare: created}, nil
	case AdminChannelsNewest:
		return adminOrder{places: x.createdOrder(), descending: true, compare: created}, nil
	case AdminChannelsByName:
		return adminOrder{places: x.nameOrder(), compare: func(c *Channel, key *AdminChannelKey) int {
			return cmp.Or(compareNames(*c, Channel{Name: key.Name}), cmp.Compare(c.ID, key.ID))
		}}, nil
	case AdminChannelsByNumber:
		return adminOrder{compare: func(c *Channel, key *AdminChannelKey) int {
			return compareKeys(keyOf(*c, 0), keyOf(Channel{ID: key.ID, Number: key.Number, Name: key.Name}, 0))
		}}, nil
	}
	return adminOrder{}, &FieldError{Field: "sort", Detail: "created_at, -created_at, number or name"}
}

// walk visits the places of the order after the key, in order, until visit
// answers false. A key is a channel's own sort fields and id, not a place:
// a page continues where the last one ended whatever the index has been
// rebuilt to since, with no channel twice and none passed over.
func (o adminOrder) walk(x *adminIndex, after *AdminChannelKey, visit func(place int32) bool) {
	n := len(x.base.channels)
	at := func(i int) int32 {
		if o.places == nil {
			return int32(i) //nolint:gosec // a place in the index, which holds far fewer than 2^31 channels
		}
		return o.places[i]
	}
	if !o.descending {
		start := 0
		if after != nil {
			start = sort.Search(n, func(i int) bool { return o.compare(x.channel(at(i)), after) > 0 })
		}
		for i := start; i < n && visit(at(i)); i++ {
		}
		return
	}
	end := n
	if after != nil {
		end = sort.Search(n, func(i int) bool { return o.compare(x.channel(at(i)), after) >= 0 })
	}
	for i := end - 1; i >= 0 && visit(at(i)); i-- {
	}
}

// Bounds of one read of a page against an index that is behind the database.
const (
	// adminPageSlack is how many more channels than a page needs are read
	// from the database at a time, for the ones that turn out to be gone
	// or changed.
	adminPageSlack = 8
	// adminRefillRounds is how many times a page reads on for channels to
	// take the place of ones that fell away. An index that still has not
	// filled the page is too far behind to walk: it is dropped, built
	// again, and the page answered from the new one.
	adminRefillRounds = 2
)

// keyAt is the key a page that ends at a place continues from: the index's
// own fields of that channel, which are what its order was cut by.
func (x *adminIndex) keyAt(place int32) *AdminChannelKey {
	c := x.channel(place)
	return &AdminChannelKey{CreatedAt: c.CreatedAt, ID: c.ID, Number: c.Number, Name: c.Name}
}

// List returns a page of every source's channels as the query filters and
// orders them, each as GetAdminChannel reads it now, with how many channels
// the filter keeps and how many the lineup has.
func (a *AdminChannels) List(ctx context.Context, query AdminChannelQuery) (AdminChannelPage, error) {
	if query.Limit < 1 {
		return AdminChannelPage{}, &FieldError{Field: "limit", Detail: "at least 1"}
	}
	if key := query.After; key != nil && (!usableAdminText(key.ID, 256) || !usableAdminText(key.Number, 1024) || !usableAdminText(key.Name, 4096)) {
		return AdminChannelPage{}, &FieldError{Field: "cursor", Detail: "not a position in the list"}
	}
	if err := query.check(); err != nil {
		return AdminChannelPage{}, err
	}
	for fresh := false; ; fresh = true {
		x, err := a.index(ctx)
		if err != nil {
			return AdminChannelPage{}, err
		}
		page, behind, err := a.page(ctx, x, query)
		if err != nil {
			return AdminChannelPage{}, err
		}
		// An index too far behind the database to fill a page from is let
		// go and built again, once: the page is then of the new snapshot.
		if !behind || fresh {
			return page, nil
		}
		a.dropIndex(x)
	}
}

// page cuts one page from an index. behind reports that the page could not
// be filled within adminRefillRounds because the channels the index listed
// were gone or no longer met the filter.
func (a *AdminChannels) page(ctx context.Context, x *adminIndex, query AdminChannelQuery) (page AdminChannelPage, behind bool, err error) {
	order, err := x.order(query.Sort)
	if err != nil {
		return AdminChannelPage{}, false, err
	}
	match, err := a.match(ctx, x, query.AdminChannelFilter)
	if err != nil {
		return AdminChannelPage{}, false, err
	}
	page.Counts = AdminChannelCounts{Matching: match.count(), Total: len(x.base.channels), Enabled: x.enabled}
	available, err := a.available(ctx, x)
	if err != nil {
		return AdminChannelPage{}, false, err
	}
	page.Counts.Available = len(available)
	sharing := bitsOf(x.sharingNumber(available), len(x.base.channels))

	// The channels the index lists next, read from the database by id. One
	// deleted since, or changed so that the filter no longer keeps it, is
	// passed over and the walk goes on from where it stopped.
	var (
		places    []int32 // of the rows accepted, beside page.Channels
		last      int32   // the last place the walk considered
		exhausted bool
	)
	after := query.After
	for round := 0; len(page.Channels) <= query.Limit && !exhausted; round++ {
		if round > adminRefillRounds {
			behind = true
			break
		}
		want := query.Limit + 1 - len(page.Channels) + adminPageSlack
		var candidates []int32
		order.walk(x, after, func(place int32) bool {
			if match.keeps(place) {
				candidates = append(candidates, place)
			}
			return len(candidates) < want
		})
		exhausted = len(candidates) < want
		if len(candidates) == 0 {
			break
		}
		ids := make([]string, len(candidates))
		for i, place := range candidates {
			ids[i] = x.channel(place).ID
		}
		rows, err := queryAll(ctx, a.repo.db, scanAdminChannel, adminChannelSelect+` WHERE c.id = ANY($1)`, ids)
		if err != nil {
			return AdminChannelPage{}, false, err
		}
		byID := make(map[string]*AdminChannel, len(rows))
		for i := range rows {
			byID[rows[i].ID] = &rows[i]
		}
		for i, id := range ids {
			if row := byID[id]; row != nil && match.keepsRow(row) {
				row.SharesNumber = hasBit(sharing, candidates[i])
				page.Channels = append(page.Channels, *row)
				places = append(places, candidates[i])
			}
		}
		last = candidates[len(candidates)-1]
		after = x.keyAt(last)
	}
	// The next page continues from the index's key of where this one was
	// cut, never from a row as it reads now: a channel renamed or
	// renumbered since would carry the cursor somewhere else in the order,
	// and pages would repeat or pass over what lies between.
	switch {
	case len(page.Channels) > query.Limit:
		page.Channels, page.More = page.Channels[:query.Limit], true
		page.Next = x.keyAt(places[query.Limit-1])
	case !exhausted:
		// Cut short by the rounds: there is more, from where the walk stopped.
		page.More, page.Next = true, x.keyAt(last)
	}
	// A count the rows contradict is not returned: a first page that is the
	// whole list counts what it lists.
	if query.After == nil && !page.More {
		page.Counts.Matching = len(page.Channels)
	}
	page.Counts.Matching = max(page.Counts.Matching, len(page.Channels))
	return page, behind, nil
}

// ListIDs returns the ids of the channels the filter keeps, in lineup
// order, up to limit of them, with how many it keeps in all: what a page
// that builds a list of its own (a collection's draft) adds when it is
// asked for every channel of a search. No channel row is read: the index
// answers, with the rules of the scheduled channels when HasRule is set.
func (a *AdminChannels) ListIDs(ctx context.Context, filter AdminChannelFilter, limit int) (ids []string, matching int, err error) {
	if limit < 1 || limit > MaxAdminChannelIDList {
		return nil, 0, &FieldError{Field: "limit", Detail: fmt.Sprintf("from 1 to %d", MaxAdminChannelIDList)}
	}
	// Refused before the index is asked for: a filter that cannot be read
	// starts no build.
	if err := filter.check(); err != nil {
		return nil, 0, err
	}
	x, err := a.index(ctx)
	if err != nil {
		return nil, 0, err
	}
	match, err := a.match(ctx, x, filter)
	if err != nil {
		return nil, 0, err
	}
	ids = []string{}
	for place := range x.base.channels {
		if !match.keeps(int32(place)) {
			continue
		}
		matching++
		if len(ids) < limit {
			ids = append(ids, x.base.channels[place].ID)
		}
	}
	return ids, matching, nil
}

// ChannelsDeleteResult says what a delete by filter did: how many channels
// the filter kept, and of those how many are gone and how many are not.
type ChannelsDeleteResult struct{ Matched, Deleted, Failed int }

// Matching is the ids of every channel the filter keeps, of one snapshot.
func (a *AdminChannels) Matching(ctx context.Context, filter AdminChannelFilter) ([]string, error) {
	if err := filter.check(); err != nil {
		return nil, err
	}
	x, err := a.index(ctx)
	if err != nil {
		return nil, err
	}
	match, err := a.match(ctx, x, filter)
	if err != nil {
		return nil, err
	}
	var ids []string
	for place := range x.base.channels {
		if match.keeps(int32(place)) {
			ids = append(ids, x.base.channels[place].ID)
		}
	}
	return ids, nil
}

// MatchingNow is Matching of the channels as they are stored now, not of an
// index another server's write may not have reached yet: for what cannot be
// taken back.
func (a *AdminChannels) MatchingNow(ctx context.Context, filter AdminChannelFilter) ([]string, error) {
	x, err := a.index(ctx)
	if err != nil {
		return nil, err
	}
	a.dropIndex(x)
	return a.Matching(ctx, filter)
}

// StillKept is those of ids whose rows the filter keeps as repo, a
// transaction that holds them, reads them. Whether a channel shares its
// number is not asked again: the first one gone leaves the last alone with it.
func (a *AdminChannels) StillKept(ctx context.Context, repo *Repository, filter AdminChannelFilter, ids []string) ([]string, error) {
	match := adminMatch{filter: filter}
	if search, ok, _ := readSearch(filter.Search); ok {
		match.search = &search
	}
	rows, err := queryAll(ctx, repo.db, scanAdminChannel, adminChannelSelect+` WHERE c.id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	var kept []string
	for i := range rows {
		if match.keepsRow(&rows[i]) {
			kept = append(kept, rows[i].ID)
		}
	}
	slices.Sort(kept)
	return kept, nil
}

// AdminChannelSwitchTarget is the channels of one source a switch by
// filter would change.
type AdminChannelSwitchTarget struct {
	SourceID string
	// IDs are the channels the filter keeps that are not already as asked.
	IDs []string
}

// SwitchTargets says what turning the filter's channels on, or off, would
// do: how many channels the filter keeps, and which of them are not
// already as asked, a source at a time, the scheduled channels first. Both
// are of one snapshot.
func (a *AdminChannels) SwitchTargets(ctx context.Context, filter AdminChannelFilter, enabled bool) (matched int, targets []AdminChannelSwitchTarget, err error) {
	// As ListIDs: a filter that cannot be read starts no build.
	if err := filter.check(); err != nil {
		return 0, nil, err
	}
	x, err := a.index(ctx)
	if err != nil {
		return 0, nil, err
	}
	match, err := a.match(ctx, x, filter)
	if err != nil {
		return 0, nil, err
	}
	bySource := map[string]int{}
	for place := range x.base.channels {
		if !match.keeps(int32(place)) {
			continue
		}
		matched++
		c := x.channel(int32(place))
		if c.Enabled == enabled {
			continue
		}
		at, ok := bySource[c.SourceID]
		if !ok {
			at = len(targets)
			bySource[c.SourceID] = at
			targets = append(targets, AdminChannelSwitchTarget{SourceID: c.SourceID})
		}
		targets[at].IDs = append(targets[at].IDs, c.ID)
	}
	slices.SortFunc(targets, func(a, b AdminChannelSwitchTarget) int {
		// Scheduled first, then the sources by id: one order for every run.
		return cmp.Or(cmp.Compare(b2i(a.SourceID != ScheduledSourceID), b2i(b.SourceID != ScheduledSourceID)), cmp.Compare(a.SourceID, b.SourceID))
	})
	for i := range targets {
		slices.Sort(targets[i].IDs)
	}
	return matched, targets, nil
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// Why a switch by filter left channels as they were.
const (
	// SwitchFailedChanged: another write changed one of the channels while
	// the switch ran, so its batch was not written.
	SwitchFailedChanged = "changed_meanwhile"
	// SwitchFailedSourceGone: the live source was deleted meanwhile.
	SwitchFailedSourceGone = "source_gone"
	// SwitchFailedLiveUnavailable: the server has no live channels part.
	SwitchFailedLiveUnavailable = "live_unavailable"
	// SwitchFailedOutOfTime: the run's time was spent before it reached
	// them. Sending the switch again does the rest.
	SwitchFailedOutOfTime = "out_of_time"
	// SwitchFailedError: the write failed for another reason, which the
	// server's log has.
	SwitchFailedError = "error"
)

// ChannelSwitchFailure is a run of channels a switch by filter did not
// change though it was asked to: the scheduled channels of one batch, or
// channels of one live source.
type ChannelSwitchFailure struct {
	// SourceID is the live source; empty for scheduled channels.
	SourceID string
	Count    int
	Reason   string
}

// ChannelSwitchResult says what a switch by filter did.
type ChannelSwitchResult struct {
	// Matched is how many channels the filter kept; Changed how many of
	// them were turned on or off; Failed how many should have been and
	// were not. The rest already were as asked.
	Matched, Changed, Failed int
	// Unbuilt is how many of the scheduled channels turned on have their
	// timelines left to the background build (WarningScheduleNotBuilt).
	Unbuilt int
	// Failures say which channels were not changed and why.
	Failures []ChannelSwitchFailure
	// Warnings are what the rebuilds of the scheduled channels turned on
	// found, each once.
	Warnings []ScheduleWarning
}
