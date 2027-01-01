package tv

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/Silo-Server/silo-server/internal/access"
)

// A profile's lineup is a view of a base.
//
// The base is what the projection reads of the server, in one snapshot and
// for no one profile: the enabled channels of enabled sources in lineup
// order, every collection and the channels each holds, and the indexes a
// search and the groups read. A view is what one profile makes of it: the
// channels its rules let it see (rules 3 to 5), those it lists, its
// favorites, the collections it is offered and its revision. A view holds
// places in the base, not copies of channels, so a profile that sees and
// lists every channel holds almost nothing of its own.
//
// Adults share one base. A grant or allowance is paired only with a base
// of the generation read with the profile (viewLineup). A child gets a
// base of its own, restricted at the store to its granted collections.
// Favorites and hidden collections decide what the profile lists.

// lineupBase is the server's part of the lineups built on it. It is read
// once and never changed; its indexes are built on first use.
type lineupBase struct {
	// generation identifies the committed writes visible to this read.
	generation string
	// sources is shared by every socket whose profile sees all channels.
	sources map[string]struct{}
	// channels are the channels in lineup order: by number where numbers
	// read as numbers, then by name.
	channels []Channel
	// index is where each channel is in channels, by id.
	index map[string]int32
	// scheduled are the scheduled channels, as places in channels: a few
	// among however many live ones.
	scheduled []int32
	// collections are the collections the base was read with, in the
	// administrator's order.
	collections []Collection
	// members are each collection's channels as places in channels, in the
	// collection's own order (manual, by number or by name), those not in
	// the base left out.
	members map[string][]int32
	// digests are each channel's fields as the lineup revision reads them.
	digests [][revisionDigestBytes]byte
	// groups and search are the base's indexes, built on first use.
	groups *baseGroups
	search *lineupSearch
	// now is what the base's channels have on air (now_search.go).
	now nowHolder
	// upcomingPlaces is where the channels of the snapshot of what is coming
	// up (Projector.upcoming) are in this base.
	upcomingPlaces atomic.Pointer[upcomingPlaces]
	// channelBytes is what its channels hold (channelBytes), counted once.
	channelBytes int
	// shared is false for a base read for one profile alone.
	shared bool
	// grew is called when the base or a view of it holds more than it did:
	// an index built, a search's ranking kept, a profile's groups worked
	// out. The cache that keeps the base sets it, to count them.
	grew atomic.Pointer[func()]
}

// grown tells the cache that keeps the base, if any, that it or a view of
// it holds more than it did.
func (b *lineupBase) grown() {
	if grew := b.grew.Load(); grew != nil {
		(*grew)()
	}
}

// revisionDigestBytes is how much of a channel's digest the revision reads.
const revisionDigestBytes = 16

// newLineupBase lays out what one snapshot read: channels already narrowed
// by rule 2, the collections, and their channels in position order.
func newLineupBase(channels []Channel, collections []Collection, memberships []CollectionChannel, shared bool) *lineupBase {
	return newLineupBaseOf(channels, collections, memberships, shared, true)
}

// newLineupBaseOf is newLineupBase with or without the channels' digests,
// which only a lineup's revision reads: the admin channel index has no
// revision and leaves them out.
func newLineupBaseOf(channels []Channel, collections []Collection, memberships []CollectionChannel, shared, digests bool) *lineupBase {
	b := &lineupBase{collections: collections, groups: &baseGroups{}, search: newLineupSearch(), shared: shared}
	keys := make([]channelKey, len(channels))
	for i := range channels {
		keys[i] = keyOf(channels[i], i)
	}
	slices.SortFunc(keys, compareKeys)
	b.channels = make([]Channel, len(channels))
	b.index = make(map[string]int32, len(channels))
	b.sources = make(map[string]struct{})
	if digests {
		b.digests = make([][revisionDigestBytes]byte, len(channels))
	}
	for place, key := range keys {
		b.channels[place] = channels[key.index]
		b.index[b.channels[place].ID] = int32(place)
		b.sources[b.channels[place].SourceID] = struct{}{}
		if !b.channels[place].isLive() {
			b.scheduled = append(b.scheduled, int32(place))
		}
		if digests {
			b.digests[place] = channelDigest(&b.channels[place])
		}
		b.channelBytes += channelBytes(&b.channels[place])
	}
	b.members = make(map[string][]int32, len(collections))
	// How many of a collection's places are of its own channels, which come
	// before those of the groups it keeps in sync.
	own := make(map[string]int, len(collections))
	for _, member := range memberships {
		if place, ok := b.index[member.ChannelID]; ok {
			b.members[member.CollectionID] = append(b.members[member.CollectionID], place)
			if member.Position != syncedPosition {
				own[member.CollectionID]++
			}
		}
	}
	for _, collection := range collections {
		places := b.members[collection.ID]
		switch collection.ChannelOrder {
		case ChannelOrderManual:
			// The administrator placed its own; the synced ones follow by number.
			slices.Sort(places[own[collection.ID]:])
		case ChannelOrderNumber:
			// Lineup order is number order: a place is the channel's rank.
			slices.Sort(places)
		case ChannelOrderName:
			slices.SortFunc(places, func(a, c int32) int {
				return cmp.Or(compareNames(b.channels[a], b.channels[c]), cmp.Compare(b.channels[a].ID, b.channels[c].ID))
			})
		}
	}
	return b
}

