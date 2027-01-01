// Package liveaccess decides which TV channels a profile has, from what an
// administrator set on its access group, its account and, for a limited
// profile, on the profile itself (docs/architecture/tv-live-access.md).
//
// It is pure: it reads no database and asks no clock. What it answers is
// configured access. Whether a channel, its source or Live is switched on, and
// what a program's rating allows, are decided by its callers.
//
// Everything unknown denies: a mode or a target kind this server does not
// know, an account without a group or a setting, a channel or collection that
// does not exist.
package liveaccess

import (
	"math/bits"
)

// SourceGroup is a playlist group: a group of a source, its text as the
// source stores it.
type SourceGroup struct{ SourceID, Group string }

// Channel is what access reads of a channel.
type Channel struct {
	ID       string
	SourceID string
	// Group is the channel's group as its source stores it, "" for none.
	Group string
	// Rating is the channel's own content rating, "" for none.
	Rating string
	// Virtual is a channel made from the library.
	Virtual bool
	// Off is a channel nobody can watch now: it, its source or Live is
	// switched off, or its source no longer lists it. It changes nobody's
	// access, only when a review says a change is seen (Diff).
	Off bool
}

// Collection is what access reads of a collection, as it is stored.
type Collection struct {
	ID string
	// Own are the channels an administrator added by hand.
	Own []string
	// Follows are the playlist groups whose channels it also holds, less
	// LeftOut.
	Follows []SourceGroup
	LeftOut []string
	// Allowed are the followed channels limited profiles have. One that is
	// not in it waits for them.
	Allowed []string
}

// Index is a server's channels and collections laid out to be read by access.
// It is never changed after it is made and may be read by many at once.
type Index struct {
	channels []Channel
	places   map[string]int
	virtual  Set
	off      Set
	// A playlist can have a group for every channel, so what a source and a
	// group hold is kept as places, not as a set of every channel each.
	sources     map[string][]int
	groups      map[SourceGroup][]int
	collections map[string]members
}

// members are a collection's channels: all of them, and those of them that
// wait for limited profiles.
type members struct{ all, waiting Set }

// NewIndex lays out channels, whose order becomes their places, and
// collections.
func NewIndex(channels []Channel, collections []Collection) *Index {
	x := &Index{
		channels: channels, places: make(map[string]int, len(channels)),
		sources: map[string][]int{}, groups: map[SourceGroup][]int{},
		collections: make(map[string]members, len(collections)),
	}
	x.virtual, x.off = x.none(), x.none()
	for place, c := range channels {
		x.places[c.ID] = place
		if c.Off {
			x.off.add(place)
		}
		if c.Virtual {
			x.virtual.add(place)
			continue
		}
		x.sources[c.SourceID] = append(x.sources[c.SourceID], place)
		if c.Group != "" {
			group := SourceGroup{c.SourceID, c.Group}
			x.groups[group] = append(x.groups[group], place)
		}
	}
	for _, c := range collections {
		own := x.setOf(c.Own)
		followed := x.inGroups(c.Follows).Without(x.setOf(c.LeftOut)).Without(own)
		x.collections[c.ID] = members{all: own.With(followed), waiting: followed.Without(x.setOf(c.Allowed))}
	}
	return x
}

// Channels are the index's channels, by place.
func (x *Index) Channels() []Channel { return x.channels }

// IDs are the ids of the channels in set, by place.
func (x *Index) IDs(set Set) []string {
	ids := make([]string, 0, set.Len())
	set.each(func(place int) { ids = append(ids, x.channels[place].ID) })
	return ids
}

// Off are the channels nobody can watch now.
func (x *Index) Off() Set { return x.off }

func (x *Index) none() Set { return make(Set, (len(x.channels)+63)/64) }

func (x *Index) all() Set {
	set := x.none()
	for place := range x.channels {
		set.add(place)
	}
	return set
}

// inGroups are the channels of any of groups.
func (x *Index) inGroups(groups []SourceGroup) Set {
	set := x.none()
	for _, group := range groups {
		set.addAll(x.groups[group])
	}
	return set
}

func (x *Index) setOf(ids []string) Set {
	set := x.none()
	for _, id := range ids {
		if place, ok := x.places[id]; ok {
			set.add(place)
		}
	}
	return set
}

// Set is a set of an index's channels, by place. A nil Set is empty.
type Set []uint64

func (s Set) add(place int) { s[place/64] |= 1 << (place % 64) }

func (s Set) addAll(places []int) {
	for _, place := range places {
		s.add(place)
	}
}

func (s Set) or(other Set) {
	for i := range other {
		s[i] |= other[i]
	}
}

// Has reports whether the channel at place is in the set.
func (s Set) Has(place int) bool { return place/64 < len(s) && s[place/64]&(1<<(place%64)) != 0 }

// With is what is in either set.
func (s Set) With(other Set) Set {
	out := make(Set, max(len(s), len(other)))
	copy(out, s)
	out.or(other)
	return out
}

// And is what is in both sets.
func (s Set) And(other Set) Set {
	out := make(Set, len(s))
	for i := range min(len(s), len(other)) {
		out[i] = s[i] & other[i]
	}
	return out
}

// Without is what is in s and not in other.
func (s Set) Without(other Set) Set {
	out := make(Set, len(s))
	copy(out, s)
	for i := range min(len(s), len(other)) {
		out[i] &^= other[i]
	}
	return out
}

// meets reports whether the sets have a channel in common.
func (s Set) meets(other Set) bool {
	for i := range min(len(s), len(other)) {
		if s[i]&other[i] != 0 {
			return true
		}
	}
	return false
}

// Len is how many channels are in the set.
func (s Set) Len() int {
	n := 0
	for _, word := range s {
		n += bits.OnesCount64(word)
	}
	return n
}

func (s Set) each(fn func(place int)) {
	for i, word := range s {
		for ; word != 0; word &= word - 1 {
			fn(i*64 + bits.TrailingZeros64(word))
		}
	}
}
