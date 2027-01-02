package liveaccess

import (
	"slices"
)

// Reason is why a profile can't watch a channel.
type Reason string

const (
	// ReasonOff: nobody can watch the channel now.
	ReasonOff Reason = "off"
	// ReasonAccount and ReasonGroup: the account's own setting, or that of
	// the group it follows, doesn't have it.
	ReasonAccount Reason = "account"
	ReasonGroup   Reason = "group"
	// ReasonRating: it is above the profile's rating limit.
	ReasonRating Reason = "rating"
	// ReasonWaiting: an administrator has to allow it first.
	ReasonWaiting Reason = "waiting"
	// ReasonNotAdded: it was not added to the limited profile.
	ReasonNotAdded Reason = "not_added"
	// ReasonEmpty: what was asked about holds no channel.
	ReasonEmpty Reason = "empty"
)

// Person is a profile's access to some channels.
type Person struct {
	Profile ProfileKey
	Limited bool
	// GroupID is the group whose setting the account has, 0 when it has its
	// own or is an administrator.
	GroupID int64
	// Channels counts those it can watch now, and Waiting those that wait.
	Channels, Waiting int
	// Via are the targets that give it any. All says that its account has
	// every channel, Automatic that its rating limit gives it some.
	Via            []Target
	All, Automatic bool
	// Reason is set when it has none.
	Reason Reason
}

// People are the profiles' access to what a target names.
type People struct {
	// Channels counts the target's channels that are not off.
	Channels int
	// With counts the profiles that can watch any of them, Without the rest.
	With, Without int
	People        []Person
}

// People lists the profiles after a key, at most limit, with what each has of
// target's channels, and reports whether more follow. with, unless nil, keeps
// only those that can watch any, or only those that can't.
func (s *State) People(target Target, with *bool, after *ProfileKey, limit int) (People, bool) {
	side := newSide(s)
	x := side.x
	asked := x.target(target)
	on := asked.Without(x.off)
	out := People{Channels: on.Len()}
	more := false
	for _, key := range s.Keys() {
		a := side.access(key)
		has := a.Channels.And(on)
		any := has.Len() > 0
		if any {
			out.With++
		} else {
			out.Without++
		}
		if more || with != nil && *with != any || after != nil && !after.before(key) {
			continue
		}
		if len(out.People) == limit {
			more = true
			continue
		}
		person := Person{Profile: key, Limited: s.Profiles[key].Limited, Channels: has.Len(), Waiting: a.Waiting.And(on).Len(),
			Automatic: a.Automatic.And(on).Len() > 0, All: s.AccountSetting(key.UserID).Mode == ModeAll}
		if account := s.Accounts[key.UserID]; !account.Admin && account.Own == nil {
			person.GroupID = account.GroupID
		}
		person.Via = via(side.gives(key), has)
		if person.Channels == 0 {
			// The reason of the channel that is closest to being had.
			person.Reason = ReasonOff
			if asked.Len() == 0 {
				person.Reason = ReasonEmpty
			}
			rank := -1
			on.each(func(place int) {
				if r := side.reason(key, a, place); reasonRank(r) > rank {
					person.Reason, rank = r, reasonRank(r)
				}
			})
		}
		out.People = append(out.People, person)
	}
	return out, more
}

// ProfileChannel is a channel and a profile's access to it.
type ProfileChannel struct {
	ID        string
	Via       []Target
	Automatic bool
	// Reason is empty when the profile can watch it now.
	Reason Reason
}

// ProfileChannels is a page of ProfileChannel.
type ProfileChannels struct {
	// Total counts all the channels the profile can watch now.
	Total    int
	Channels []ProfileChannel
}

// ProfileChannels lists the channels from a place in Channels on, at most
// limit, of those keep keeps, and reports whether more follow. Nil keeps all.
func (s *State) ProfileChannels(key ProfileKey, from, limit int, keep func(id string) bool) (ProfileChannels, bool) {
	side := newSide(s)
	x := side.x
	a := side.access(key)
	gives := side.gives(key)
	out := ProfileChannels{Total: a.Channels.Without(x.off).Len()}
	for place := from; place < len(x.channels); place++ {
		if keep != nil && !keep(x.channels[place].ID) {
			continue
		}
		if len(out.Channels) == limit {
			return out, true
		}
		c := ProfileChannel{ID: x.channels[place].ID, Automatic: a.Automatic.Has(place), Reason: side.reason(key, a, place)}
		if a.Channels.Has(place) {
			c.Via = viaOf(gives, func(gave Set) bool { return gave.Has(place) })
		}
		out.Channels = append(out.Channels, c)
	}
	return out, false
}

// reason is why the profile can't watch the channel at place, "" when it can.
func (s *side) reason(key ProfileKey, a Access, place int) Reason {
	within := s.ratings[s.state.Profiles[key].Limits.MaxContentRating][0] // access filled it in
	switch {
	case a.Channels.Has(place) && !s.x.off.Has(place):
		return ""
	case !s.reaches[key.UserID].Has(place):
		if account := s.state.Accounts[key.UserID]; account.Own == nil {
			return ReasonGroup
		}
		return ReasonAccount
	case !within.Has(place):
		return ReasonRating
	case a.Waiting.Has(place):
		return ReasonWaiting
	case !a.Channels.Has(place):
		return ReasonNotAdded
	}
	return ReasonOff
}

func reasonRank(r Reason) int {
	return slices.Index([]Reason{ReasonOff, ReasonAccount, ReasonGroup, ReasonRating, ReasonNotAdded, ReasonWaiting}, r)
}

// via are the targets of gives that give any of has, in order.
func via(gives map[Target]Set, has Set) []Target {
	return viaOf(gives, has.meets)
}

func viaOf(gives map[Target]Set, match func(gave Set) bool) []Target {
	out := []Target{}
	for t, gave := range gives {
		if match(gave) {
			out = append(out, t)
		}
	}
	slices.SortFunc(out, CompareTargets)
	return out
}

func (k ProfileKey) before(other ProfileKey) bool {
	return k.UserID < other.UserID || k.UserID == other.UserID && k.ProfileID < other.ProfileID
}

// ProfileSummary is what a profile has, in numbers of channels it can watch
// now.
type ProfileSummary struct {
	Profile ProfileKey
	Limited bool
	// Ceiling is the rating limit Live applies, "" for none.
	Ceiling string
	// Channels counts all it has: for a limited profile, Automatic through its
	// limit and the rest added to it. Waiting wait for an administrator.
	Channels, Automatic, Waiting int
}

// ProfileSummaries are an account's profiles, by id.
func (s *State) ProfileSummaries(userID int) []ProfileSummary {
	side := newSide(s)
	out := []ProfileSummary{}
	for _, key := range s.Keys() {
		if key.UserID != userID {
			continue
		}
		p, a := s.Profiles[key], side.access(key)
		off := side.x.off
		out = append(out, ProfileSummary{Profile: key, Limited: p.Limited, Ceiling: p.Limits.MaxContentRating, Channels: a.Channels.Without(off).Len(),
			Automatic: a.Automatic.Without(off).Len(), Waiting: a.Waiting.Without(off).Len()})
	}
	return out
}

// GroupChannels counts the channels each access group has now.
func (s *State) GroupChannels() map[int64]int {
	x := NewIndex(s.Channels, s.Collections)
	out := make(map[int64]int, len(s.Groups))
	for id, setting := range s.Groups {
		out[id] = x.Reach(setting).Without(x.off).Len()
	}
	return out
}