// channelDigest hashes the fields of a channel a profile is shown, each
// with its length, for the lineup revisions (computeRevision).
func channelDigest(c *Channel) [revisionDigestBytes]byte {
	h := revisionHash{Hash: sha256.New()}
	h.str(c.ID, c.SourceID, c.Number, c.Name, c.Callsign)
	h.int(len(c.Tags))
	h.str(c.Tags...)
	h.str(c.ContentRating, c.ArtworkRef, c.Color)
	h.int(c.GuideMinSeconds)
	h.str(c.Group)
	h.int(int(c.Unsupported))
	h.str(string(c.ProgramKind))
	h.str(c.OnScreenLogoRef)
	h.bool(c.OnScreenLogo != nil)
	if c.OnScreenLogo != nil {
		h.str(fmt.Sprintf("%+v", *c.OnScreenLogo))
	}
	h.bool(c.KindsStatedOnly)
	var out [revisionDigestBytes]byte
	copy(out[:], h.Sum(nil))
	return out
}

// readBase reads channels and collections in one snapshot. A child's read
// names only granted collections and their members. Live channels are
// included when offered.
func (r *Repository) readBase(ctx context.Context, v viewer, own, offered bool) (*lineupBase, error) {
	collectionFilter := CollectionFilter{All: !v.isChild}
	for id := range v.granted {
		collectionFilter.IDs = append(collectionFilter.IDs, id)
	}
	collections, err := r.ListCollections(ctx, collectionFilter)
	if err != nil {
		return nil, err
	}
	var members []CollectionChannel
	channelFilter := ChannelFilter{All: !v.isChild, EnabledOnly: true}
	if v.isChild {
		// The granted collections' channels, and nothing else the profile
		// has a row for: a favorite is not a way to a channel.
		if members, err = r.ListCollectionChannels(ctx, collectionFilter.IDs); err != nil {
			return nil, err
		}
		for _, member := range members {
			channelFilter.IDs = append(channelFilter.IDs, member.ChannelID)
		}
	} else if members, err = r.ListAllCollectionChannels(ctx); err != nil {
		return nil, err
	}
	channels, err := r.ListChannels(ctx, channelFilter)
	if err != nil {
		return nil, err
	}
	base := newLineupBase(withoutUnofferedLive(offered, channels), collections, members, !own)
	base.generation = v.generation
	return base, nil
}

// A child's base must be restricted at the store.
func (v viewer) sharesBase() bool { return !v.isChild }

// places are the channels of the base the lineup's profile sees by rules 3
// to 5, and idle those of them it may watch nothing on; all says that it sees
// every one, seen then being nil or whole. A profile that is not a child,
// that no allowance limits and that has no limit sees every channel (reaches,
// mayReachChannel, admitsChannelRating, hasSomethingOn), with no pass over
// them.
func (l lineup) places(rated map[string]string) (seen, idle []int32, all bool) {
	v, base := l.viewer, l.base
	if !v.isChild && !v.noLive && v.reach == nil && !access.HasCeiling(v.limits.MaxContentRating) && !v.limits.HidesUnadvised() {
		return nil, nil, true
	}
	var allowed []uint64 // the places in the profile's allowed collections
	if v.reach != nil && len(v.reach.collections) > 0 {
		allowed = make([]uint64, (len(base.channels)+63)/64)
		for id := range v.reach.collections {
			for _, place := range base.members[id] {
				allowed[place/64] |= 1 << (place % 64)
			}
		}
	}
	seen = make([]int32, 0, len(base.channels))
	for place := range base.channels {
		channel := &base.channels[place]
		_, granted := l.granted[channel.ID]
		inAllowed := allowed != nil && hasBit(allowed, int32(place))
		switch {
		case !v.reaches(channel, inAllowed) || !v.mayReachChannel(granted) || !v.admitsChannelRating(channel):
		case v.hasSomethingOn(channel, granted, rated[channel.ID]):
			seen = append(seen, int32(place))
		default:
			idle = append(idle, int32(place))
		}
	}
	return seen, idle, len(seen) == len(base.channels)
}

// buildView applies rules 3 to 5 to the base for the viewer and lays out
// what it lists, its collections and its revision. rated is viewer.rated's.
func buildView(v viewer, base *lineupBase, rated map[string]string) lineup {
	l := lineup{base: base, viewer: v, granted: map[string]struct{}{}, hideable: map[string]struct{}{}, groups: &lineupGroups{}, outside: &lineupUncollected{}}
	for id := range v.granted {
		for _, place := range base.members[id] {
			l.granted[base.channels[place].ID] = struct{}{}
		}
	}
	seen, idle, all := l.places(rated)
	l.sources = base.sources
	if !all {
		l.sources = make(map[string]struct{})
		for _, place := range seen {
			l.sources[base.channels[place].SourceID] = struct{}{}
		}
		l.setBytes += setBytes(l.sources)
		l.seen = slices.Clone(seen) // its own size: seen has room for every channel
		l.seenBits = bitsOf(l.seen, len(base.channels))
		if len(idle) > 0 {
			l.idleBits = bitsOf(idle, len(base.channels))
		}
	}

	// What it is offered and lists, which the tests lay out a second time,
	// one channel after the other, to compare (referenceLineup).
	offered := make(map[string]bool, len(base.collections))
	for _, collection := range base.collections {
		_, granted := v.granted[collection.ID]
		offered[collection.ID] = granted || (!v.isChild && collection.DefaultVisible)
	}
	inShown, inHidden := map[int32]bool{}, map[int32]bool{}
	for _, collection := range base.collections {
		if !offered[collection.ID] {
			continue
		}
		_, hidden := v.hidden[collection.ID]
		var ids, listedIDs []string
		for _, place := range base.members[collection.ID] {
			if !l.sees(place) {
				continue
			}
			id := base.channels[place].ID
			ids = append(ids, id)
			if _, excluded := v.hiddenChannels[id]; len(v.hiddenChannels) > 0 && !excluded && !v.serverHidden && !hidden {
				listedIDs = append(listedIDs, id)
			}
			if hidden {
				inHidden[place] = true
			} else {
				inShown[place] = true
			}
		}
		if len(ids) == 0 {
			continue
		}
		l.hideable[collection.ID] = struct{}{}
		l.offered = append(l.offered, VisibleCollection{Collection: collection, ChannelIDs: ids, Hidden: hidden})
		if len(v.hiddenChannels) == 0 && !hidden && !v.serverHidden {
			listedIDs = ids
		}
		if len(listedIDs) > 0 {
			l.collections = append(l.collections, VisibleCollection{Collection: collection, ChannelIDs: listedIDs})
		}
	}
	// A channel is unlisted when only collections the profile hid hold it
	// and it is not a favorite.
	var unlisted []int32
	for id := range v.hiddenChannels {
		if place, ok := base.index[id]; ok && l.sees(place) {
			unlisted = append(unlisted, place)
			delete(inHidden, place)
		}
	}
	for place := range inHidden {
		if _, favorite := v.favorites[base.channels[place].ID]; !favorite && !inShown[place] {
			unlisted = append(unlisted, place)
		}
	}
	if v.serverHidden {
		l.listedPlaces = []int32{}
		l.listedBits = make([]uint64, (len(base.channels)+63)/64)
	} else if len(unlisted) > 0 {
		slices.Sort(unlisted)
		l.unlistedBits = bitsOf(unlisted, len(base.channels))
		l.listedPlaces = make([]int32, 0, l.seenLen()-len(unlisted))
		for k := range l.seenLen() {
			if place := l.seenAt(k); !hasBit(l.unlistedBits, place) {
				l.listedPlaces = append(l.listedPlaces, place)
			}
		}
		l.listedBits = bitsOf(l.listedPlaces, len(base.channels))
	} else if l.seen != nil {
		l.listedPlaces, l.listedBits = l.seen, l.seenBits
	}
	for id := range v.favorites {
		if place, ok := base.index[id]; ok && l.lists(place) {
			l.favorites = append(l.favorites, place)
		}
	}
	slices.Sort(l.favorites)
	l.revision = l.computeRevision()
	l.told = l.hideable
	if v.reach != nil {
		l.told = maps.Clone(l.hideable)
		for id := range v.reach.collections {
			if slices.ContainsFunc(base.members[id], l.sees) {
				l.told[id] = struct{}{}
			}
		}
		l.setBytes += setBytes(l.told)
	}
	// Reach only decides the visible places above. The maps can contain
	// hundreds of long group labels; a view needs only their fingerprint.
	l.viewer.reach = nil
	l.setBytes += setBytes(v.hiddenChannels) + len(v.personal)*int(unsafe.Sizeof(personalListing{}))
	for _, c := range v.personal {
		l.setBytes += len(c.ID) + len(c.Name)
	}
	l.setBytes += setBytes(v.favorites) + setBytes(v.hidden) + setBytes(v.granted) + setBytes(l.granted) + setBytes(l.hideable)
	return l
}

// bitsOf is a bitset of places among n.
func bitsOf(places []int32, n int) []uint64 {
	bits := make([]uint64, (n+63)/64)
	for _, place := range places {
		bits[place/64] |= 1 << (place % 64)
	}
	return bits
}

func hasBit(bits []uint64, place int32) bool { return bits[place/64]&(1<<(place%64)) != 0 }

// sees reports a base channel the profile sees.
func (l lineup) sees(place int32) bool { return l.seenBits == nil || hasBit(l.seenBits, place) }

// lists reports a base channel the profile lists.
func (l lineup) lists(place int32) bool {
	switch {
	case l.listedBits != nil:
		return hasBit(l.listedBits, place)
	case l.base == nil:
		return false
	}
	return true
}

// listsEvery reports a profile that lists every channel of its base: one
// whose lists are the base's own.
func (l lineup) listsEvery() bool { return l.listedBits == nil }

// seenLen and seenAt read the channels the profile sees, in lineup order.
func (l lineup) seenLen() int {
	switch {
	case l.base == nil:
		return 0
	case l.seen != nil:
		return len(l.seen)
	}
	return len(l.base.channels)
}

func (l lineup) seenAt(k int) int32 {
	if l.seen != nil {
		return l.seen[k]
	}
	return int32(k) //nolint:gosec // a lineup lists far fewer than 2^31 channels
}

// listedLen and listedAt read the channels the profile lists, in lineup
// order: what a list with no filter holds.
func (l lineup) listedLen() int {
	switch {
	case l.base == nil:
		return 0
	case l.listedPlaces != nil:
		return len(l.listedPlaces)
	}
	return len(l.base.channels)
}

func (l lineup) listedAt(k int) int32 {
	if l.listedPlaces != nil {
		return l.listedPlaces[k]
	}
	return int32(k) //nolint:gosec // a lineup lists far fewer than 2^31 channels
}

// listedPlace is where a base channel comes among those the profile lists,
// or -1 for one it does not list.
func (l lineup) listedPlace(place int32) int {
	switch {
	case !l.lists(place):
		return -1
	case l.listedPlaces == nil:
		return int(place)
	}
	k, _ := slices.BinarySearch(l.listedPlaces, place)
	return k
}

// visible is the base channel at place as the profile sees it.
func (l lineup) visible(place int32) VisibleChannel {
	channel := l.base.channels[place]
	_, favorite := l.viewer.favorites[channel.ID]
	_, hidden := l.viewer.hiddenChannels[channel.ID]
	return VisibleChannel{Channel: channel, Favorite: favorite, Listed: l.lists(place), Hidden: hidden, ServerHidden: l.viewer.serverHidden}
}

// cost is what the view counts against the cache beyond its base, in bytes.
func (l lineup) cost() int {
	size := viewEntryBytes + l.setBytes + 4*(len(l.seen)+len(l.favorites)) + 8*(len(l.seenBits)+len(l.idleBits)+len(l.unlistedBits))
	if l.groups != nil {
		size += int(l.groups.bytes.Load())
	}
	if l.outside != nil {
		size += int(l.outside.bytes.Load())
	}
	if l.unlistedBits != nil || l.viewer.serverHidden {
		// Its own list of listed places, beside the seen ones.
		size += 4*len(l.listedPlaces) + 8*len(l.listedBits)
	}
	if len(l.viewer.hiddenChannels) > 0 {
		for _, collection := range l.collections {
			size += 16 * cap(collection.ChannelIDs)
		}
	}
	for _, collection := range l.offered {
		size += 24 * len(collection.ChannelIDs)
	}
	return size
}

// setEntryBytes is about what a set of ids holds an id in beside its text:
// the string header and the map's share of it.
const setEntryBytes = 48

// setBytes is what a set of ids holds.
func setBytes(set map[string]struct{}) int {
	size := 0
	for id := range set {
		size += setEntryBytes + len(id)
	}
	return size
}

// viewEntryBytes is what a view counts beyond its slices and sets: its key,
// its maps' headers and its revision.
const viewEntryBytes = 4 << 10

// computeRevision derives the profile's opaque lineup revision: a hash of the
// profile, its catalog limits, and the lineup as projected for it.
//
// It changes when anything this profile sees of the lineup, or is admitted to
// on it, changes: the fields of a channel (its group included) or collection
// it is offered, the channels it sees of such a collection and their order, a
// favorite, a collection it hides or shows again, a grant (which also decides
// live slots, see admitsLiveSlot), and the profile's own limits and
// libraries, which decide the guide's slots.
//
// It hashes what is projected, never a row's revision: a row changes for
// things this profile is not shown, and a revision that moved with them would
// tell it so. A channel it cannot see joining or leaving a collection it can,
// an edit to a channel or collection it does not see, what joins or leaves a
// collection it is not offered (one it once hid included: see buildView), and
// another profile's grants, favorites and hidden collections all leave it as
// it was.
//
// It does not follow the schedule or the library: new slots, and a title
// whose rating changed, are the guide's to report.
//
// It costs no read of its own: it hashes what the lineup already loaded, a
// channel's fields through the base's digest of them.
func (l lineup) computeRevision() string {
	type collection struct {
		ID, Name       string
		SortOrder      int
		ChannelOrder   ChannelOrder
		DefaultVisible bool
		Channels       []string
		Hidden         bool
		// Groups decide which groups the profile is shown (shownGroups).
		Groups []CollectionGroup `json:",omitempty"`
	}
	v := l.viewer
	input := struct {
		UserID    int
		ProfileID string
		Child     bool
		Limits    access.MaturityLimits
		// Restricted tells no allowed libraries from no library restriction.
		Restricted        bool
		AllowedLibraries  []int
		DisabledLibraries []int
		Quality           string
		Collections       []collection
	}{
		UserID: v.userID, ProfileID: v.profileID, Child: v.isChild, Limits: v.limits,
		Restricted:        v.filter.AllowedLibraryIDs != nil,
		AllowedLibraries:  slices.Sorted(slices.Values(v.filter.AllowedLibraryIDs)),
		DisabledLibraries: slices.Sorted(slices.Values(v.filter.DisabledLibraryIDs)),
		Quality:           v.filter.MaxPlaybackQuality,
	}
	for _, c := range l.offered {
		input.Collections = append(input.Collections, collection{c.ID, c.Name, c.SortOrder, c.ChannelOrder, c.DefaultVisible, c.ChannelIDs, c.Hidden, c.Groups})
	}
	// Marshal cannot fail: the input holds only strings, numbers and booleans.
	data, _ := json.Marshal(input)
	h := revisionHash{Hash: sha256.New()}
	h.bytes(data)
	if v.canCreate || v.serverHidden {
		h.str("profile")
		h.bool(v.canCreate, v.serverHidden)
		for _, c := range v.personal {
			h.str(c.ID, c.Name)
			h.bool(c.Favorite)
		}
	}
	h.int(l.seenLen())
	for k := range l.seenLen() {
		place := l.seenAt(k)
		id := l.base.channels[place].ID
		_, granted := l.granted[id]
		_, favorite := v.favorites[id]
		_, _ = h.Write(l.base.digests[place][:]) // a hash's Write never fails
		h.bool(favorite, l.lists(place), granted)
		if _, hidden := v.hiddenChannels[id]; hidden {
			h.str("hidden")
		}
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// baseGroups is the base's groups: the channels of each, as places in
// lineup order, and every group with all its channels, in the order a
// profile reads them, worked out on first use. A profile that lists every
// channel reads all; any other counts its own (lineup.visibleGroups).
type baseGroups struct {
	once    sync.Once
	members map[string][]int32
	all     []VisibleGroup
	// bytes is what the index holds, counted in the base's cost once built.
	bytes atomic.Int64
}

func (b *lineupBase) groupIndex() *baseGroups {
	built := false
	b.groups.once.Do(func() {
		members := map[string][]int32{}
		for place := range b.channels {
			if group := b.channels[place].Group; group != "" {
				members[group] = append(members[group], int32(place))
			}
		}
		all := make([]VisibleGroup, 0, len(members))
		size := 0
		for name, places := range members {
			members[name] = slices.Clone(places) // its own size, past the room append left
			all = append(all, VisibleGroup{Name: name, Channels: len(places)})
			size += membershipBytes + 4*len(places) + visibleGroupBytes
		}
		sortGroups(all)
		b.groups.members, b.groups.all = members, all
		b.groups.bytes.Store(int64(size))
		built = true
	})
	if built {
		b.grown()
	}
	return b.groups
}

// visibleGroupBytes is what a VisibleGroup takes: its name's header (the
// name itself is the channels') and its count.
const visibleGroupBytes = 24

// baseEntryBytes is about what a base keeps a channel for beside its text:
// the channel's fields, its place in the index and its digest. Its text
// counts on top (channelBytes), and so do its indexes as they are built
// (searchIndex, groupIndex).
const baseEntryBytes = int(unsafe.Sizeof(Channel{})) + 64 + revisionDigestBytes

// channelBytes is what a base keeps a channel for: baseEntryBytes and the
// text of its fields, each string its own (a store reads every row's
// apart).
func channelBytes(c *Channel) int {
	size := baseEntryBytes + len(c.ID) + len(c.SourceID) + len(c.SourceChannelID) + len(c.Number) + len(c.Name) +
		len(c.Callsign) + len(c.ContentRating) + len(c.ArtworkRef) + len(c.Color) + len(c.Group) + len(c.OnScreenLogoRef)
	if c.OnScreenLogo != nil {
		size += int(unsafe.Sizeof(*c.OnScreenLogo)) + len(c.OnScreenLogo.Corner) + len(c.OnScreenLogo.Anchor) + len(c.OnScreenLogo.Style)
	}
	if c.SourceGroup != c.Group {
		size += len(c.SourceGroup)
	}
	for _, tag := range c.Tags {
		size += 16 + len(tag)
	}
	return size
}

// membershipBytes is about what a base keeps a collection's channels in
// beside their places: the map entry and the slice.
const membershipBytes = 48

// rankingBytes is what the rankings searches kept hold: by name, and by
// program in the snapshot of what is on air.
func (b *lineupBase) rankingBytes() int64 {
	held := b.search.recentBytes.Load()
	if programs := b.now.rankings(); programs != nil {
		held += programs.recentBytes.Load()
	}
	return held
}

// dropRankings lets go every ranking searches kept: the first thing a cache
// over its budget takes back.
func (b *lineupBase) dropRankings() {
	b.search.dropRecent()
	if programs := b.now.rankings(); programs != nil {
		programs.dropRecent()
	}
}

// cost is what the base counts against the cache, in bytes: its channels
// and collections (coreCost), the indexes built so far and the search
// rankings kept.
func (b *lineupBase) cost() int {
	return b.coreCost() + int(b.groups.bytes.Load()+b.search.indexBytes.Load()+b.search.recentBytes.Load()+b.now.cost())
}

// coreCost is what the base's channels and collections hold, each
// collection's channels as the places it holds them in: what it holds
// before any index is built.
func (b *lineupBase) coreCost() int {
	size := b.channelBytes + 4<<10 + setBytes(b.sources) + len(b.generation)
	for _, places := range b.members {
		size += membershipBytes + 4*cap(places)
	}
	return size
}
